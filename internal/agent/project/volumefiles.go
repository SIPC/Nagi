package project

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/SIPC/nagi/internal/agent/fileops"
	"github.com/SIPC/nagi/internal/agent/metrics"
	"github.com/SIPC/nagi/internal/agent/snapshot"
	"github.com/SIPC/nagi/internal/pkg/byterange"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// 容器存储里的文件管理（见 docs/agent.md#存储）。容器能写这些目录，所以一律经 os.Root：
// 路径解析不会走出根目录，符号链接不跟随，也不把它们当文件读写。

const (
	maxVolumeEntries = 5000
	fileChunkSize    = 256 << 10
	// uploadStagingKeep：暂存目录里超过这么久的文件是节点中途重启留下的。上传不会传这么久。
	uploadStagingKeep = 7 * 24 * time.Hour
)

// ErrFileChanged：要覆盖的文件和预期的不一样（或已经不在了）。ErrFileExists：只新建时文件已经在了。
var (
	ErrFileChanged = errors.New("文件已被修改")
	ErrFileExists  = errors.New("同名文件已存在")
)

func (p containerPaths) stagingDir() string { return filepath.Join(p.root, ".staging") }

// volumeDir 返回卷在节点上的目录。不在快照范围的卷不在容器目录里，这里管不了。
func volumeDir(s *nagiv1.ContainerSpec, volume string) (string, error) {
	mp := containerPaths{root: s.GetDir()}
	if volume == DataVolume {
		return mp.dataDir(), nil
	}
	if volume == "" || volume == "." || volume == ".." || strings.ContainsAny(volume, `/\`) {
		return "", invalid("卷名不能为空，也不能包含 / 或 \\")
	}
	return filepath.Join(mp.volumesDir(), volume), nil
}

// cleanVolumePath 把界面传来的路径（/ 分隔，相对卷的根）转成 os.Root 用的相对路径。根目录是 "."。
func cleanVolumePath(p string) (string, error) {
	p = strings.Trim(p, "/")
	if p == "" {
		return ".", nil
	}
	rel := filepath.FromSlash(p)
	if !filepath.IsLocal(rel) {
		return "", invalid("路径须在卷内：%s", p)
	}
	return filepath.Clean(rel), nil
}

// openVolumeRoot 打开卷的目录。目录本身是符号链接时拒绝。
func openVolumeRoot(dir string) (*os.Root, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, invalid("卷不存在")
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, invalid("卷不是目录，无法浏览")
	}
	return os.OpenRoot(dir)
}

func (m *Manager) volumeRoot(ctx context.Context, ref *nagiv1.VolumeFileRef) (*os.Root, *nagiv1.ContainerSpec, error) {
	c, err := m.Get(ctx, ref.GetProjectId(), ref.GetContainer())
	if err != nil {
		return nil, nil, err
	}
	dir, err := volumeDir(c.Spec, ref.GetVolume())
	if err != nil {
		return nil, nil, err
	}
	root, err := openVolumeRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	return root, c.Spec, nil
}

// snapshotVolumePath 返回卷里的路径在快照里的位置。快照的顶层是 data 和 volumes。
func snapshotVolumePath(volume, rel string) string {
	base := "data"
	if volume != DataVolume {
		base = "volumes/" + volume
	}
	if rel == "." {
		return base
	}
	return base + "/" + filepath.ToSlash(rel)
}

// ListVolumeFiles 列出卷里（或快照里这个卷的）一个目录。
func (m *Manager) ListVolumeFiles(ctx context.Context, ref *nagiv1.VolumeFileRef) (*nagiv1.ListVolumeFilesResponse, error) {
	rel, err := cleanVolumePath(ref.GetPath())
	if err != nil {
		return nil, err
	}
	out := &nagiv1.ListVolumeFilesResponse{}
	if ref.GetSnapshotId() != "" {
		c, err := m.Get(ctx, ref.GetProjectId(), ref.GetContainer())
		if err != nil {
			return nil, err
		}
		if _, err := volumeDir(c.Spec, ref.GetVolume()); err != nil {
			return nil, err
		}
		defer m.ReadRepo(ref.GetProjectId(), ref.GetContainer())()
		rep, err := m.openRepo(ctx, c.Spec)
		if err != nil {
			return nil, err
		}
		defer rep.Close(ctx)
		list, err := rep.ListDir(ctx, ref.GetSnapshotId(), snapshotVolumePath(ref.GetVolume(), rel))
		if err != nil {
			return nil, invalid("无法读取快照中的该路径，快照可能已被清理或路径不存在")
		}
		for _, f := range list {
			out.Entries = append(out.Entries, &nagiv1.VolumeFileEntry{
				Name: f.Name, IsDir: f.IsDir, IsSymlink: f.IsSymlink, Size: f.Size, Modified: timestamppb.New(f.Modified),
			})
		}
		sortVolumeEntries(out)
		return out, nil
	}
	root, _, err := m.volumeRoot(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir, err := fileops.OpenDir(root, rel)
	if err != nil {
		return nil, fileErr(err)
	}
	defer dir.Close()
	entries, err := dir.ReadDir(maxVolumeEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fileErr(err)
	}
	if len(entries) > maxVolumeEntries {
		entries, out.Truncated = entries[:maxVolumeEntries], true
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		out.Entries = append(out.Entries, &nagiv1.VolumeFileEntry{
			Name: e.Name(), IsDir: e.IsDir(), IsSymlink: info.Mode()&os.ModeSymlink != 0, Size: info.Size(),
			Modified: timestamppb.New(info.ModTime()), Mode: info.Mode().Perm().String(),
		})
	}
	sortVolumeEntries(out)
	return out, nil
}

func sortVolumeEntries(out *nagiv1.ListVolumeFilesResponse) {
	sort.SliceStable(out.Entries, func(i, j int) bool {
		a, b := out.Entries[i], out.Entries[j]
		if a.GetIsDir() != b.GetIsDir() {
			return a.GetIsDir()
		}
		return a.GetName() < b.GetName()
	})
}

// fileErr 把文件操作的错误转成给人看的说明，错误里不带节点上的路径。
func fileErr(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return invalid("文件不存在")
	case errors.Is(err, fs.ErrPermission):
		return invalid("没有权限访问该文件")
	case errors.Is(err, fs.ErrExist):
		return invalid("已有同名的文件或目录，或路径中有符号链接")
	case err != nil && strings.Contains(err.Error(), "path escapes"):
		return invalid("该路径经过指向卷外的符号链接，已拒绝访问")
	}
	var pe *fs.PathError
	switch {
	case errors.Is(err, syscall.ENOSPC):
		return invalid("磁盘已满，请清理空间后重试")
	case errors.Is(err, syscall.EROFS):
		return invalid("文件系统只读，无法写入")
	case errors.Is(err, syscall.ENOTEMPTY):
		return invalid("目录不为空")
	case errors.Is(err, syscall.EISDIR):
		return invalid("该路径是目录，不是文件")
	case errors.Is(err, syscall.ENOTDIR):
		return invalid("路径中有一项不是目录")
	case errors.Is(err, syscall.ENAMETOOLONG):
		return invalid("文件名过长")
	case errors.As(err, &pe):
		return invalid("无法完成文件操作，请检查路径和权限后重试")
	}
	return err
}

// ReadVolumeFile 把卷里（或快照里）的文件发给 send：第一条带文件名和大小，之后是内容。
// 目录打包成 tar.gz，符号链接和特殊文件跳过。
func (m *Manager) ReadVolumeFile(ctx context.Context, ref *nagiv1.VolumeFileRef, send func(*nagiv1.VolumeFileChunk) error) error {
	rel, err := cleanVolumePath(ref.GetPath())
	if err != nil {
		return err
	}
	if ref.GetSnapshotId() != "" {
		return m.readSnapshotFile(ctx, ref, rel, send)
	}
	root, _, err := m.volumeRoot(ctx, ref)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat(rel)
	if err != nil {
		return fileErr(err)
	}
	name := downloadName(ref, rel)
	switch {
	case info.Mode().IsRegular():
		// 容器能在 Lstat 和打开之间把文件换成设备文件或管道，打开后要核对；发出的内容不超过 Lstat 看到的大小。
		f, ok, err := fileops.OpenRegular(root, rel, info)
		if err != nil {
			return fileErr(err)
		}
		if !ok {
			return invalid("文件已被修改")
		}
		defer f.Close()
		return sendFile(f, name, info.Size(), info.ModTime(), ref.GetOffset(), ref.GetLength(), send)
	case info.IsDir():
		if err := send(&nagiv1.VolumeFileChunk{Name: name + ".tar.gz", Archive: true}); err != nil {
			return err
		}
		return writeArchive(send, func(tw *tar.Writer) error { return tarRootDir(ctx, root, rel, tw) })
	}
	return invalid("该文件是符号链接或特殊文件，无法下载")
}

func (m *Manager) readSnapshotFile(ctx context.Context, ref *nagiv1.VolumeFileRef, rel string, send func(*nagiv1.VolumeFileChunk) error) error {
	c, err := m.Get(ctx, ref.GetProjectId(), ref.GetContainer())
	if err != nil {
		return err
	}
	if _, err := volumeDir(c.Spec, ref.GetVolume()); err != nil {
		return err
	}
	defer m.ReadRepo(ref.GetProjectId(), ref.GetContainer())()
	rep, err := m.openRepo(ctx, c.Spec)
	if err != nil {
		return err
	}
	defer rep.Close(ctx)
	src := snapshotVolumePath(ref.GetVolume(), rel)
	name := downloadName(ref, rel)
	top, err := rep.Stat(ctx, ref.GetSnapshotId(), src)
	if err != nil {
		return invalid("无法读取快照中的该路径，快照可能已被清理或路径不存在")
	}
	if !top.IsDir {
		if top.IsSymlink {
			return invalid("该文件是符号链接或特殊文件，无法下载")
		}
		return rep.WalkFiles(ctx, ref.GetSnapshotId(), src, func(_ string, _ snapshot.FileInfo, open func() (io.ReadCloser, error)) error {
			if open == nil {
				return nil
			}
			r, err := open()
			if err != nil {
				return err
			}
			defer r.Close()
			return sendFile(r, name, top.Size, top.Modified, ref.GetOffset(), ref.GetLength(), send)
		})
	}
	if err := send(&nagiv1.VolumeFileChunk{Name: name + ".tar.gz", Archive: true}); err != nil {
		return err
	}
	return writeArchive(send, func(tw *tar.Writer) error {
		return rep.WalkFiles(ctx, ref.GetSnapshotId(), src, func(sub string, f snapshot.FileInfo, open func() (io.ReadCloser, error)) error {
			if sub == "" || f.IsSymlink {
				return nil
			}
			h := &tar.Header{Name: sub, Mode: 0o644, Size: f.Size, ModTime: f.Modified, Typeflag: tar.TypeReg}
			if f.IsDir {
				h = &tar.Header{Name: sub + "/", Mode: 0o755, ModTime: f.Modified, Typeflag: tar.TypeDir}
			}
			if err := tw.WriteHeader(h); err != nil || open == nil {
				return err
			}
			r, err := open()
			if err != nil {
				return err
			}
			defer r.Close()
			_, err = io.Copy(tw, r)
			return err
		})
	})
}

// downloadName 是下载时的文件名：文件或目录的名字，卷的根目录用卷名。
func downloadName(ref *nagiv1.VolumeFileRef, rel string) string {
	if rel != "." {
		return filepath.Base(rel)
	}
	if ref.GetVolume() == DataVolume {
		return ref.GetContainer() + "-data"
	}
	return ref.GetVolume()
}

// sendFile 发一个普通文件（r 从文件开头读）：第一条带文件名、大小和修改时间，之后是内容。
// 请求只要一段（offset、length）时只发那一段，并在第一条里注明；那一段不在文件里时只发第一条。
func sendFile(r io.Reader, name string, size int64, modified time.Time, offset, length int64, send func(*nagiv1.VolumeFileChunk) error) error {
	head := &nagiv1.VolumeFileChunk{Name: name, Size: size, ModifiedUnixNano: modified.UnixNano(), Ranged: offset != 0 || length != 0}
	if err := send(head); err != nil {
		return err
	}
	part, ok, err := byterange.Section(r, offset, length, size)
	if err != nil || !ok {
		return err
	}
	return sendChunks(part, send)
}

func sendChunks(r io.Reader, send func(*nagiv1.VolumeFileChunk) error) error {
	buf := make([]byte, fileChunkSize)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if serr := send(&nagiv1.VolumeFileChunk{Data: append([]byte(nil), buf[:n]...)}); serr != nil {
				return serr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type chunkWriter struct {
	send func(*nagiv1.VolumeFileChunk) error
}

func (w chunkWriter) Write(p []byte) (int, error) {
	for off := 0; off < len(p); off += fileChunkSize {
		end := min(off+fileChunkSize, len(p))
		if err := w.send(&nagiv1.VolumeFileChunk{Data: append([]byte(nil), p[off:end]...)}); err != nil {
			return off, err
		}
	}
	return len(p), nil
}

func writeArchive(send func(*nagiv1.VolumeFileChunk) error, fill func(*tar.Writer) error) error {
	gz := gzip.NewWriter(chunkWriter{send})
	tw := tar.NewWriter(gz)
	if err := fill(tw); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// tarRootDir 把 root 里的目录 rel 写进 tar，路径相对 rel。只收目录和普通文件。
// 容器能在遍历时把文件换掉：目录只按目录打开，文件经 fileops.OpenRegular 打开并核对，被换掉的跳过。
func tarRootDir(ctx context.Context, root *os.Root, rel string, tw *tar.Writer) error {
	return fs.WalkDir(fileops.RootFS(root), filepath.ToSlash(rel), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 读不了的跳过，不让一个文件毁掉整个下载。
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		sub := strings.TrimPrefix(strings.TrimPrefix(p, filepath.ToSlash(rel)), "/")
		if rel == "." {
			sub = p
		}
		if sub == "" || sub == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		switch {
		case info.IsDir():
			return tw.WriteHeader(&tar.Header{Name: sub + "/", Mode: int64(info.Mode().Perm()), ModTime: info.ModTime(), Typeflag: tar.TypeDir})
		case info.Mode().IsRegular():
			f, ok, err := fileops.OpenRegular(root, filepath.FromSlash(p), info)
			if err != nil || !ok {
				return nil
			}
			defer f.Close()
			// 边打包边有人写时，文件可能变长，只取遍历时的大小，否则 tar 会报错。
			if err := tw.WriteHeader(&tar.Header{Name: sub, Mode: int64(info.Mode().Perm()), Size: info.Size(), ModTime: info.ModTime(), Typeflag: tar.TypeReg}); err != nil {
				return err
			}
			n, err := io.CopyN(tw, f, info.Size())
			if errors.Is(err, io.EOF) && n < info.Size() {
				return fmt.Errorf("%s 在打包时变短了", sub)
			}
			return err
		}
		return nil
	})
}

// lockForWrite 写文件前拿容器的锁：部署、快照恢复进行中不能改文件。
func (m *Manager) lockForWrite(projectID, container string) (func(), error) {
	l := m.lock(projectID, container)
	if !l.TryLock() {
		return nil, invalid("容器正在进行其他操作，请稍后重试")
	}
	return l.Unlock, nil
}

// uploadLockWait 是上传的文件写进卷之前最多等多久容器的锁（别的上传正在写进卷时）。
const uploadLockWait = 2 * time.Minute

// lockForWriteWait 和 lockForWrite 一样，但锁被占着时每隔一会儿再试，最多等 wait。
func (m *Manager) lockForWriteWait(ctx context.Context, projectID, container string, wait time.Duration) (func(), error) {
	deadline := time.Now().Add(wait)
	for {
		unlock, err := m.lockForWrite(projectID, container)
		if err == nil || !time.Now().Before(deadline) {
			return unlock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// writeRootFile 原子地写一个文件：先写临时文件，再改名。目标是符号链接时替换链接本身，不写到它指向的地方。
// 调用方持有容器的锁，所以快照里不会有这个临时文件。
func writeRootFile(root *os.Root, rel string, r io.Reader, mode fs.FileMode, uid, gid int) (int64, error) {
	dir := filepath.Dir(rel)
	if dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return 0, fileErr(err)
		}
	}
	guard := metrics.DiskGuard{Dir: filepath.Join(root.Name(), dir)}
	if staged, ok := r.(*os.File); ok {
		info, err := staged.Stat()
		if err != nil {
			return 0, err
		}
		guard.Bulk = true
		if err := metrics.CheckBulk(guard.Dir, info.Size()); err != nil {
			return 0, err
		}
	}
	suffix := make([]byte, 6)
	_, _ = rand.Read(suffix)
	tmp := filepath.Join(dir, ".nagi-tmp-"+hex.EncodeToString(suffix))
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return 0, fileErr(err)
	}
	n, err := io.Copy(guard.Writer(f), r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = root.Remove(tmp)
		return 0, fileErr(err) // 例如磁盘写满。
	}
	_ = root.Chmod(tmp, mode)
	if uid >= 0 {
		_ = root.Chown(tmp, uid, gid) // 不是 root 运行（开发机）时改不了，不影响内容。
	}
	if err := root.Rename(tmp, rel); err != nil {
		_ = root.Remove(tmp)
		return 0, fileErr(err)
	}
	return n, nil
}

// stageUpload 把上传的内容写进卷外面的暂存目录，返回暂存文件。没传完的内容不能放进卷：容器看得见，快照也会带上。
// 失败时不留下文件。节点中途重启留下的旧文件顺便清掉。
func stageUpload(dir string, r io.Reader) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if old, err := os.ReadDir(dir); err == nil {
		for _, e := range old {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > uploadStagingKeep {
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	if err := metrics.CheckBulk(dir, 0); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, "upload-")
	if err != nil {
		return "", err
	}
	guard := metrics.DiskGuard{Dir: dir, Bulk: true}
	_, err = io.Copy(guard.Writer(f), r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// inheritedOwner 决定新文件的权限和属主：覆盖时沿用原文件，新建时跟随所在目录（容器常以非 root 运行）。
func inheritedOwner(root *os.Root, rel string) (fs.FileMode, int, int) {
	if info, err := root.Lstat(rel); err == nil && info.Mode().IsRegular() {
		uid, gid := fileOwner(info)
		return info.Mode().Perm(), uid, gid
	}
	for dir := filepath.Dir(rel); ; dir = filepath.Dir(dir) {
		if info, err := root.Lstat(dir); err == nil && info.IsDir() {
			uid, gid := fileOwner(info)
			return 0o644, uid, gid
		}
		if dir == "." {
			return 0o644, -1, -1
		}
	}
}

// UploadCheck 是写入前对目标文件的要求，拿到锁后检查，检查和写入之间面板不会插进别的写入。
type UploadCheck struct {
	ExpectedSHA256 string // 现在文件的 SHA-256，空表示不检查
	CreateOnly     bool   // 只新建，已经存在就拒绝
}

// verify 按要求检查 rel。不是普通文件（例如换成了符号链接）算作已被修改。
func (c UploadCheck) verify(root *os.Root, rel string) error {
	if c.ExpectedSHA256 == "" && !c.CreateOnly {
		return nil
	}
	info, err := root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		if c.ExpectedSHA256 != "" {
			return ErrFileChanged
		}
		return nil
	} else if err != nil {
		return fileErr(err)
	}
	if c.CreateOnly {
		return ErrFileExists
	}
	// 拿着容器的锁，打开时不能卡住（换成了管道），也不能读到别的文件（换成了设备文件）。
	f, ok, err := fileops.OpenRegular(root, rel, info)
	if err != nil {
		return fileErr(err)
	}
	if !ok {
		return ErrFileChanged
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, info.Size()+1))
	if err != nil {
		return fileErr(err)
	}
	if n != info.Size() { // 读的时候变长或变短了
		return ErrFileChanged
	}
	if !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), c.ExpectedSHA256) {
		return ErrFileChanged
	}
	return nil
}

// UploadVolumeFile 把 r 写到卷里的 ref.path，已有的文件被覆盖（check 有要求时先检查）。
// 传输可能很慢甚至卡住，所以传输时不占容器的锁，先写到暂存目录，传完拿到锁才写进卷，不挡部署和快照。
// beforeCommit 在拿到锁后调用：传输期间容器可能已经被切走，这时要放弃，否则文件写在了不再用的副本上。
func (m *Manager) UploadVolumeFile(ctx context.Context, ref *nagiv1.VolumeFileRef, r io.Reader, check UploadCheck, beforeCommit func() error) (int64, error) {
	rel, err := cleanVolumePath(ref.GetPath())
	if err != nil {
		return 0, err
	}
	if rel == "." {
		return 0, invalid("请填写文件名")
	}
	// 同时上传的几个文件（见 web/src/lib/utils.ts 的 uploadConcurrency）各自拿锁写进卷，拿不到时等一等；
	// 部署、快照恢复这类长操作等不到就报错：传之前只等一小会儿，免得白传；传完再写进卷时多等一些。
	unlock, err := m.lockForWriteWait(ctx, ref.GetProjectId(), ref.GetContainer(), 10*time.Second)
	if err != nil {
		return 0, err
	}
	unlock()
	root, s, err := m.volumeRoot(ctx, ref)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	if info, err := root.Lstat(rel); err == nil && info.IsDir() {
		return 0, invalid("此处已有同名目录")
	}
	staged, err := stageUpload(containerPaths{root: s.GetDir()}.stagingDir(), r)
	if err != nil {
		return 0, err
	}
	defer os.Remove(staged)

	unlock, err = m.lockForWriteWait(ctx, ref.GetProjectId(), ref.GetContainer(), uploadLockWait)
	if err != nil {
		return 0, err
	}
	defer unlock()
	if err := beforeCommit(); err != nil {
		return 0, err
	}
	if err := check.verify(root, rel); err != nil {
		return 0, err
	}
	f, err := os.Open(staged)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	mode, uid, gid := inheritedOwner(root, rel)
	return writeRootFile(root, rel, f, mode, uid, gid)
}

// DeleteVolumeFile 删除卷里的文件或目录。不能删卷的根目录。符号链接只删链接本身。
func (m *Manager) DeleteVolumeFile(ctx context.Context, ref *nagiv1.VolumeFileRef) error {
	rel, err := cleanVolumePath(ref.GetPath())
	if err != nil {
		return err
	}
	if rel == "." {
		return invalid("不能删除卷的根目录")
	}
	unlock, err := m.lockForWrite(ref.GetProjectId(), ref.GetContainer())
	if err != nil {
		return err
	}
	defer unlock()
	root, _, err := m.volumeRoot(ctx, ref)
	if err != nil {
		return err
	}
	defer root.Close()
	if _, err := root.Lstat(rel); err != nil {
		return fileErr(err)
	}
	return fileErr(root.RemoveAll(rel))
}

// CreateVolumeDir 在卷里建目录，属主跟随上级目录。
func (m *Manager) CreateVolumeDir(ctx context.Context, ref *nagiv1.VolumeFileRef) error {
	rel, err := cleanVolumePath(ref.GetPath())
	if err != nil {
		return err
	}
	if rel == "." {
		return invalid("请填写目录名")
	}
	unlock, err := m.lockForWrite(ref.GetProjectId(), ref.GetContainer())
	if err != nil {
		return err
	}
	defer unlock()
	root, _, err := m.volumeRoot(ctx, ref)
	if err != nil {
		return err
	}
	defer root.Close()
	_, uid, gid := inheritedOwner(root, rel)
	if err := root.MkdirAll(rel, 0o755); err != nil {
		return fileErr(err)
	}
	if uid >= 0 {
		_ = root.Chown(rel, uid, gid)
	}
	return nil
}

// RestoreVolumeFile 把快照里的文件或目录恢复到卷里原来的位置。只覆盖快照里有的文件，别的不动；
// 符号链接不恢复。经 os.Root 写入，所以卷里被换成指向外面的链接也不会写到外面。
func (m *Manager) RestoreVolumeFile(ctx context.Context, ref *nagiv1.VolumeFileRef) error {
	rel, err := cleanVolumePath(ref.GetPath())
	if err != nil {
		return err
	}
	if ref.GetSnapshotId() == "" {
		return invalid("请指定快照")
	}
	unlock, err := m.lockForWrite(ref.GetProjectId(), ref.GetContainer())
	if err != nil {
		return err
	}
	defer unlock()
	root, s, err := m.volumeRoot(ctx, ref)
	if err != nil {
		return err
	}
	defer root.Close()
	rep, err := m.openRepo(ctx, s)
	if err != nil {
		return err
	}
	defer rep.Close(ctx)
	base := filepath.ToSlash(rel)
	return rep.WalkFiles(ctx, ref.GetSnapshotId(), snapshotVolumePath(ref.GetVolume(), rel), func(sub string, f snapshot.FileInfo, open func() (io.ReadCloser, error)) error {
		if f.IsSymlink {
			return nil
		}
		dest := filepath.FromSlash(path.Join(base, sub))
		if f.IsDir {
			if dest == "." {
				return nil
			}
			return fileErr(root.MkdirAll(dest, 0o755))
		}
		if open == nil {
			return nil
		}
		r, err := open()
		if err != nil {
			return err
		}
		defer r.Close()
		uid, gid := f.UID, f.GID
		_, err = writeRootFile(root, dest, r, f.Mode.Perm(), uid, gid)
		return err
	})
}
