// Package snapshot 用内嵌的 kopia 给容器做快照。每个容器一个 kopia 仓库，放在容器目录的 backups/ 下，
// 增量、去重、加密。仓库密码由面板生成和保存，随配置下发；连接配置和缓存放在节点目录，不随容器走。
package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io"
	stdfs "io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/SIPC/nagi/internal/agent/metrics"
	"github.com/kopia/kopia/fs"
	"github.com/kopia/kopia/fs/virtualfs"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/filesystem"
	"github.com/kopia/kopia/repo/content"
	"github.com/kopia/kopia/repo/maintenance"
	"github.com/kopia/kopia/repo/manifest"
	"github.com/kopia/kopia/repo/object"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/restore"
	"github.com/kopia/kopia/snapshot/snapshotfs"
	"github.com/kopia/kopia/snapshot/snapshotmaintenance"
	"github.com/kopia/kopia/snapshot/upload"
)

// Kind 是快照的种类，每种是一个独立的快照来源，各自有保留策略。
type Kind string

const (
	// Scheduled 定时快照：data/、volumes/、config/。保留最近 24 小时每小时一份、7 天每天一份、4 周每周一份。
	Scheduled Kind = "scheduled"
	// Manual 手动快照，内容同定时快照。保留最近 20 份。
	Manual Kind = "manual"
	// PreDeploy 部署前的运行数据：volumes/ 和 data/（恢复时只用保留路径）。保留最近 20 份。
	PreDeploy Kind = "predeploy"
	// Version 版本文件：data/ 中除保留路径以外的内容。保留最近 20 份。
	Version Kind = "version"
)

func intp(v int) *policy.OptionalInt {
	o := policy.OptionalInt(v)
	return &o
}

func retention(kind Kind) policy.RetentionPolicy {
	if kind == Scheduled {
		return policy.RetentionPolicy{
			KeepLatest: intp(1), KeepHourly: intp(24), KeepDaily: intp(7), KeepWeekly: intp(4),
			KeepMonthly: intp(0), KeepAnnual: intp(0),
		}
	}
	return policy.RetentionPolicy{
		KeepLatest: intp(20), KeepHourly: intp(0), KeepDaily: intp(0), KeepWeekly: intp(0),
		KeepMonthly: intp(0), KeepAnnual: intp(0),
	}
}

// Repo 是一个容器的快照仓库。
type Repo struct {
	rep   repo.Repository
	owner string
	// Limit 是定时、手动、部署前快照合计最多保留的份数，0 表示不限。每次做完这三种快照后按它删除最老的。
	Limit int
	// RestoreID 是本次部署要恢复的快照，创建安全副本时两种淘汰规则都须跳过它。
	RestoreID string
	// CheckWrite 由节点按仓库所在盘检查，上传协程可并发调用。
	CheckWrite func(int) error
}

type diskProgress struct {
	upload.NullUploadProgress
	check    func(int) error
	stop     context.CancelCauseFunc
	uploader *upload.Uploader
}

func (p *diskProgress) HashedBytes(n int64) {
	if err := p.check(int(n)); err != nil {
		p.stop(err)
		p.uploader.Cancel()
	}
}

// limited 是计入份数上限、可以手动删除的快照种类。版本文件不算，回滚要用。
var limited = []Kind{Scheduled, Manual, PreDeploy}

// ErrNotDeletable 表示这份快照不能删除（版本文件）。
var ErrNotDeletable = errors.New("snapshot not deletable")

// Deletable 判断这种快照能不能删除。
func Deletable(k Kind) bool { return k == Scheduled || k == Manual || k == PreDeploy }

