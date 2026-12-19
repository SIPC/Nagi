package project

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/SIPC/nagi/internal/agent/compose"
	"github.com/SIPC/nagi/internal/agent/fileops"
	"github.com/SIPC/nagi/internal/agent/metrics"
	"github.com/SIPC/nagi/internal/agent/snapshot"
	"github.com/SIPC/nagi/internal/agent/store/nodestore"
	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// 快照（见 docs/snapshot.md）：每个容器一个 kopia 仓库，在容器目录的 backups/ 里。
//   - 定时和手动快照：容器的 data/ 和 volumes/；
//   - 部署前快照：有状态容器每次部署前保存一份运行数据，回滚时可以一起恢复；
//   - 版本文件：每次部署时 data/ 中除保留路径以外的内容，回滚时用。

const (
	pauseLimit          = 30 * time.Second
	failoverSnapshotGap = 15 * time.Minute
	maintainGap         = 24 * time.Hour
	// maintainRetry 是仓库维护失败以后多久再试。
	maintainRetry = time.Hour
)

// snapshotBackoff 是定时快照连续失败以后的重试间隔：第 1、2、3 次及以后。不会超过快照间隔本身。
var snapshotBackoff = []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute, 60 * time.Minute}

// errNotDue：拿到锁以后再看，已经不用做了（例如刚做过一份手动快照）。
var errNotDue = errors.New("还没到时间")

var snapshotIgnore = []string{"/data/.checkout/", "/data/.restore/"}

func (m *Manager) openRepo(ctx context.Context, s *nagiv1.ContainerSpec) (*snapshot.Repo, error) {
	id := uid(s.GetProjectId(), s.GetName())
	dir := containerPaths{root: s.GetDir()}.backupsDir()
	rep, err := snapshot.Open(ctx, id, dir, s.GetBackupPassword(), filepath.Join(m.stateDir, id))
	if err != nil {
		return nil, err
	}
	rep.Limit = int(spec.SnapshotLimit(s.GetSnapshotLimit()))
	rep.CheckWrite = (&metrics.DiskGuard{Dir: dir}).Check
	return rep, nil
}

// snapshotWithPause 做一份快照。有状态时暂停 label 选出的容器，30 秒内没做完就放弃本次快照。
// 到 30 秒就恢复容器，不等快照返回：本地读写不一定马上响应取消。恢复失败要报出来，不能当作已经恢复。
func (m *Manager) snapshotWithPause(ctx context.Context, rep *snapshot.Repo, label string, kind snapshot.Kind, dirs []snapshot.Dir, ignore []string, tags map[string]string, stateful bool, onLine func(string)) (string, error) {
	if !stateful {
		return rep.Create(ctx, kind, dirs, ignore, tags)
	}
	resume, err := m.docker.Pause(ctx, label)
	if err != nil {
		return "", fmt.Errorf("暂停容器: %w", err)
	}
	began := time.Now()
	onLine("已暂停容器，正在保存快照")
	sctx, cancel := context.WithTimeout(ctx, pauseLimit)
	defer cancel()
	timer := time.AfterFunc(pauseLimit, func() { _ = resume() })
	sid, err := rep.Create(sctx, kind, dirs, ignore, tags)
	timer.Stop()
	resumeErr := resume()
	if errors.Is(sctx.Err(), context.DeadlineExceeded) {
		// 超时以后才写完的快照，后半段是在容器恢复以后读的，数据可能不一致，不留。
		if sid != "" {
			_ = rep.Delete(context.WithoutCancel(ctx), sid)
		}
		err = fmt.Errorf("暂停达到 %d 秒仍未完成，已放弃本次快照（用时 %s，已写入的内容下次复用）", int(pauseLimit.Seconds()), time.Since(began).Round(time.Second))
		sid = ""
	}
	if resumeErr != nil {
		return "", errors.Join(fmt.Errorf("恢复容器失败，请立即检查容器状态：%w", resumeErr), err)
	}
	return sid, err
}

func dataDirs(mp containerPaths) []snapshot.Dir {
	return []snapshot.Dir{{Name: "data", Path: mp.dataDir()}, {Name: "volumes", Path: mp.volumesDir()}}
}

