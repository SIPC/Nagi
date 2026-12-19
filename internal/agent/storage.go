package agent

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/SIPC/nagi/internal/agent/fileops"
	"github.com/SIPC/nagi/internal/agent/nodefiles"
	"github.com/SIPC/nagi/internal/agent/project"
	"github.com/SIPC/nagi/internal/pkg/logstore"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// 磁盘占用（GetStorage）：只读的统计，给管理员排查磁盘快满时用（见 docs/mcp.md#查看）。不清理任何东西。

const (
	// storageWalkBudget 是统计所有目录总共能花的时间，超过的目录标记为没算完。
	storageWalkBudget = 20 * time.Second
	// storageWalkFiles 是每个目录最多数的文件数。
	storageWalkFiles     = 200_000
	storageLargestImages = 10
)

func (s *agentService) GetStorage(ctx context.Context, _ *nagiv1.GetStorageRequest) (*nagiv1.NodeStorage, error) {
	out := &nagiv1.NodeStorage{}
	for _, d := range s.metrics.Disks() {
		out.Disks = append(out.Disks, &nagiv1.DiskUsage{Mount: d.Mount, TotalBytes: d.Total, UsedBytes: d.Used})
	}
	if du, err := s.node.docker.DiskUsage(ctx); err != nil {
		out.DockerError = err.Error()
	} else {
		total := func(count, active, size, reclaimable int64) *nagiv1.StorageTotal {
			return &nagiv1.StorageTotal{Count: count, Active: active, Bytes: size, ReclaimableBytes: reclaimable}
		}
		out.Images = total(du.Images.TotalCount, du.Images.ActiveCount, du.Images.TotalSize, du.Images.Reclaimable)
		out.Containers = total(du.Containers.TotalCount, du.Containers.ActiveCount, du.Containers.TotalSize, du.Containers.Reclaimable)
		out.Volumes = total(du.Volumes.TotalCount, du.Volumes.ActiveCount, du.Volumes.TotalSize, du.Volumes.Reclaimable)
		out.BuildCache = total(du.BuildCache.TotalCount, du.BuildCache.ActiveCount, du.BuildCache.TotalSize, du.BuildCache.Reclaimable)
		images := du.Images.Items
		sort.Slice(images, func(i, j int) bool { return images[i].Size > images[j].Size })
		for _, im := range images[:min(len(images), storageLargestImages)] {
			id := strings.TrimPrefix(im.ID, "sha256:")
			name := id[:min(12, len(id))]
			if len(im.RepoTags) > 0 && im.RepoTags[0] != "<none>:<none>" {
				name = im.RepoTags[0]
			} else if len(im.RepoDigests) > 0 {
				name = im.RepoDigests[0]
			}
			out.LargestImages = append(out.LargestImages, &nagiv1.StorageImage{Name: name, Bytes: im.Size, Containers: im.Containers})
		}
	}
	ctx, cancel := context.WithTimeout(ctx, storageWalkBudget)
	defer cancel()
	partial := false
	out.ScanPartial = &partial
	if logs := s.node.cfg.Logs; logs != nil {
		wait, stop := context.WithTimeout(ctx, time.Second)
		u, err := logs.Space(wait)
		stop()
		if err == nil {
			out.HistoryBytes, out.HistoryBudgetBytes, out.HistoryAutomatic = u.Total, u.Budget, u.Automatic
			out.JournalBytes, out.JournalReusableBytes = u.Journal, u.Reusable
			out.MetricsBytes, err = logstore.FileBytes(filepath.Join(s.node.cfg.DataDir, "logs", "metrics.db"))
		}
		partial = err != nil
	}
	containers, err := s.projects.Inventory(ctx)
	replicas := s.node.replicas.usageDirs()
	excluded := s.storageExclusions(containers, replicas)
	scan := storageScan{ctx: ctx, links: make(map[[2]uint64]bool)}
	for _, c := range containers {
		sp := c.Spec
		u := &nagiv1.ContainerDirUsage{ProjectId: sp.GetProjectId(), ProjectName: sp.GetProjectName(), Container: sp.GetName(), Dir: sp.GetDir()}
		scan.measure(u, u.Dir)
		partial = partial || u.Partial
		out.ContainerDirs = append(out.ContainerDirs, u)
	}
	for _, d := range replicas {
		n, p := scan.dirBytes(d)
		partial = partial || p
		out.ReplicasBytes += n
	}
	if err == nil {
		var incomplete bool
		out.RetainedDirs, incomplete = scan.retained(s.node.projectsRoot(), excluded)
		partial = partial || incomplete
	} else {
		partial = true
	}
	for _, dirs := range [][]*nagiv1.ContainerDirUsage{out.ContainerDirs, out.RetainedDirs} {
		sort.Slice(dirs, func(i, j int) bool {
			a, b := dirs[i], dirs[j]
			return a.DataBytes+a.VolumesBytes+a.BackupsBytes > b.DataBytes+b.VolumesBytes+b.BackupsBytes
		})
	}
	return out, nil
}

func (s *agentService) storageExclusions(containers []*project.Cached, replicas []string) []string {
	excluded := append(slices.Clone(replicas), s.projects.ReservedDirs...)
	for _, c := range containers {
		excluded = append(excluded, filepath.Clean(c.Spec.GetDir()))
		if dir := c.Spec.GetConfig().GetProjectDir(); dir != "" {
			excluded = append(excluded, filepath.Clean(dir))
		}
	}
	f := s.node.failovers
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, st := range f.m {
		if me, _ := s.node.selfParticipant(st.cfg); me.GetDir() != "" {
			excluded = append(excluded, filepath.Clean(me.GetDir()))
		}
	}
	return excluded
}