// Open 打开容器的快照仓库，不存在时创建。
//   - owner：快照来源里的用户名，例如 <项目 ID>-<容器名>
//   - storageDir：容器目录的 backups/
//   - password：仓库密码
//   - stateDir：节点目录下这个仓库的连接配置和缓存
func Open(ctx context.Context, owner, storageDir, password, stateDir string) (*Repo, error) {
	if password == "" {
		return nil, errors.New("缺少快照仓库密码")
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	configFile := filepath.Join(stateDir, "repository.config")
	if _, err := os.Stat(configFile); errors.Is(err, os.ErrNotExist) {
		if err := connect(ctx, storageDir, configFile, filepath.Join(stateDir, "cache"), password); err != nil {
			return nil, err
		}
	}
	rep, err := repo.Open(ctx, configFile, password, &repo.Options{})
	if err != nil {
		// 项目目录被移动过等情况，连接配置失效，重新连接一次。
		os.Remove(configFile)
		if err := connect(ctx, storageDir, configFile, filepath.Join(stateDir, "cache"), password); err != nil {
			return nil, err
		}
		if rep, err = repo.Open(ctx, configFile, password, &repo.Options{}); err != nil {
			return nil, fmt.Errorf("打开快照仓库: %w", err)
		}
	}
	return &Repo{rep: rep, owner: owner}, nil
}

func connect(ctx context.Context, storageDir, configFile, cacheDir, password string) error {
	if err := os.MkdirAll(storageDir, 0o700); err != nil {
		return err
	}
	st, err := filesystem.New(ctx, &filesystem.Options{Path: storageDir}, true)
	if err != nil {
		return err
	}
	defer st.Close(ctx)
	if err := repo.Initialize(ctx, st, &repo.NewRepositoryOptions{}, password); err != nil && !errors.Is(err, repo.ErrAlreadyInitialized) {
		return fmt.Errorf("创建快照仓库: %w", err)
	}
	return repo.Connect(ctx, configFile, st, password, &repo.ConnectOptions{
		CachingOptions: content.CachingOptions{CacheDirectory: cacheDir},
	})
}

// Close 关闭仓库。
func (r *Repo) Close(ctx context.Context) error { return r.rep.Close(ctx) }

func (r *Repo) source(kind Kind) snapshot.SourceInfo {
	return snapshot.SourceInfo{Host: "nagi", UserName: r.owner, Path: "/" + string(kind)}
}

// Dir 是快照里的一个目录：Name 是快照里的名字，Path 是节点上的实际路径。
// Name 可以是两级（例如 project/postgres），同一个前缀的放进快照里的同一个目录。
type Dir struct {
	Name string
	Path string
	// Existing：必须已经存在，不存在时报错，不替它创建（现有目录里的子目录不归 Nagi 管）。
	Existing bool
}

// Create 给几个目录做一份快照。ignore 是忽略规则（gitignore 语法，相对快照根目录，例如 /data/uploads/）。
// 返回快照 ID。做完后按这一种快照的保留策略清理旧快照。
func (r *Repo) Create(ctx context.Context, kind Kind, dirs []Dir, ignore []string, tags map[string]string) (string, error) {
	id, _, err := r.CreateWithRoot(ctx, kind, dirs, ignore, tags)
	return id, err
}

// CreateWithRoot 同 Create，另外返回快照内容的根对象 ID：内容完全相同的两份快照，根对象 ID 相同，
// 可以用来判断文件有没有变化。
func (r *Repo) CreateWithRoot(ctx context.Context, kind Kind, dirs []Dir, ignore []string, tags map[string]string) (string, string, error) {
	var entries []fs.Entry
	groups := map[string][]fs.Entry{}
	var order []string
	for _, d := range dirs {
		if d.Existing {
			// Lstat：最后一级是符号链接时由 openSource 拒绝，不跟随（见 source.go 的 openDirNoFollow）。
			if info, err := os.Lstat(d.Path); err != nil || !info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
				return "", "", fmt.Errorf("目录 %s 不存在", d.Path)
			}
		} else if err := os.MkdirAll(d.Path, 0o755); err != nil {
			return "", "", err
		}
		parent, name, nested := strings.Cut(d.Name, "/")
		if !nested {
			name = d.Name
		}
		// 不用 kopia 的 localfs：它会跟随容器换上的符号链接、卡在 FIFO 上（见 source.go）。
		dir, closer, err := openSource(d.Path, name)
		if err != nil {
			return "", "", err
		}
		defer closer.Close()
		if !nested {
			entries = append(entries, dir)
			continue
		}
		if _, ok := groups[parent]; !ok {
			order = append(order, parent)
		}
		groups[parent] = append(groups[parent], dir)
	}
	for _, parent := range order {
		entries = append(entries, virtualfs.NewStaticDirectory(parent, groups[parent]))
	}
	root := virtualfs.NewStaticDirectory("root", entries)

	si := r.source(kind)
	pol := &policy.Policy{
		RetentionPolicy: retention(kind),
		FilesPolicy:     policy.FilesPolicy{IgnoreRules: ignore},
	}
	tree := policy.BuildTree(map[string]*policy.Policy{".": pol}, policy.DefaultPolicy)

	var id manifest.ID
	var rootID string
	// 失败（超时、取消）时也提交已经写好的内容：下次重试直接复用，不会每次重新上传、留下一批新的数据包
	// （见 docs/snapshot.md#失败与退避）。会话用不随调用方取消的 ctx，否则超时以后提交也会失败；上传和读写记录用调用方的 ctx。
	// 快照记录和保留规则在上传完整以后才写，所以失败时不会留下不完整的快照。
	err := repo.WriteSession(context.WithoutCancel(ctx), r.rep, repo.WriteSessionOptions{Purpose: "nagi snapshot", FlushOnFailure: true}, func(_ context.Context, w repo.RepositoryWriter) error {
		prev, err := snapshot.ListSnapshots(ctx, w, si)
		if err != nil {
			return err
		}
		sort.Slice(prev, func(i, j int) bool { return prev[i].StartTime.After(prev[j].StartTime) })
		if len(prev) > 1 {
			prev = prev[:1]
		}
		u := upload.NewUploader(w)
		if r.CheckWrite != nil {
			if err := r.CheckWrite(0); err != nil {
				return err
			}
			var stop context.CancelCauseFunc
			ctx, stop = context.WithCancelCause(ctx)
			defer stop(nil)
			u.Progress = &diskProgress{check: r.CheckWrite, stop: stop, uploader: u}
		}
		man, err := u.Upload(ctx, root, tree, si, prev...)
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if err != nil {
			return err
		}
		if man.IncompleteReason != "" {
			return fmt.Errorf("快照未完成：%s", man.IncompleteReason)
		}
		if man.RootEntry != nil {
			rootID = man.RootEntry.ObjectID.String()
		}
		man.Tags = map[string]string{"kind": string(kind)}
		for k, v := range tags {
			man.Tags[k] = v
		}
		if id, err = snapshot.SaveSnapshot(ctx, w, man); err != nil {
			return err
		}
		if err := policy.SetPolicy(ctx, w, si, pol); err != nil {
			return err
		}
		expired, err := policy.ApplyRetentionPolicy(ctx, w, si, false)
		if err != nil {
			return err
		}
		for _, old := range expired {
			if string(old) != r.RestoreID {
				if err := w.DeleteManifest(ctx, old); err != nil {
					return err
				}
			}
		}
		if Deletable(kind) {
			return r.applyLimit(ctx, w)
		}
		return nil
	})
	return string(id), rootID, err
}