// snapshotDirs 是定时、手动和部署前快照包含的目录：data/、volumes/，以及现有目录里选了的子目录
// （快照里放在 project/<子目录>，见 docs/agent.md#现有目录）。
func snapshotDirs(s *nagiv1.ContainerSpec) []snapshot.Dir {
	dirs := dataDirs(containerPaths{root: s.GetDir()})
	cfg := s.GetConfig()
	for _, sub := range cfg.GetBackupPaths() {
		dirs = append(dirs, snapshot.Dir{Name: "project/" + sub, Path: filepath.Join(cfg.GetProjectDir(), sub), Existing: true})
	}
	return dirs
}

// restoreDirs 把快照里的这些目录原地恢复。快照里没有的（例如设置子目录以前拍的）跳过并提示。
func restoreDirs(ctx context.Context, rep *snapshot.Repo, sid string, dirs []snapshot.Dir, onLine func(string)) error {
	for _, d := range dirs {
		if d.Existing {
			if _, err := rep.Stat(ctx, sid, d.Name); err != nil {
				onLine("快照里没有 " + d.Path + "（拍这份快照时还没有纳入），保持不变")
				continue
			}
		}
		// 恢复是原地覆盖的，先删掉容器可能留下的符号链接（见 removeSymlinks）。
		if err := removeSymlinks(d.Path); err != nil {
			return err
		}
		if err := rep.Restore(ctx, sid, d.Name, d.Path); err != nil {
			return fmt.Errorf("恢复 %s: %w", d.Name, err)
		}
	}
	return nil
}

// TakeSnapshot 给容器做一份定时或手动快照：data/ 和 volumes/。有状态的容器快照时暂停。
func (m *Manager) TakeSnapshot(ctx context.Context, projectID, container string, kind snapshot.Kind, onLine func(string)) (string, error) {
	l := m.lock(projectID, container)
	l.Lock()
	defer l.Unlock()
	return m.takeSnapshot(ctx, projectID, container, kind, nil, onLine)
}

func (m *Manager) takeSnapshot(ctx context.Context, projectID, container string, kind snapshot.Kind, tags map[string]string, onLine func(string)) (sid string, err error) {
	onLine, finish := m.taskLog("snapshot."+string(kind), projectID, container, onLine)
	defer func() { finish(err) }()
	c, err := m.Get(ctx, projectID, container)
	if err != nil {
		return "", err
	}
	if c.Spec.GetVersion() == 0 {
		return "", invalid("容器 %s 还没有部署过", container)
	}
	if err := metrics.CheckDisk(containerPaths{root: c.Spec.GetDir()}.backupsDir(), 0); err != nil {
		return "", err
	}
	rep, err := m.openRepo(ctx, c.Spec)
	if err != nil {
		return "", err
	}
	defer rep.Close(ctx)
	sid, err = m.snapshotWithPause(ctx, rep, containerLabel(projectID, container), kind, snapshotDirs(c.Spec),
		snapshotIgnore, tags, c.Spec.GetStateful(), onLine)
	if err != nil {
		return "", err
	}
	// 记下时间并清掉失败退避。记不下来时，下一分钟会被当成还没做，所以要报出来。
	if err := m.nodeQ.SetContainerSnapshotTime(ctx, nodestore.SetContainerSnapshotTimeParams{LastSnapshot: time.Now().Unix(), ProjectID: projectID, Name: container}); err != nil {
		return sid, fmt.Errorf("快照已保存，但记录快照时间失败：%w", err)
	}
	onLine("快照已保存")
	return sid, nil
}

// fastGap 是设置了顶替的容器另外的快照间隔：每 15 分钟一次（与同步给热备的频率一致），关闭了定时快照也照做。其他容器为 0。
func (m *Manager) fastGap(s *nagiv1.ContainerSpec) time.Duration {
	if m.FastSnapshot != nil && m.FastSnapshot(s.GetProjectId(), s.GetName()) {
		return failoverSnapshotGap
	}
	return 0
}

// snapshotGap 是容器两份定时快照之间大致的间隔（见 spec.SnapshotGap）。
func (m *Manager) snapshotGap(s *nagiv1.ContainerSpec) time.Duration {
	return spec.SnapshotGap(spec.SnapshotScheduleOf(s), m.fastGap(s))
}