func (s *agentService) checkRetained(ctx context.Context, req *nagiv1.DeleteNodeFileRequest) error {
	if req.GetConfirmName() != req.GetPath() {
		return status.Error(codes.FailedPrecondition, "请输入完整目录路径确认")
	}
	containers, err := s.projects.Inventory(ctx)
	if err != nil || s.projects.ReplicaIndexBroken != nil && s.projects.ReplicaIndexBroken() {
		return status.Error(codes.FailedPrecondition, "节点清单不完整，不能清理")
	}
	dirs, err := s.node.docker.HostDirs(ctx)
	if err != nil {
		return status.Error(codes.FailedPrecondition, "无法确认 Docker 目录占用，不能清理")
	}
	dirs = append(dirs, s.storageExclusions(containers, s.node.replicas.usageDirs())...)
	if !retainedTarget(s.node.projectsRoot(), req.GetPath(), dirs) {
		return status.Error(codes.FailedPrecondition, "目录已变化或仍被引用，请重新检查")
	}
	return ctx.Err()
}

func retainedTarget(base, dir string, excluded []string) bool {
	if !filepath.IsAbs(base) || base == "/" || filepath.Clean(dir) != dir || filepath.Dir(filepath.Dir(dir)) != base {
		return false
	}
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
		return false
	}
	for _, p := range excluded {
		if !filepath.IsAbs(p) {
			continue
		}
		p = filepath.Clean(p)
		if pathUnder(dir, p) || pathUnder(p, dir) {
			return false
		}
		if real, err := filepath.EvalSymlinks(p); err == nil && (pathUnder(dir, real) || pathUnder(real, dir)) {
			return false
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer root.Close()
	return containerLayout(root, ".")
}

type storageScan struct {
	ctx   context.Context
	links map[[2]uint64]bool
	root  *os.Root // 遗留目录只在项目根目录内打开。
}

func (s storageScan) measure(u *nagiv1.ContainerDirUsage, dir string) {
	var a, b, c bool
	u.DataBytes, a = s.dirBytes(filepath.Join(dir, "data"))
	u.VolumesBytes, b = s.dirBytes(filepath.Join(dir, "volumes"))
	u.BackupsBytes, c = s.dirBytes(filepath.Join(dir, "backups"))
	u.Partial = a || b || c
}

// Only inspect the two levels Nagi creates. A matching layout is evidence for
// review, never authority to delete a directory or stop a running workload.
func (s storageScan) retained(base string, excluded []string) (dirs []*nagiv1.ContainerDirUsage, partial bool) {
	if base == "" || filepath.Clean(base) == "/" {
		return nil, true
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, !errors.Is(err, fs.ErrNotExist)
	}
	defer root.Close()
	s.root = root
	err = fileops.Scan(s.ctx, root, 10000, func(name string, d fs.DirEntry) error {
		if len(dirs) >= 500 {
			partial = true
			return fs.SkipAll
		}
		if !d.IsDir() {
			return nil
		}
		dir := filepath.Join(base, name)
		if slices.ContainsFunc(excluded, func(p string) bool { return pathUnder(dir, p) || strings.Contains(name, "/") && pathUnder(p, dir) }) {
			return fs.SkipDir
		}
		project, container, ok := strings.Cut(name, "/")
		if !ok {
			return nil
		}
		if !containerLayout(root, name) {
			return fs.SkipDir
		}
		u := &nagiv1.ContainerDirUsage{ProjectName: project, Container: container, Dir: dir}
		u.RetainedIdentity = nodefiles.DirIdentity(s.ctx, root, name)
		s.measure(u, name)
		u.Partial = u.Partial || u.RetainedIdentity == ""
		if u.Partial {
			u.RetainedIdentity = ""
		}
		partial = partial || u.Partial
		dirs = append(dirs, u)
		return fs.SkipDir
	})
	return dirs, partial || err != nil
}

func containerLayout(root *os.Root, name string) bool {
	for _, sub := range []string{"data", "volumes", "backups"} {
		if info, err := root.Lstat(filepath.Join(name, sub)); err != nil || !info.IsDir() {
			return false
		}
	}
	file := filepath.Join(name, "format")
	info, err := root.Lstat(file)
	if err != nil || info.Size() > 16 {
		return false
	}
	f, ok, err := fileops.OpenRegular(root, file, info)
	if err != nil || !ok {
		return false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 17))
	return err == nil && strings.TrimSpace(string(b)) == "1"
}

// Count a hard link only once across all categories in this request.
func (s storageScan) dirBytes(dir string) (total int64, partial bool) {
	if s.ctx.Err() != nil {
		return 0, true
	}
	lstat, open := os.Lstat, os.OpenRoot
	if s.root != nil {
		lstat, open = s.root.Lstat, s.root.OpenRoot
	}
	if info, err := lstat(dir); err != nil || !info.IsDir() {
		return 0, !errors.Is(err, fs.ErrNotExist)
	}
	root, err := open(dir)
	if err != nil {
		return 0, true
	}
	defer root.Close()
	err = fileops.Scan(s.ctx, root, storageWalkFiles, func(_ string, d fs.DirEntry) error {
		if d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
					key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
					if s.links[key] {
						return nil
					}
					s.links[key] = true
				}
				total += fi.Size()
			} else {
				partial = true
			}
		}
		return nil
	})
	return total, partial || err != nil
}