// applyLimit 删除超出份数上限的最老的快照。
func (r *Repo) applyLimit(ctx context.Context, w repo.RepositoryWriter) error {
	if r.Limit <= 0 {
		return nil
	}
	var all []*snapshot.Manifest
	for _, k := range limited {
		mans, err := snapshot.ListSnapshots(ctx, w, r.source(k))
		if err != nil {
			return err
		}
		all = append(all, mans...)
	}
	if len(all) <= r.Limit {
		return nil
	}
	sort.Slice(all, func(i, j int) bool { return all[i].StartTime.After(all[j].StartTime) })
	for _, m := range all[r.Limit:] {
		if len(m.Pins) > 0 || string(m.ID) == r.RestoreID {
			continue
		}
		if err := w.DeleteManifest(ctx, m.ID); err != nil {
			return err
		}
	}
	return nil
}

// TrimScheduled 按去重后的有效文件内容计算预算，不把等待维护的旧包再算一遍。
// 每次维护最多淘汰一份有独占内容的旧定时快照。
func (r *Repo) TrimScheduled(ctx context.Context, budget int64) (string, error) {
	if budget <= 0 {
		return "", nil
	}
	all, err := r.manifests(ctx)
	if err != nil {
		return "", err
	}
	sort.Slice(all, func(i, j int) bool { return all[i].StartTime.After(all[j].StartTime) })
	var candidates []*snapshot.Manifest
	count := 0
	for _, m := range all {
		if m.Source == r.source(Scheduled) && m.IncompleteReason == "" {
			count++
			if count > 3 && len(m.Pins) == 0 {
				candidates = append(candidates, m)
			}
		}
	}
	if len(candidates) == 0 {
		return "", nil
	}
	usage, err := r.measure(ctx, all)
	if err != nil || usage.Total <= budget {
		return "", err
	}
	for i := len(candidates) - 1; i >= 0; i-- {
		id := string(candidates[i].ID)
		if usage.Exclusive[id] > 0 {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return id, r.Delete(ctx, id)
		}
	}
	return "", nil
}