// snapshotDue：按计划到了时间（见 spec.SnapshotDue），而且不在失败退避里。
func (m *Manager) snapshotDue(c *Cached, now time.Time) bool {
	return spec.SnapshotDue(spec.SnapshotScheduleOf(c.Spec), c.LastSnapshot, now, m.fastGap(c.Spec)) && !now.Before(c.SnapshotRetryAt)
}

// retryDelay 是第 failures 次连续失败以后等多久再试：按 snapshotBackoff 逐级拉长，不超过快照间隔（至少 5 分钟）。
func retryDelay(failures int64, gap time.Duration) time.Duration {
	d := snapshotBackoff[min(int(max(failures, 1))-1, len(snapshotBackoff)-1)]
	return min(d, max(gap, snapshotBackoff[0]))
}

// lowDisk 检查容器目录所在磁盘的剩余空间（见 metrics.CheckDisk 和 docs/snapshot.md#失败与退避），不够时返回原因。读不到时不拦。
func lowDisk(dir string) string {
	var le *metrics.LowDiskError
	if !errors.As(metrics.CheckDisk(dir, 0), &le) {
		return ""
	}
	if le.Inodes > 0 {
		return fmt.Sprintf("磁盘可用的 inode 不足（剩余 %d 个，共 %d 个），已跳过定时快照", le.FreeInodes, le.Inodes)
	}
	return fmt.Sprintf("磁盘剩余空间不足（剩余 %.1f GiB，共 %.1f GiB），已跳过定时快照", float64(le.Free)/(1<<30), float64(le.Total)/(1<<30))
}

// scheduledSnapshot 做一份定时快照。拿到锁以后重新核对是否到期，失败时记下次数和下次重试的时间（存在节点数据库里，重启后照样生效）。
func (m *Manager) scheduledSnapshot(ctx context.Context, projectID, container string) error {
	l := m.lock(projectID, container)
	l.Lock()
	defer l.Unlock()
	c, err := m.Get(ctx, projectID, container)
	if err != nil {
		return err
	}
	now := time.Now()
	if c.Spec.GetVersion() == 0 || !m.snapshotDue(c, now) {
		return errNotDue
	}
	if msg := lowDisk(c.Spec.GetDir()); msg != "" {
		err = errors.New(msg)
	} else {
		_, err = m.takeSnapshot(ctx, projectID, container, snapshot.Scheduled, nil, func(string) {})
	}
	if err == nil {
		return nil
	}
	failures := c.SnapshotFailures + 1
	delay := retryDelay(failures, m.snapshotGap(c.Spec))
	// 超时取消以后也要记下退避，所以不用调用方的 ctx。
	if serr := m.nodeQ.SetContainerSnapshotRetry(context.WithoutCancel(ctx), nodestore.SetContainerSnapshotRetryParams{
		SnapshotFailures: failures, SnapshotRetryAt: now.Add(delay).Unix(), ProjectID: projectID, Name: container,
	}); serr != nil {
		err = errors.Join(err, fmt.Errorf("记录重试时间失败：%w", serr))
	}
	return fmt.Errorf("%w（连续第 %d 次失败，%d 分钟后重试）", err, failures, int(delay.Minutes()))
}

// SnapshotDue 由节点每分钟调用一次：给到期的容器做定时快照，再给到期的仓库做维护。两件事各自判断：
// 快照一直失败时维护照样做，失败留下的数据才能回收。task 是 "snapshot" 或 "maintain"。
// 每个容器各自在一个协程里运行、带超时，不等它们做完就返回（见 dueRuns）：一个容器卡住不拖住别的容器，
// 卡住或超时都按失败报告。上一轮还没结束的容器这一轮跳过。onResult 会在不同的协程里被调用。
func (m *Manager) SnapshotDue(ctx context.Context, onResult func(projectID, container, task string, err error)) {
	now := time.Now()
	for _, c := range m.List(ctx) {
		s := c.Spec
		if s.GetVersion() == 0 {
			continue
		}
		projectID, name := s.GetProjectId(), s.GetName()
		var tasks []dueTask
		if m.snapshotDue(c, now) {
			tasks = append(tasks, dueTask{"snapshot", func(ctx context.Context) error {
				return m.scheduledSnapshot(ctx, projectID, name)
			}})
		}
		if now.Sub(c.LastMaintain) >= maintainGap {
			tasks = append(tasks, dueTask{"maintain", func(ctx context.Context) error {
				return m.scheduledMaintain(ctx, s)
			}})
		}
		if len(tasks) == 0 {
			continue
		}
		m.due.start(ctx, uid(projectID, name), tasks, func(task string, err error) {
			if onResult != nil {
				onResult(projectID, name, task, err)
			}
		})
	}
}

