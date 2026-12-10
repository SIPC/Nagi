package project

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/SIPC/nagi/internal/agent/docker"
	"github.com/SIPC/nagi/internal/agent/fileops"
	"github.com/SIPC/nagi/internal/agent/metrics"
	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/compose-spec/compose-go/v2/types"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// 容器的存储（见 docs/agent.md#容器目录）：data/ 是应用文件，volumes/<名字> 是命名 volume 的数据。
// 容器能写这些目录，里面随时可能有指向外面的符号链接，所以读写都经 os.Root，见 safefs.go。

const (
	// DataVolume 代表容器的 data/ 目录。compose 的卷名不能以点开头，所以不会和命名 volume 冲突（/data 生成的卷名就是 data）。
	DataVolume = ".data"

	volumeWalkLimit   = 500_000
	volumeWalkTimeout = 10 * time.Second
)

// ListVolumes 列出容器的存储：data/、compose 里的命名 volume，以及配置里已经没有、目录还在的 volume。
func (m *Manager) ListVolumes(ctx context.Context, projectID, container string) (*nagiv1.ListVolumesResponse, error) {
	s, cp, err := m.loadCompose(ctx, projectID, container)
	if err != nil {
		return nil, err
	}
	mp := containerPaths{root: s.GetDir()}
	out := &nagiv1.ListVolumesResponse{Volumes: volumesFromCompose(cp, mp)}

	known := map[string]bool{}
	for _, v := range out.Volumes {
		known[v.GetName()] = true
	}
	if entries, err := os.ReadDir(mp.volumesDir()); err == nil {
		for _, e := range entries {
			if e.IsDir() && !known[e.Name()] {
				out.Volumes = append(out.Volumes, &nagiv1.VolumeInfo{Name: e.Name(), Kind: "orphan", HostPath: filepath.Join(mp.volumesDir(), e.Name())})
			}
		}
	}
	sort.SliceStable(out.Volumes, func(i, j int) bool { return volumeRank(out.Volumes[i]) < volumeRank(out.Volumes[j]) })

	for _, v := range out.Volumes {
		if v.GetKind() != "unmanaged" {
			measureVolume(ctx, v)
		}
	}
	out.DiskTotalBytes, out.DiskFreeBytes = metrics.DiskSpace(s.GetDir())
	return out, nil
}

// loadCompose 读出容器缓存的配置和按它解析的 compose。
func (m *Manager) loadCompose(ctx context.Context, projectID, container string) (*nagiv1.ContainerSpec, *types.Project, error) {
	c, err := m.Get(ctx, projectID, container)
	if err != nil {
		return nil, nil, err
	}
	s := c.Spec
	mp := containerPaths{root: s.GetDir()}
	cp, err := spec.Load(ctx, s.GetConfig(), s.GetName(), s.GetSharedEnv(), mp.dataDir(), spec.ComposeProjectName(projectID, container))
	if err != nil {
		return nil, nil, err
	}
	return s, cp, nil
}