func (r *Repo) manifests(ctx context.Context) ([]*snapshot.Manifest, error) {
	ids, err := snapshot.ListSnapshotManifests(ctx, r.rep, nil, nil)
	if err != nil {
		return nil, err
	}
	return snapshot.LoadSnapshots(ctx, r.rep, ids)
}

type Storage struct {
	Total             int64
	ByKind, Exclusive map[string]int64
}

// Analyze 与预算共用统计口径。列表和统计取自同一批清单。
func (r *Repo) Analyze(ctx context.Context) ([]Info, *Storage, error) {
	all, err := r.manifests(ctx)
	if err != nil {
		return nil, nil, err
	}
	usage, err := r.measure(ctx, all)
	if err != nil {
		return nil, nil, err
	}
	var list []Info
	for _, m := range all {
		if kind := r.kind(m); kind != "" {
			list = append(list, summary(m, kind))
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Time.After(list[j].Time) })
	return list, usage, nil
}

func (r *Repo) kind(m *snapshot.Manifest) Kind {
	for _, k := range []Kind{Scheduled, Manual, PreDeploy, Version} {
		if m.Source == r.source(k) {
			return k
		}
	}
	return ""
}

func (r *Repo) measure(ctx context.Context, all []*snapshot.Manifest) (*Storage, error) {
	// 同一块在一份快照内重复出现仍算独占；跨快照与跨类型分别判断。
	// 每份清单用独立的 walker，否则 Kopia 会跳过前面见过的整棵子树。
	type ref struct {
		single *snapshot.Manifest
		kind   Kind
		bytes  int64
	}
	owners := make(map[content.ID]ref)
	u := &Storage{ByKind: map[string]int64{}, Exclusive: map[string]int64{}}
	for _, m := range all {
		kind := r.kind(m)
		root, err := snapshotfs.SnapshotRoot(r.rep, m)
		if err != nil {
			return nil, err
		}
		walker, err := snapshotfs.NewTreeWalker(ctx, snapshotfs.TreeWalkerOptions{
			Parallelism: 1,
			EntryCallback: func(ctx context.Context, e fs.Entry, oid object.ID, _ string) error {
				if e.IsDir() || ctx.Err() != nil {
					return ctx.Err()
				}
				blocks, err := r.rep.VerifyObject(ctx, oid)
				if err != nil {
					return err
				}
				for _, block := range blocks {
					if owner, seen := owners[block]; seen {
						if owner.single != m {
							owner.single = nil
						}
						if owner.kind != kind {
							owner.kind = ""
						}
						owners[block] = owner
						continue
					}
					if len(owners) >= 500_000 {
						return errors.New("快照统计超过 50 万个内容块，已停止分析")
					}
					info, err := r.rep.ContentInfo(ctx, block)
					if err != nil {
						return err
					}
					owners[block] = ref{m, kind, int64(info.PackedLength)}
				}
				return nil
			},
		})
		if err != nil {
			return nil, err
		}
		err = walker.Process(ctx, root, string(m.ID))
		walker.Close(ctx)
		if err != nil {
			return nil, err
		}
	}
	for _, owner := range owners {
		u.Total += owner.bytes
		if owner.kind != "" {
			u.ByKind[string(owner.kind)] += owner.bytes
		}
		if owner.single != nil {
			u.Exclusive[string(owner.single.ID)] += owner.bytes
		}
	}
	return u, ctx.Err()
}