// scheduledMaintain 做每天一次的仓库维护。失败了过一小时再试：把上次维护的时间记成「再过 maintainRetry 就满 24 小时」。
func (m *Manager) scheduledMaintain(ctx context.Context, s *nagiv1.ContainerSpec) error {
	err := m.maintain(ctx, s)
	if err == nil {
		return nil
	}
	// 超时取消以后也要记下来，所以不用调用方的 ctx。
	_ = m.nodeQ.SetContainerMaintenanceTime(context.WithoutCancel(ctx), nodestore.SetContainerMaintenanceTimeParams{
		LastMaintenance: time.Now().Add(maintainRetry - maintainGap).Unix(), ProjectID: s.GetProjectId(), Name: s.GetName(),
	})
	return fmt.Errorf("快照仓库维护: %w", err)
}

// ReclaimSpace 立即清理容器的快照仓库：回收没有快照用到的数据（过期、删除的快照，失败的快照留下的），
// 返回释放的字节数。不用 kopia 的安全等待期，所以期间独占仓库：同一容器的部署、快照、恢复（lock），
// 以及读快照和同步副本（repoLock）都要等它结束。清理完检查每份快照的数据都还在，缺了就报错。
func (m *Manager) ReclaimSpace(ctx context.Context, projectID, container string) (freed int64, err error) {
	_, finish := m.taskLog("reclaim_space", projectID, container, nil)
	defer func() { finish(err) }()
	l := m.lock(projectID, container)
	l.Lock()
	defer l.Unlock()
	rl := m.repoLock(projectID, container)
	rl.Lock()
	defer rl.Unlock()
	c, err := m.Get(ctx, projectID, container)
	if err != nil {
		return 0, err
	}
	dir := containerPaths{root: c.Spec.GetDir()}.backupsDir()
	before, beforeErr := dirSize(ctx, dir, 0)
	rep, err := m.openRepo(ctx, c.Spec)
	if err != nil {
		return 0, err
	}
	defer rep.Close(ctx)
	// kopia 的时间精确到秒：刚删除的快照，要过一秒才算过期。
	time.Sleep(time.Second)
	if err := rep.Maintain(ctx, true); err != nil {
		return 0, err
	}
	_ = m.nodeQ.SetContainerMaintenanceTime(ctx, nodestore.SetContainerMaintenanceTimeParams{
		LastMaintenance: time.Now().Unix(), ProjectID: projectID, Name: container,
	})
	if beforeErr == nil {
		if after, err := dirSize(ctx, dir, 0); err == nil {
			freed = max(before-after, 0)
		}
	}
	if err := rep.Verify(ctx); err != nil {
		return freed, fmt.Errorf("清理后检查快照：%w", err)
	}
	return freed, nil
}

// 预算预检只需确认仓库超过阈值，不必数完整个目录。
func dirSize(ctx context.Context, dir string, threshold int64) (int64, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	var n int64
	err = fileops.Scan(ctx, root, 200_000, func(_ string, d fs.DirEntry) error {
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			n += info.Size()
			if threshold > 0 && n > threshold {
				return fs.SkipAll
			}
		}
		return nil
	})
	return n, err
}