// DeleteUnusedVolume 删除配置里已经不再使用的卷（ListVolumes 的 orphan）：先删 Docker 里的卷对象，再删 volumes/<名字> 目录。
// 卷名还在 compose 里（包括没有服务挂载的）、是 data/、名字带路径分隔符或不存在时拒绝。
// 先删卷对象：还有容器用着它时 Docker 拒绝，这时目录原样保留。快照里的旧数据不受影响。
func (m *Manager) DeleteUnusedVolume(ctx context.Context, ref *nagiv1.VolumeFileRef) error {
	name := ref.GetVolume()
	if name == DataVolume {
		return invalid("应用文件目录不能删除")
	}
	if ref.GetPath() != "" || ref.GetSnapshotId() != "" {
		return invalid("只能删除整个卷")
	}
	unlock, err := m.lockForWrite(ref.GetProjectId(), ref.GetContainer())
	if err != nil {
		return err
	}
	defer unlock()
	s, cp, err := m.loadCompose(ctx, ref.GetProjectId(), ref.GetContainer())
	if err != nil {
		return err
	}
	dir, err := volumeDir(s, name)
	if err != nil {
		return err
	}
	if _, ok := cp.Volumes[name]; ok {
		return invalid("卷 %s 仍在配置中使用，不能删除", name)
	}
	mp := containerPaths{root: s.GetDir()}
	if vi, err := os.Lstat(mp.volumesDir()); err == nil && !vi.IsDir() {
		return invalid("卷不存在")
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return invalid("卷不存在")
	} else if err != nil {
		return err
	}
	if !info.IsDir() {
		return invalid("卷不是目录，不能删除")
	}
	if m.docker != nil {
		if err := m.docker.RemoveComposeVolume(ctx, spec.ComposeProjectName(ref.GetProjectId(), ref.GetContainer()), name); err != nil {
			var inUse *docker.VolumeInUseError
			if errors.As(err, &inUse) {
				if len(inUse.Containers) > 0 {
					return invalid("Docker 拒绝删除卷 %s：容器 %s 仍在使用它", inUse.Volume, strings.Join(inUse.Containers, ", "))
				}
				return invalid("Docker 拒绝删除卷 %s：仍有容器在使用它", inUse.Volume)
			}
			return i18n.Errorf("Docker 拒绝删除卷：%s", err.Error())
		}
	}
	// 经 volumes/ 的 os.Root 删除：卷目录里的符号链接只删链接本身，不会删到外面去。
	root, err := os.OpenRoot(mp.volumesDir())
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll(name)
}

// volumesFromCompose 列出 compose 里用到的存储和挂载它们的容器。
func volumesFromCompose(cp *types.Project, mp containerPaths) []*nagiv1.VolumeInfo {
	data := &nagiv1.VolumeInfo{Name: DataVolume, Kind: "data", HostPath: mp.dataDir()}
	named := map[string]*nagiv1.VolumeInfo{}
	for key, v := range cp.Volumes {
		info := &nagiv1.VolumeInfo{Name: key, Kind: "managed", HostPath: filepath.Join(mp.volumesDir(), key)}
		if !spec.ManagedVolume(v) {
			info.Kind, info.HostPath = "unmanaged", ""
		}
		named[key] = info
	}
	for _, name := range cp.ServiceNames() {
		for _, v := range cp.Services[name].Volumes {
			mount := &nagiv1.VolumeMount{Service: name, Target: v.Target}
			switch v.Type {
			case types.VolumeTypeVolume:
				if info := named[v.Source]; info != nil {
					info.Mounts = append(info.Mounts, mount)
				}
			case types.VolumeTypeBind:
				if within(v.Source, mp.dataDir()) {
					data.Mounts = append(data.Mounts, mount)
				}
			}
		}
	}
	out := []*nagiv1.VolumeInfo{data}
	for _, v := range named {
		out = append(out, v)
	}
	return out
}

// volumeRank 决定显示顺序：有数据的 volume 在前，data/ 其次，最后是不在快照范围和没人用的。
func volumeRank(v *nagiv1.VolumeInfo) string {
	rank := map[string]string{"managed": "0", "data": "1", "unmanaged": "2", "orphan": "3"}[v.GetKind()]
	return rank + v.GetName()
}

// measureVolume 统计目录的大小、文件数和最后修改时间。文件太多或太慢时停下来，标记为不完整。
func measureVolume(ctx context.Context, v *nagiv1.VolumeInfo) {
	info, err := os.Lstat(v.GetHostPath())
	if err != nil || !info.IsDir() {
		return
	}
	root, err := os.OpenRoot(v.GetHostPath())
	if err != nil {
		return
	}
	defer root.Close()
	ctx, cancel := context.WithTimeout(ctx, volumeWalkTimeout)
	defer cancel()
	var newest time.Time
	stop := errors.New("stop")
	err = fs.WalkDir(fileops.RootFS(root), ".", func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 读不了的文件不计，不影响别的。
		}
		if v.Files >= volumeWalkLimit || ctx.Err() != nil {
			return stop
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		if fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
		if fi.Mode().IsRegular() {
			v.Files++
			v.SizeBytes += fi.Size()
		}
		return nil
	})
	v.Partial = errors.Is(err, stop)
	if !newest.IsZero() {
		v.Modified = timestamppb.New(newest)
	}
}