// Delete 删除一份定时、手动或部署前快照。占用的空间在之后的维护里回收。
func (r *Repo) Delete(ctx context.Context, id string) error {
	return repo.WriteSession(ctx, r.rep, repo.WriteSessionOptions{Purpose: "nagi delete snapshot"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		man, err := snapshot.LoadSnapshot(ctx, w, manifest.ID(id))
		if err != nil {
			return fmt.Errorf("读取快照: %w", err)
		}
		// 按快照来源判断种类，别的来源（版本文件）不能删。
		if !Deletable(r.kind(man)) || len(man.Pins) > 0 {
			return ErrNotDeletable
		}
		return w.DeleteManifest(ctx, man.ID)
	})
}

// Info 是快照的摘要信息。
type Info struct {
	ID   string
	Kind Kind
	Time time.Time
	Size int64
	Tags map[string]string
}

func summary(m *snapshot.Manifest, k Kind) Info {
	info := Info{ID: string(m.ID), Kind: k, Time: m.StartTime.ToTime(), Tags: m.Tags}
	if m.RootEntry != nil && m.RootEntry.DirSummary != nil {
		info.Size = m.RootEntry.DirSummary.TotalFileSize
	}
	return info
}

// List 列出某一种快照，最新的在前。kind 为空时列出全部。
func (r *Repo) List(ctx context.Context, kinds ...Kind) ([]Info, error) {
	if len(kinds) == 0 {
		kinds = []Kind{Scheduled, Manual, PreDeploy, Version}
	}
	var out []Info
	for _, k := range kinds {
		mans, err := snapshot.ListSnapshots(ctx, r.rep, r.source(k))
		if err != nil {
			return nil, err
		}
		for _, m := range mans {
			out = append(out, summary(m, k))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out, nil
}

// FileInfo 是快照里的一个文件或目录。
type FileInfo struct {
	Name      string
	IsDir     bool
	IsSymlink bool
	Size      int64
	Modified  time.Time
	Mode      stdfs.FileMode
	UID, GID  int
}

func fileInfo(e fs.Entry) FileInfo {
	mode := e.Mode()
	owner := e.Owner()
	return FileInfo{
		Name: e.Name(), IsDir: mode.IsDir(), IsSymlink: mode&stdfs.ModeSymlink != 0, Size: e.Size(), Modified: e.ModTime(),
		Mode: mode, UID: int(owner.UserID), GID: int(owner.GroupID),
	}
}

// entry 找到快照里 name 指向的文件或目录，name 用 / 分隔。
func (r *Repo) entry(ctx context.Context, id, name string) (fs.Entry, error) {
	man, err := snapshot.LoadSnapshot(ctx, r.rep, manifest.ID(id))
	if err != nil {
		return nil, fmt.Errorf("读取快照: %w", err)
	}
	root, err := snapshotfs.SnapshotRoot(r.rep, man)
	if err != nil {
		return nil, err
	}
	// 经过 safeDir：快照里的文件名不可信（见 safename.go）。
	child := safeEntry(root)
	for _, part := range strings.Split(name, "/") {
		dir, ok := child.(fs.Directory)
		if !ok {
			return nil, fmt.Errorf("快照里没有 %s", name)
		}
		if child, err = dir.Child(ctx, part); err != nil {
			return nil, fmt.Errorf("快照里没有 %s: %w", name, err)
		}
	}
	return child, nil
}

// Stat 返回快照里一个文件或目录的信息。
func (r *Repo) Stat(ctx context.Context, id, name string) (FileInfo, error) {
	e, err := r.entry(ctx, id, name)
	if err != nil {
		return FileInfo{}, err
	}
	return fileInfo(e), nil
}

// ListDir 列出快照里的一个目录。
func (r *Repo) ListDir(ctx context.Context, id, name string) ([]FileInfo, error) {
	e, err := r.entry(ctx, id, name)
	if err != nil {
		return nil, err
	}
	dir, ok := e.(fs.Directory)
	if !ok {
		return nil, fmt.Errorf("%s 不是目录", name)
	}
	entries, err := fs.GetAllEntries(ctx, dir)
	if err != nil {
		return nil, err
	}
	out := make([]FileInfo, 0, len(entries))
	for _, c := range entries {
		out = append(out, fileInfo(c))
	}
	return out, nil
}

// WalkFiles 遍历快照里 name 下面的所有文件和目录（包括 name 本身，sub 为空），sub 是相对 name 的路径。
// 普通文件的 open 用来读内容，其他的 open 是 nil。
func (r *Repo) WalkFiles(ctx context.Context, id, name string, fn func(sub string, f FileInfo, open func() (io.ReadCloser, error)) error) error {
	e, err := r.entry(ctx, id, name)
	if err != nil {
		return err
	}
	return walkEntry(ctx, e, "", fn)
}

func walkEntry(ctx context.Context, e fs.Entry, sub string, fn func(string, FileInfo, func() (io.ReadCloser, error)) error) error {
	var open func() (io.ReadCloser, error)
	if f, ok := e.(fs.File); ok && e.Mode().IsRegular() {
		open = func() (io.ReadCloser, error) { return f.Open(ctx) }
	}
	if err := fn(sub, fileInfo(e), open); err != nil {
		return err
	}
	dir, ok := e.(fs.Directory)
	if !ok {
		return nil
	}
	return fs.IterateEntries(ctx, dir, func(ctx context.Context, c fs.Entry) error {
		return walkEntry(ctx, c, path.Join(sub, c.Name()), fn)
	})
}

// Restore 把快照里的目录 name 恢复到 target。name 是顶层目录名，也可以用 / 指向里面的子目录
// （例如 container.web/data）。target 里多余的文件会被删除，
// 所以调用方要先决定好恢复到哪里（例如先恢复到临时目录，再按保留路径合并）。
func (r *Repo) Restore(ctx context.Context, id, name, target string) error {
	if err := r.CheckRestore(ctx, id, []Dir{{Name: name, Path: target}}); err != nil {
		return err
	}
	child, err := r.entry(ctx, id, name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	out := &restore.FilesystemOutput{
		WriteFilesAtomically:   true,
		TargetPath:             target,
		OverwriteDirectories:   true,
		OverwriteFiles:         true,
		OverwriteSymlinks:      true,
		IgnorePermissionErrors: true,
	}
	if err := out.Init(ctx); err != nil {
		return err
	}
	// RestoreDirEntryAtDepth 默认 0 表示"浅恢复"（只生成占位文件），这里要完整恢复。
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var mu sync.Mutex
	var lastBytes int64
	var lastEntries int32
	progress := func(_ context.Context, s restore.Stats) {
		mu.Lock()
		defer mu.Unlock()
		n := s.RestoredFileCount + s.RestoredDirCount + s.RestoredSymlinkCount
		if s.RestoredTotalFileSize-lastBytes >= metrics.DiskCheckEvery || n-lastEntries >= 256 {
			lastBytes, lastEntries = s.RestoredTotalFileSize, n
			if err := metrics.CheckDisk(target, 0); err != nil {
				stop(err)
			}
		}
	}
	_, err = restore.Entry(ctx, r.rep, out, child, restore.Options{Parallel: 4, DeleteExtra: true, RestoreDirEntryAtDepth: math.MaxInt32, ProgressCallback: progress})
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

func (r *Repo) CheckRestore(ctx context.Context, id string, dirs []Dir) error {
	return make(RestoreSpace).Add(ctx, r, id, dirs)
}

// RestoreSpace 按目标盘合计多个恢复点的逻辑大小，包括恢复到临时目录的副本。
type RestoreSpace map[uint64]struct{ bytes, entries int64 }

func (byDevice RestoreSpace) Add(ctx context.Context, r *Repo, id string, dirs []Dir) error {
	for _, d := range dirs {
		e, err := r.entry(ctx, id, d.Name)
		if d.Existing && errors.Is(err, fs.ErrEntryNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		dir, ok := e.(safeDir)
		if !ok {
			return fmt.Errorf("快照里没有 %s", d.Name)
		}
		s, err := dir.Directory.(fs.DirectoryWithSummary).Summary(ctx)
		if err != nil {
			return err
		}
		p := filepath.Clean(d.Path)
		info, err := os.Stat(p)
		for os.IsNotExist(err) && filepath.Dir(p) != p {
			p = filepath.Dir(p)
			info, err = os.Stat(p)
		}
		if err != nil {
			return err
		}
		dev := uint64(info.Sys().(*syscall.Stat_t).Dev)
		n := byDevice[dev]
		n.bytes += s.TotalFileSize
		n.entries += s.TotalFileCount + s.TotalDirCount + s.TotalSymlinkCount
		byDevice[dev] = n
		if err := metrics.CheckRestore(p, n.bytes, n.entries); err != nil {
			return err
		}
	}
	return nil
}

// Verify 检查仓库里每份快照的目录和文件都还在：每个对象的内容都在索引里，所在的数据包也都在。不读文件内容。
func (r *Repo) Verify(ctx context.Context) error {
	dr, ok := r.rep.(repo.DirectRepository)
	if !ok {
		return errors.New("快照仓库不支持检查")
	}
	blobs, err := blob.ReadBlobMap(ctx, dr.BlobReader())
	if err != nil {
		return err
	}
	ids, err := snapshot.ListSnapshotManifests(ctx, r.rep, nil, nil)
	if err != nil {
		return err
	}
	mans, err := snapshot.LoadSnapshots(ctx, r.rep, ids)
	if err != nil {
		return err
	}
	v := snapshotfs.NewVerifier(ctx, r.rep, snapshotfs.VerifierOptions{Parallelism: 4, MaxErrors: 10, FileQueueLength: 1000, BlobMap: blobs})
	res, err := v.InParallel(ctx, func(tw *snapshotfs.TreeWalker) error {
		for _, m := range mans {
			if m.RootEntry == nil {
				continue
			}
			root, err := snapshotfs.SnapshotRoot(r.rep, m)
			if err != nil {
				return err
			}
			tw.Process(ctx, root, string(m.ID))
		}
		return nil
	})
	if err != nil {
		return err
	}
	if res.ErrorCount > 0 {
		return fmt.Errorf("%d 处数据缺失，例如：%v", res.ErrorCount, res.Errors[0])
	}
	return nil
}

// Maintain 运行 kopia 的完整维护：回收已经没有快照引用的数据，释放磁盘空间。
// 默认使用 kopia 的安全参数，被删除的数据要过一段时间（约一两天）才真正删掉，避免影响正在进行的快照。
// immediate 只用于测试，立即回收。
func (r *Repo) Maintain(ctx context.Context, immediate bool) error {
	dr, ok := r.rep.(repo.DirectRepository)
	if !ok {
		return errors.New("快照仓库不支持维护")
	}
	safety := maintenance.SafetyFull
	if immediate {
		safety = maintenance.SafetyNone
	}
	return repo.DirectWriteSession(ctx, dr, repo.WriteSessionOptions{Purpose: "nagi maintenance"}, func(ctx context.Context, dw repo.DirectRepositoryWriter) error {
		// 这个仓库只有本节点在写，force 跳过"维护所有者"的检查（项目迁移到新节点后所有者会变）。
		return snapshotmaintenance.Run(ctx, dw, maintenance.ModeFull, true, safety)
	})
}

// Tags 返回快照的标签。
func (r *Repo) Tags(ctx context.Context, id string) (map[string]string, error) {
	man, err := snapshot.LoadSnapshot(ctx, r.rep, manifest.ID(id))
	if err != nil {
		return nil, err
	}
	return man.Tags, nil
}