// maintain 运行快照仓库维护，回收过期快照和失败的快照留下的空间。每个容器每天一次，不依赖快照成功。
func (m *Manager) maintain(ctx context.Context, s *nagiv1.ContainerSpec) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	log, finish := m.taskLog("maintain", s.GetProjectId(), s.GetName(), func(string) {})
	defer func() { finish(err) }()
	l := m.lock(s.GetProjectId(), s.GetName())
	l.Lock()
	defer l.Unlock()
	c, err := m.Get(ctx, s.GetProjectId(), s.GetName())
	if err != nil {
		return err
	}
	if c.Spec.GetVersion() == 0 || time.Since(c.LastMaintain) < maintainGap {
		return nil
	}
	s = c.Spec
	rep, err := m.openRepo(ctx, s)
	if err != nil {
		return err
	}
	defer rep.Close(ctx)
	if err := rep.Maintain(ctx, false); err != nil {
		return err
	}
	// 仓库文件总大小是上界。没超过时不用遍历快照树。
	if budget := int64(s.GetSnapshotBudgetMib()) << 20; budget > 0 {
		check, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		n, err := dirSize(check, containerPaths{root: s.GetDir()}.backupsDir(), budget)
		var id string
		if err == nil && n > budget {
			select {
			case m.budgetScan <- struct{}{}:
				id, err = rep.TrimScheduled(check, budget)
				<-m.budgetScan
			default:
				log("快照容量统计繁忙，留到下次维护")
			}
		}
		if err != nil {
			// 常规维护已经成功，不因预算统计超限每小时重跑完整维护。
			log(fmt.Sprintf("检查快照容量预算失败：%v", err))
		} else if id != "" {
			log(fmt.Sprintf("超出快照预算 %d MiB，已淘汰定时快照 %s", s.GetSnapshotBudgetMib(), id))
		}
	}
	return m.nodeQ.SetContainerMaintenanceTime(ctx, nodestore.SetContainerMaintenanceTimeParams{
		LastMaintenance: time.Now().Unix(), ProjectID: s.GetProjectId(), Name: s.GetName(),
	})
}

// RestoreSnapshot 从定时或手动快照恢复容器的 data/ 和 volumes/：先停止、恢复，再重新启动。配置不变。
func (m *Manager) RestoreSnapshot(ctx context.Context, projectID, container, sid string, onLine func(string)) (err error) {
	onLine, finish := m.taskLog("restore_snapshot", projectID, container, onLine)
	defer func() { finish(err) }()
	l := m.lock(projectID, container)
	l.Lock()
	defer l.Unlock()
	c, err := m.Get(ctx, projectID, container)
	if err != nil {
		return err
	}
	if c.Spec.GetVersion() == 0 {
		return invalid("容器 %s 还没有部署过", container)
	}
	rep, err := m.openRepo(ctx, c.Spec)
	if err != nil {
		return err
	}
	defer rep.Close(ctx)
	tags, err := rep.Tags(ctx, sid)
	if err != nil {
		return invalid("快照不存在或已被清理")
	}
	if k := snapshot.Kind(tags["kind"]); k != snapshot.Scheduled && k != snapshot.Manual {
		return invalid("只能从定时快照或手动快照恢复")
	}
	if err := rep.CheckRestore(ctx, sid, snapshotDirs(c.Spec)); err != nil {
		return err
	}
	mayPull := m.needsPull(ctx, c.Spec)
	if mayPull {
		if err := m.checkPull(ctx); err != nil {
			return err
		}
	}
	files := composeFiles(c.Spec)
	onLine("停止容器 " + container)
	if err := compose.Stop(ctx, files, onLine); err != nil {
		return err
	}
	if p := c.Spec.GetConfig().GetBackupPaths(); len(p) > 0 {
		onLine("恢复 data/、volumes/ 和现有目录里的 " + strings.Join(p, "、"))
	} else {
		onLine("恢复 data/ 和 volumes/")
	}
	if err := restoreDirs(ctx, rep, sid, snapshotDirs(c.Spec), onLine); err != nil {
		return err
	}
	onLine("重新启动容器 " + container)
	if err := m.up(ctx, files, "", mayPull, onLine); err != nil {
		return err
	}
	_ = m.SyncNetworks(ctx, projectID)
	onLine("已从快照恢复")
	return nil
}

// DeleteSnapshot 删除容器的一份定时、手动或部署前快照。
func (m *Manager) DeleteSnapshot(ctx context.Context, projectID, container, sid string) error {
	l := m.lock(projectID, container)
	l.Lock()
	defer l.Unlock()
	c, err := m.Get(ctx, projectID, container)
	if err != nil {
		return err
	}
	rep, err := m.openRepo(ctx, c.Spec)
	if err != nil {
		return err
	}
	defer rep.Close(ctx)
	if _, err := rep.Tags(ctx, sid); err != nil {
		return invalid("快照不存在或已被清理")
	}
	err = rep.Delete(ctx, sid)
	if errors.Is(err, snapshot.ErrNotDeletable) {
		return invalid("版本快照或固定快照不能删除")
	}
	return err
}

// Snapshots 列出容器的快照，最新的在前。
func (m *Manager) Snapshots(ctx context.Context, ref *nagiv1.ContainerRef) (*nagiv1.ListSnapshotsResponse, error) {
	projectID, container := ref.GetProjectId(), ref.GetContainer()
	if ref.GetAnalyzeStorage() {
		select {
		case m.budgetScan <- struct{}{}:
			defer func() { <-m.budgetScan }()
		default:
			return nil, invalid("节点正在分析快照，请稍后重试")
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
	}
	c, err := m.Get(ctx, projectID, container)
	if err != nil {
		return nil, err
	}
	defer m.ReadRepo(projectID, container)()
	rep, err := m.openRepo(ctx, c.Spec)
	if err != nil {
		return nil, err
	}
	defer rep.Close(ctx)
	if ref.GetAnalyzeStorage() {
		list, usage, err := rep.Analyze(ctx)
		if err != nil {
			return nil, err
		}
		return &nagiv1.ListSnapshotsResponse{Snapshots: snapshotsProto(list, container), Storage: &nagiv1.SnapshotStorage{
			PackedBytes: usage.Total, KindBytes: usage.ByKind, ExclusiveBytes: usage.Exclusive,
		}}, nil
	}
	list, err := rep.List(ctx)
	if err != nil {
		return nil, err
	}
	return &nagiv1.ListSnapshotsResponse{Snapshots: snapshotsProto(list, container)}, nil
}

func snapshotsProto(list []snapshot.Info, container string) []*nagiv1.Snapshot {
	out := make([]*nagiv1.Snapshot, 0, len(list))
	for _, s := range list {
		snap := &nagiv1.Snapshot{Id: s.ID, Kind: string(s.Kind), Time: timestamppb.New(s.Time), Size: s.Size, Container: container}
		v := s.Tags["version"]
		if s.Kind == snapshot.PreDeploy {
			v = s.Tags["from_version"]
		}
		snap.Version, _ = strconv.ParseInt(v, 10, 64)
		out = append(out, snap)
	}
	return out
}

// restorePreserved 从快照恢复 data/ 里的保留路径（运行数据），其余文件不动。
func restorePreserved(ctx context.Context, rep *snapshot.Repo, sid string, mp containerPaths, preserve []string) error {
	if len(preserve) == 0 {
		return nil
	}
	tmp := mp.restoreDir()
	os.RemoveAll(tmp)
	defer os.RemoveAll(tmp)
	if err := rep.Restore(ctx, sid, "data", tmp); err != nil {
		return fmt.Errorf("恢复数据: %w", err)
	}
	// data/ 是容器可写的，保留路径的任何一级都可能被换成符号链接，所以从 data/ 开始经 os.Root 操作。
	root, err := openDirRoot(mp.dataDir())
	if err != nil {
		return err
	}
	defer root.Close()
	g := &writeGuard{dir: mp.dataDir()}
	for _, rel := range preserve {
		if err := g.entry(); err != nil {
			return err
		}
		src := filepath.Join(tmp, filepath.FromSlash(rel))
		info, err := os.Lstat(src)
		if errors.Is(err, os.ErrNotExist) {
			if err := root.RemoveAll(rel); err != nil {
				return err
			}
			continue
		} else if err != nil {
			return err
		}
		if !info.IsDir() {
			if err := root.RemoveAll(rel); err != nil {
				return err
			}
			if info.Mode().IsRegular() {
				if err := copyGuarded(root, rel, src, info.Mode().Perm(), g); err != nil {
					return err
				}
			}
			continue
		}
		if err := root.MkdirAll(rel, info.Mode().Perm()|0o700); err != nil {
			return err
		}
		sub, err := root.OpenRoot(rel)
		if err != nil {
			return err
		}
		err = syncRoot(sub, src, nil, func(string) {}, g)
		sub.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
