// Package project 在节点上运行容器：面板把容器的完整配置（ContainerSpec）下发过来，这里照着部署、
// 删除、快照和恢复，并把配置缓存在节点数据库里（见 docs/agent.md）。项目和容器的配置以面板为准，
// 节点上的缓存只用来在面板不可达时重启、恢复和顶替。
package project

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SIPC/nagi/internal/agent/compose"
	"github.com/SIPC/nagi/internal/agent/docker"
	"github.com/SIPC/nagi/internal/agent/logging"
	"github.com/SIPC/nagi/internal/agent/store/nodestore"
	"github.com/SIPC/nagi/internal/pkg/logstore"
	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// 错误类型，供上层转换成对应的 gRPC 状态码。
var (
	ErrNotFound        = errors.New("容器不存在")
	ErrInvalidArgument = spec.ErrInvalid
)

// notFoundError 是"某个东西不存在"：errors.Is 能识别为 ErrNotFound，消息是具体原因。
type notFoundError struct{ msg string }

func (e notFoundError) Error() string        { return e.msg }
func (e notFoundError) Is(target error) bool { return target == ErrNotFound }

func invalid(format string, args ...any) error { return spec.Invalid(format, args...) }

// DefaultSubnetPool 是节点本地的容器网段池：项目内网各分一个 /24，容器组各分一个 /26。
const DefaultSubnetPool = "10.200.0.0/16"

const (
	projectSubnetBits = 24
	groupSubnetBits   = 26
)

// DefaultProjectsRoot 是默认的项目根目录：容器目录默认是 <项目根目录>/<网络名>/<容器名>。
const DefaultProjectsRoot = "/srv/nagi"

// Manager 管理本节点上的容器。
type Manager struct {
	nodeDB *sql.DB
	nodeQ  *nodestore.Queries
	docker *docker.Client
	pool   netip.Prefix
	// stateDir 是节点目录下存放快照仓库连接配置和缓存的地方。
	stateDir string

	// Journal 在启动时设置；任务事实写进本节点的统一本地日志。
	Journal *logstore.Store
	// Decisions shares the lease-safe bounded queue; never wait for disk in Supervise.
	Decisions *logging.Decisions

	mu    sync.Mutex
	locks map[string]*sync.Mutex
	// repoLocks 让立即清理独占快照仓库：读快照和同步副本拿读锁，清理拿写锁（见 ReclaimSpace）。
	repoLocks map[string]*sync.RWMutex

	// ManagedRestart 返回 true 的容器由节点代管重启，重启策略写成 no（设置了顶替的容器）。
	ManagedRestart func(projectID, container string) bool
	// FastSnapshot 返回 true 的容器每 15 分钟做一次定时快照（设置了顶替的容器）。
	FastSnapshot func(projectID, container string) bool
	// BackupStatus 返回容器同步到各个备份节点的状态（上报给面板），没有设置备份节点时返回 nil。
	BackupStatus func(s *nagiv1.ContainerSpec) []*nagiv1.BackupStatus
	// EntryPorts 返回本节点作为入口节点已经在用的端口（Caddy 正在监听）。
	EntryPorts func() []spec.PortKey
	// ProxyPorts 返回 Caddy 实际监听着的 80 和 443（配置加载成功才算：只看映射的话，分不清是它自己还是别的程序占着）。
	ProxyPorts func() []spec.PortKey
	// ReservedDirs 是 Nagi 自己的目录（数据目录等），现有目录不能放在里面。
	ReservedDirs []string
	// ProjectsRoot 返回节点的项目根目录。
	ProjectsRoot func() string
	// ReplicaRoots 返回本节点保存的副本的目录，容器目录不能和它们重叠。
	ReplicaRoots func() []string
	// ReplicaBases 返回副本的存放位置（默认目录、<节点目录>/replicas、各个副本所在的位置、正在移入的位置）。
	// 容器目录和现有目录不能等于、包含它们，也不能在它们下面：里面还没有副本时，之后收到的副本也会放进去。
	ReplicaBases func() []string
	// ReplicaIndexBroken 返回 true 时节点的副本位置记录读不出来，不知道副本都放在哪里：新的容器目录只能在项目根目录下面
	// （存放位置不能在项目根目录里，也不能包含它，见 docs/snapshot.md#副本的存放位置）。
	ReplicaIndexBroken func() bool

	restarts managedRestarts
	images   imageUpdates
	// specs 缓存 Statuses 用到的 compose 服务列表（见 specServices）。
	specs specCache
	// due 记着正在运行定时快照和维护的容器（见 SnapshotDue）。
	due        dueRuns
	budgetScan chan struct{} // 同一节点一次只做一个仓库的深度统计。
}

// NewManager 创建容器管理器。
func NewManager(nodeDB *sql.DB, dc *docker.Client, pool, stateDir string) (*Manager, error) {
	pfx, err := netip.ParsePrefix(pool)
	if err != nil {
		return nil, fmt.Errorf("容器网段池 %q 无效: %w", pool, err)
	}
	if !pfx.Addr().Is4() || pfx.Bits() > projectSubnetBits {
		return nil, fmt.Errorf("容器网段池 %q 必须是 IPv4 且不小于 /%d", pool, projectSubnetBits)
	}
	return &Manager{
		nodeDB:     nodeDB,
		nodeQ:      nodestore.New(nodeDB),
		docker:     dc,
		pool:       pfx.Masked(),
		stateDir:   stateDir,
		locks:      map[string]*sync.Mutex{},
		repoLocks:  map[string]*sync.RWMutex{},
		budgetScan: make(chan struct{}, 1),
	}, nil
}

// uid 是容器在节点上的标识：<项目 ID>-<容器名>，和它的 compose 项目名的后半部分一样。
// 项目 ID 是固定 16 位的十六进制，所以不会有歧义。
func uid(projectID, container string) string { return projectID + "-" + container }

// lock 返回某个容器的互斥锁，保证同一个容器的部署、快照、删除串行执行。
func (m *Manager) lock(projectID, container string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := uid(projectID, container)
	l, ok := m.locks[k]
	if !ok {
		l = &sync.Mutex{}
		m.locks[k] = l
	}
	return l
}

// repoLock 返回某个容器快照仓库的读写锁。两个锁都要拿时先拿 lock，再拿它。
func (m *Manager) repoLock(projectID, container string) *sync.RWMutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := uid(projectID, container)
	l, ok := m.repoLocks[k]
	if !ok {
		l = &sync.RWMutex{}
		m.repoLocks[k] = l
	}
	return l
}

// ReadRepo 在读容器快照仓库之前调用（同步副本、浏览快照），返回解锁函数。立即清理时会等它们结束。
func (m *Manager) ReadRepo(projectID, container string) func() {
	l := m.repoLock(projectID, container)
	l.RLock()
	return l.RUnlock
}

// ---- 容器目录 ----

// containerPaths 是容器目录里的各个位置（见 docs/agent.md#容器目录）。
type containerPaths struct{ root string }

func (p containerPaths) formatFile() string    { return filepath.Join(p.root, "format") }
func (p containerPaths) composeFile() string   { return filepath.Join(p.root, "compose.yml") }
func (p containerPaths) overrideFile() string  { return filepath.Join(p.root, "override.yml") }
func (p containerPaths) envFile() string       { return filepath.Join(p.root, ".env") }
func (p containerPaths) sharedEnvFile() string { return filepath.Join(p.root, "shared.env") }
func (p containerPaths) dockerConfigDir() string {
	return filepath.Join(p.root, "docker")
}
func (p containerPaths) dataDir() string    { return filepath.Join(p.root, "data") }
func (p containerPaths) volumesDir() string { return filepath.Join(p.root, "volumes") }
func (p containerPaths) backupsDir() string { return filepath.Join(p.root, "backups") }
func (p containerPaths) restoreDir() string { return filepath.Join(p.root, ".restore") }

// formatVersion 是容器目录的格式版本号，记在 format 文件里。容器目录会跟着容器在不同版本的节点之间搬，
// 节点只打开自己认识的格式。以后改目录结构时加一，并在打开时就地升级。
const formatVersion = 1

func writeFormat(p containerPaths) error {
	return writeFileAtomic(p.formatFile(), []byte(strconv.Itoa(formatVersion)+"\n"), 0o644)
}

// checkFormat 检查容器目录的格式本节点能不能处理。目录里还没有 format 文件时算新目录。
func checkFormat(p containerPaths) error {
	b, err := os.ReadFile(p.formatFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return invalid("容器目录 %s 的格式无法识别，请升级节点", p.root)
	}
	if v > formatVersion {
		return invalid("容器目录的格式版本是 %d，此节点最高支持 %d，请先升级节点", v, formatVersion)
	}
	return nil
}

// composeFiles 返回容器调用 compose 用的文件。
func composeFiles(s *nagiv1.ContainerSpec) compose.Files {
	mp := containerPaths{root: s.GetDir()}
	f := compose.Files{
		ProjectName: spec.ComposeProjectName(s.GetProjectId(), s.GetName()),
		ProjectDir:  mp.dataDir(),
		ComposeFile: mp.composeFile(),
		Override:    mp.overrideFile(),
		EnvFiles:    []string{mp.sharedEnvFile(), mp.envFile()},
	}
	// 现有目录：相对路径以它为准，数据留在原处（见 docs/agent.md#现有目录）。
	if d := s.GetConfig().GetProjectDir(); d != "" {
		f.ProjectDir = d
	}
	// 项目登录过私有仓库时用它自己的 docker 配置；没有时用机器全局的（节点上全局 docker login 过的照常能用）。
	if len(s.GetDockerConfig()) > 0 {
		f.DockerConfig = mp.dockerConfigDir()
	}
	return f
}

// containerLabel 选出一个容器（容器组是组里所有容器）的 Docker 容器。
func containerLabel(projectID, container string) string {
	return docker.ComposeLabel(spec.ComposeProjectName(projectID, container))
}

// projectLabel 选出本节点上一个项目所有容器的 Docker 容器。
func projectLabel(id string) string { return LabelProject + "=" + id }

// ---- 配置缓存 ----

// Cached 是节点上缓存的一个容器。
type Cached struct {
	Spec         *nagiv1.ContainerSpec
	FilesRoot    string
	LastSnapshot time.Time
	LastMaintain time.Time
	// 定时快照的失败退避：连续失败次数，到这个时间以前不再重试。
	SnapshotFailures int64
	SnapshotRetryAt  time.Time
}

func fromRow(r nodestore.Container) (*Cached, error) {
	s := &nagiv1.ContainerSpec{}
	if err := proto.Unmarshal(r.Spec, s); err != nil {
		return nil, fmt.Errorf("读取容器 %s 的配置缓存: %w", r.Name, err)
	}
	return &Cached{Spec: s, FilesRoot: r.FilesRoot, LastSnapshot: time.Unix(r.LastSnapshot, 0), LastMaintain: time.Unix(r.LastMaintenance, 0),
		SnapshotFailures: r.SnapshotFailures, SnapshotRetryAt: time.Unix(r.SnapshotRetryAt, 0)}, nil
}

// Get 返回缓存的容器。
func (m *Manager) Get(ctx context.Context, projectID, container string) (*Cached, error) {
	r, err := m.nodeQ.GetContainer(ctx, nodestore.GetContainerParams{ProjectID: projectID, Name: container})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFoundError{fmt.Sprintf("本节点上没有容器 %s", container)}
	}
	if err != nil {
		return nil, err
	}
	return fromRow(r)
}

// List 返回本节点上缓存的所有容器。读不懂的跳过。
func (m *Manager) List(ctx context.Context) []*Cached {
	out, _ := m.Inventory(ctx)
	return out
}

// Inventory 还报告清单不完整，避免把读取失败的容器当作遗留目录。
func (m *Manager) Inventory(ctx context.Context) ([]*Cached, error) {
	rows, err := m.nodeQ.ListContainers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*Cached, 0, len(rows))
	for _, r := range rows {
		if c, e := fromRow(r); e == nil {
			out = append(out, c)
		} else {
			err = e
		}
	}
	return out, err
}

// projectContainers 返回本节点上某个项目的容器。
func (m *Manager) projectContainers(ctx context.Context, projectID string) []*Cached {
	rows, err := m.nodeQ.ListProjectContainers(ctx, projectID)
	if err != nil {
		return nil
	}
	out := make([]*Cached, 0, len(rows))
	for _, r := range rows {
		if c, err := fromRow(r); err == nil {
			out = append(out, c)
		}
	}
	return out
}

func (m *Manager) store(ctx context.Context, s *nagiv1.ContainerSpec) error {
	data, err := proto.Marshal(s)
	if err != nil {
		return err
	}
	return m.nodeQ.UpsertContainer(ctx, nodestore.UpsertContainerParams{
		ProjectID: s.GetProjectId(), Name: s.GetName(), Dir: s.GetDir(), Spec: data, CreatedAt: time.Now().Unix(),
	})
}

// Dirs 返回所有容器目录（磁盘告警、错误说明里查剩余空间用）。
func (m *Manager) Dirs(ctx context.Context) []string {
	var out []string
	for _, c := range m.List(ctx) {
		out = append(out, c.Spec.GetDir())
	}
	return out
}

// ManagedDirs 返回所有容器目录和现有目录（compose 的 project_dir）：副本的存放位置不能和它们重叠。
func (m *Manager) ManagedDirs(ctx context.Context) []string {
	var out []string
	for _, c := range m.List(ctx) {
		out = append(out, c.Spec.GetDir())
		if d := c.Spec.GetConfig().GetProjectDir(); d != "" {
			out = append(out, d)
		}
	}
	return out
}

// ProjectName 返回项目名称，本节点上没有这个项目的容器时返回 ID。用于告警内容。
func (m *Manager) ProjectName(ctx context.Context, projectID string) string {
	for _, c := range m.projectContainers(ctx, projectID) {
		if n := c.Spec.GetProjectName(); n != "" {
			return n
		}
	}
	return projectID
}

// ---- 下发配置 ----

// checkSpec 检查面板下发的配置的基本字段。
func checkSpec(s *nagiv1.ContainerSpec) error {
	if len(s.GetProjectId()) != 16 {
		return invalid("项目 ID 格式不正确")
	}
	if err := spec.CheckContainerName(s.GetName()); err != nil {
		return err
	}
	if s.GetConfig() == nil {
		return invalid("缺少容器配置")
	}
	return nil
}

// Put 保存面板下发的配置（不部署）。容器第一次放到本节点时检查目录：必须是绝对路径，不存在或为空，
// 不和本节点其他容器的目录重叠；之后目录不能改。端口映射、快照间隔这些改了立即生效（Caddy 和定时快照都读缓存）。
func (m *Manager) Put(ctx context.Context, s *nagiv1.ContainerSpec) error {
	if err := checkSpec(s); err != nil {
		return err
	}
	l := m.lock(s.GetProjectId(), s.GetName())
	l.Lock()
	defer l.Unlock()
	old, err := m.Get(ctx, s.GetProjectId(), s.GetName())
	switch {
	case err == nil:
		if old.Spec.GetDir() != s.GetDir() {
			return invalid("容器目录创建后不能更改（%s）", old.Spec.GetDir())
		}
	case errors.Is(err, ErrNotFound):
		dir, err := m.CheckDir(ctx, s.GetDir())
		if err != nil {
			return err
		}
		s = proto.Clone(s).(*nagiv1.ContainerSpec)
		s.Dir = dir
		if err := m.prepareDir(containerPaths{root: dir}); err != nil {
			return err
		}
	default:
		return err
	}
	if err := m.checkNewPorts(ctx, s); err != nil {
		return err
	}
	return m.store(ctx, s)
}

// CheckDisplayNameRefresh 核对无项目锁的补推只能改已有缓存的显示名称和修订号。
// 其他配置有变化必须走原来的完整更新；比缓存旧的请求不能触发回退。
func CheckDisplayNameRefresh(old, next *nagiv1.ContainerSpec) error {
	if next.GetRevision() < old.GetRevision() || next.GetProjectRevision() < old.GetProjectRevision() {
		return status.Error(codes.Aborted, "容器缓存已有较新的修订")
	}
	check := proto.CloneOf(old)
	check.DisplayName, check.Revision = next.GetDisplayName(), next.GetRevision()
	if !proto.Equal(check, next) {
		return status.Error(codes.FailedPrecondition, "显示名称以外的配置已改变，需要完整更新")
	}
	return nil
}

func (m *Manager) RefreshDisplayName(ctx context.Context, s *nagiv1.ContainerSpec) error {
	if err := checkSpec(s); err != nil {
		return err
	}
	l := m.lock(s.GetProjectId(), s.GetName())
	if !l.TryLock() {
		return status.Error(codes.Aborted, "容器正在操作，下次上报时再更新显示名称")
	}
	defer l.Unlock()
	current, err := m.Get(ctx, s.GetProjectId(), s.GetName())
	if err != nil {
		return err
	}
	if err := CheckDisplayNameRefresh(current.Spec, s); err != nil {
		return err
	}
	return m.store(ctx, s)
}

// prepareDir 建好容器目录。
func (m *Manager) prepareDir(p containerPaths) error {
	for _, d := range []string{p.dataDir(), p.volumesDir(), p.backupsDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("创建容器目录: %w", err)
		}
	}
	if _, err := os.Stat(p.formatFile()); errors.Is(err, os.ErrNotExist) {
		return writeFormat(p)
	}
	return checkFormat(p)
}

// CheckDir 校验新容器的目录：必须是绝对路径；已存在时必须为空；不能和本节点其他容器的目录互相嵌套。
func (m *Manager) CheckDir(ctx context.Context, dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" || !filepath.IsAbs(dir) || !strings.HasPrefix(dir, "/") {
		return "", invalid("容器目录须为绝对路径")
	}
	dir = filepath.Clean(dir)
	if dir == filepath.Dir(dir) {
		return "", invalid("不能使用根目录作为容器目录")
	}
	// 以 .. 开头的路径段（例如 `..x`）一律不收：按相对路径判断里外时容易被误判，见 within。
	for _, seg := range strings.Split(dir, "/") {
		if strings.HasPrefix(seg, "..") {
			return "", invalid("容器目录不能包含以 .. 开头的名称")
		}
	}
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		return "", invalid("目录 %s 已存在且不为空，请更换目录。如果是迁移、顶替或删除后留下的旧目录，确认不再需要后请在节点上删除", dir)
	}
	for _, c := range m.List(ctx) {
		if within(dir, c.Spec.GetDir()) || within(c.Spec.GetDir(), dir) {
			return "", invalid("目录与此节点上容器 %s 的目录 %s 重叠，请更换目录", c.Spec.GetName(), c.Spec.GetDir())
		}
	}
	if m.ProjectsRoot != nil && linkBelow(m.ProjectsRoot(), dir) {
		return "", invalid("目录 %s 经过符号链接，请更换目录", dir)
	}
	if m.ReplicaRoots != nil {
		for _, r := range m.ReplicaRoots() {
			if within(dir, r) || within(r, dir) {
				return "", invalid("目录与此节点上保存的副本 %s 重叠，请更换目录", r)
			}
		}
	}
	if b := m.replicaBaseOverlap(dir); b != "" {
		return "", invalid("目录与此节点上副本的存放位置 %s 重叠，请更换目录", b)
	}
	// 副本位置记录读不出来时，ReplicaBases 可能不全，保守一些：只接受项目根目录下面的目录。
	if m.ReplicaIndexBroken != nil && m.ReplicaIndexBroken() {
		root := ""
		if m.ProjectsRoot != nil {
			root = m.ProjectsRoot()
		}
		if root == "" || !within(dir, root) {
			return "", invalid("此节点的副本位置记录无法读取，修复之前容器目录只能在项目根目录 %s 下面", root)
		}
	}
	return dir, nil
}

// replicaBaseOverlap 返回和 dir 重叠（相同、包含或在里面）的副本存放位置，没有时为空。按字面和解开符号链接后的路径各比一次。
func (m *Manager) replicaBaseOverlap(dir string) string {
	if m.ReplicaBases == nil {
		return ""
	}
	paths := []string{dir}
	if real := resolveExisting(dir); real != dir {
		paths = append(paths, real)
	}
	for _, b := range m.ReplicaBases() {
		if b == "" {
			continue
		}
		bases := []string{b}
		if real := resolveExisting(b); real != b {
			bases = append(bases, real)
		}
		for _, p := range paths {
			for _, bb := range bases {
				if within(p, bb) || within(bb, p) {
					return b
				}
			}
		}
	}
	return ""
}

// resolveExisting 解开路径里已经存在的部分的符号链接，再接上还不存在的部分；出错时原样返回。
func resolveExisting(p string) string {
	var rest []string
	cur := filepath.Clean(p)
	for {
		if _, err := os.Lstat(cur); err == nil {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
	}
	real, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return p
	}
	return filepath.Join(append([]string{real}, rest...)...)
}

// linkBelow 判断 dir 在 root 下面时，root 以下已经存在的各级里有没有符号链接。目录由节点以 root 身份创建，
// 链接可能是删除容器后留下的目录里、容器自己写的，会把目录带到根目录以外（面板只按字面检查）。
// root 本身和它上面的链接（例如 /srv 指向数据盘）不算；不在 root 下面的目录只有管理员能设置，不检查。
func linkBelow(root, dir string) bool {
	root = filepath.Clean(root)
	if !within(dir, root) || dir == root {
		return false
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil {
		return true
	}
	p := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		p = filepath.Join(p, part)
		info, err := os.Lstat(p)
		if err != nil {
			return false // 下面的还不存在，由节点创建
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// within 判断 child 是否等于 parent 或位于 parent 之内。注意 rel 可以是 `..x`（parent 下一个名字以 .. 开头的目录），
// 它在里面：只有 `..` 本身或以 `../` 开头才在外面。
func within(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return !outside(rel)
}

// outside 判断 filepath.Rel 的结果是不是在起点之外。
func outside(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel)
}

// ---- 容器网段 ----

// subnetFor 返回某个网络的网段，没有时从容器网段池里分配第一个没用过、也不和 Docker 现有网络重叠的网段。
// owner：p:<项目 ID>（项目内网，/24）、g:<项目 ID>/<容器组>（容器组自己的网络，/26）。
func (m *Manager) subnetFor(ctx context.Context, owner string, bits int) (string, error) {
	if s, err := m.nodeQ.GetSubnet(ctx, owner); err == nil {
		return s, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	usedRows, err := m.nodeQ.ListSubnets(ctx)
	if err != nil {
		return "", err
	}
	var used []netip.Prefix
	for _, s := range usedRows {
		if p, err := netip.ParsePrefix(s); err == nil {
			used = append(used, p)
		}
	}
	existing, err := m.docker.NetworkSubnets(ctx)
	if err != nil {
		return "", fmt.Errorf("读取 Docker 网络: %w", err)
	}
	if bits < m.pool.Bits() {
		bits = m.pool.Bits()
	}
	size := uint32(1) << (32 - bits)
	count := uint32(1) << (bits - m.pool.Bits())
	base := m.pool.Addr().As4()
	start := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
	for i := uint32(0); i < count; i++ {
		v := start + i*size
		addr := netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
		p := netip.PrefixFrom(addr, bits)
		if overlapsAny(p, used) || overlapsAny(p, existing) {
			continue
		}
		if err := m.nodeQ.InsertSubnet(ctx, nodestore.InsertSubnetParams{Subnet: p.String(), Owner: owner}); err != nil {
			return "", err
		}
		return p.String(), nil
	}
	return "", fmt.Errorf("容器网段池 %s 已用完", m.pool)
}

func overlapsAny(p netip.Prefix, list []netip.Prefix) bool {
	for _, q := range list {
		if p.Overlaps(q) {
			return true
		}
	}
	return false
}

func projectOwner(id string) string          { return "p:" + id }
func groupOwner(id, container string) string { return "g:" + id + "/" + container }

// ---- 状态 ----

// loadSpec 是 Statuses 解析 compose 用的函数，测试里换成计数的版本。
var loadSpec = spec.Load

// Statuses 返回本节点上所有容器的运行状态：实际的 Docker 容器，加上 compose 里有、但还没有容器的服务。
func (m *Manager) Statuses(ctx context.Context) []*nagiv1.ContainerStatus {
	cached := m.List(ctx)
	instances, _ := m.docker.Instances(ctx, LabelProject)
	byContainer := map[string][]docker.Instance{}
	for _, c := range instances {
		byContainer[uid(c.Project, c.Container)] = append(byContainer[uid(c.Project, c.Container)], c)
	}
	out := make([]*nagiv1.ContainerStatus, 0, len(cached))
	// 健康检查的详情要逐个 inspect，并发查（有上限），每个结果只写回自己的服务，顺序不变。
	var health errgroup.Group
	health.SetLimit(statusInspectLimit)
	for _, c := range cached {
		s := c.Spec
		st := &nagiv1.ContainerStatus{ProjectId: s.GetProjectId(), Name: s.GetName(), Revision: s.GetRevision(), ProjectRevision: s.GetProjectRevision(), Panel: s.GetPanel()}
		seen := map[string]bool{}
		for _, in := range byContainer[uid(s.GetProjectId(), s.GetName())] {
			seen[in.Service] = true
			svc := &nagiv1.ServiceStatus{
				Container: s.GetName(), Name: in.Service, ContainerId: in.ID, Image: in.Image,
				State: in.State, Status: in.Status, Health: in.Health, Ports: ports32(in.Ports), UdpPorts: ports32(in.UDPPorts),
			}
			// 有健康检查的才多查一次：实际生效的配置、最近一次的结果和失败原因。
			if in.Health != "" {
				id := in.ID
				health.Go(func() error {
					svc.HealthCheck, _ = m.docker.HealthCheck(ctx, id)
					return nil
				})
			}
			st.Services = append(st.Services, svc)
		}
		for _, x := range m.specServices(ctx, s) {
			if !seen[x.name] {
				st.Services = append(st.Services, &nagiv1.ServiceStatus{Container: s.GetName(), Name: x.name, Image: x.image})
			}
		}
		if _, err := os.Stat(s.GetDir()); err != nil {
			st.Error = "容器目录读不到：" + err.Error()
		}
		m.imageStatus(s.GetProjectId(), s.GetName(), st)
		if m.BackupStatus != nil {
			st.Backups = m.BackupStatus(s)
			if len(st.Backups) > 0 {
				st.Backup = st.Backups[0]
			}
		}
		out = append(out, st)
	}
	_ = health.Wait()
	return out
}

// statusInspectLimit 是 Statuses 同时查询健康检查详情的容器数。
const statusInspectLimit = 8

// specCacheMax 是 specServices 最多缓存的 compose 数，超过时清空重来（键是内容，改过的旧配置不会再命中）。
const specCacheMax = 256

// serviceImage 是 compose 里的一个服务和它的镜像。
type serviceImage struct{ name, image string }

type specCache struct {
	mu      sync.Mutex
	entries map[[sha256.Size]byte][]serviceImage
}

// specServices 返回容器 compose 里的服务（按名称排序）和镜像，解析失败时返回 nil。
// 每次上报都要用，结果按 spec.Load 的全部输入缓存：compose 是内存里的文本，解析结果只取决于这些输入。
// 用了 extends、include 的会读别的文件，develop 会解析符号链接，这些不缓存；只缓存解析成功的结果。
func (m *Manager) specServices(ctx context.Context, s *nagiv1.ContainerSpec) []serviceImage {
	dataDir := containerPaths{root: s.GetDir()}.dataDir()
	composeProject := spec.ComposeProjectName(s.GetProjectId(), s.GetName())
	key, cacheable := specKey(s.GetConfig(), s.GetName(), s.GetSharedEnv(), dataDir, composeProject)
	if cacheable {
		m.specs.mu.Lock()
		list, ok := m.specs.entries[key]
		m.specs.mu.Unlock()
		if ok {
			return list
		}
	}
	cp, err := loadSpec(ctx, s.GetConfig(), s.GetName(), s.GetSharedEnv(), dataDir, composeProject)
	if err != nil {
		return nil
	}
	names := cp.ServiceNames()
	list := make([]serviceImage, 0, len(names))
	for _, name := range names {
		list = append(list, serviceImage{name, cp.Services[name].Image})
	}
	if cacheable {
		m.specs.mu.Lock()
		if m.specs.entries == nil || len(m.specs.entries) >= specCacheMax {
			m.specs.entries = map[[sha256.Size]byte][]serviceImage{}
		}
		m.specs.entries[key] = list
		m.specs.mu.Unlock()
	}
	return list
}

// specKey 是 spec.Load 全部输入（配置含现有目录、容器名、共享变量、数据目录、compose 项目名）的摘要。
// compose 可能读别的文件或文件系统时（见 specServices）cacheable 为 false。
func specKey(cfg *nagiv1.ContainerConfig, container string, shared []*nagiv1.EnvVar, dataDir, composeProject string) (key [sha256.Size]byte, cacheable bool) {
	text, err := spec.ComposeText(cfg, container)
	if err != nil || !cacheableCompose(text) {
		return key, false
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(cfg)
	if err != nil {
		return key, false
	}
	h := sha256.New()
	field := func(p []byte) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(p)))
		h.Write(n[:])
		h.Write(p)
	}
	field(b)
	field([]byte(container))
	field([]byte(dataDir))
	field([]byte(composeProject))
	field(binary.BigEndian.AppendUint64(nil, uint64(len(shared))))
	for _, v := range shared {
		field([]byte(v.GetKey()))
		field([]byte(v.GetValue()))
	}
	h.Sum(key[:0])
	return key, true
}

// cacheableCompose 保守地判断 compose 文本不会让解析去读别的文件或文件系统：
// 不含 extends、include、develop 这几个词（不区分大小写，出现在值里也算），也没有能拼出这些键的 YAML 写法：
// 转义（\x、\u、\U）、双引号里的续行（\ 加换行）和 !!binary。
func cacheableCompose(text string) bool {
	lower := strings.ToLower(text)
	for _, w := range []string{"extends", "include", "develop", `\x`, `\u`, "\\\n", "\\\r", "binary"} {
		if strings.Contains(lower, w) {
			return false
		}
	}
	return true
}

// ---- 删除 ----

// Delete 删除容器：停止并删除它的 Docker 容器，删除缓存和网段。容器目录默认保留，deleteDir 时一起删除。
// 本节点上已经没有这个项目的其他容器时，删除项目内网。
func (m *Manager) Delete(ctx context.Context, projectID, container string, deleteDir bool, onLine func(string)) (err error) {
	onLine, finish := m.taskLog("delete", projectID, container, onLine)
	defer func() { finish(err) }()
	l := m.lock(projectID, container)
	l.Lock()
	defer l.Unlock()
	c, err := m.Get(ctx, projectID, container)
	if errors.Is(err, ErrNotFound) {
		return nil // 已经删除过
	}
	if err != nil {
		return err
	}
	return m.deleteLocked(ctx, projectID, container, c, deleteDir, onLine)
}

// deleteLocked 是 Delete 拿到容器的锁、读到缓存 c 以后的部分。
func (m *Manager) deleteLocked(ctx context.Context, projectID, container string, c *Cached, deleteDir bool, onLine func(string)) error {
	if err := m.down(ctx, c.Spec, onLine); err != nil {
		return err
	}
	_ = m.docker.Kill(ctx, containerLabel(projectID, container))
	if err := m.nodeQ.DeleteContainer(ctx, nodestore.DeleteContainerParams{ProjectID: projectID, Name: container}); err != nil {
		return err
	}
	_ = m.nodeQ.DeleteSubnet(ctx, groupOwner(projectID, container))
	os.RemoveAll(filepath.Join(m.stateDir, uid(projectID, container)))
	m.clearImageUpdates(projectID, container)
	if len(m.projectContainers(ctx, projectID)) == 0 {
		_ = m.docker.RemoveNetwork(ctx, projectNetwork(projectID))
		_ = m.nodeQ.DeleteSubnet(ctx, projectOwner(projectID))
	}
	if deleteDir {
		if err := os.RemoveAll(c.Spec.GetDir()); err != nil {
			return fmt.Errorf("删除容器目录: %w", err)
		}
	}
	return nil
}

// down 停止并删除容器（命名卷都绑定在容器目录里，删除卷对象不会删数据）。从未部署过的容器什么都不做。
func (m *Manager) down(ctx context.Context, s *nagiv1.ContainerSpec, onLine func(string)) error {
	if _, err := os.Stat(containerPaths{root: s.GetDir()}.overrideFile()); err != nil {
		return nil
	}
	return compose.Down(ctx, composeFiles(s), true, onLine)
}

// ---- 日志 ----

// Logs 读取容器的日志（容器组可以按服务过滤）。follow 时持续输出直到 ctx 取消。
func (m *Manager) Logs(ctx context.Context, projectID, container, service string, tail int, follow bool, onLine func(docker.LogLine)) error {
	if _, err := m.Get(ctx, projectID, container); err != nil {
		return err
	}
	instances, err := m.docker.Instances(ctx, containerLabel(projectID, container))
	if err != nil {
		return err
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, c := range instances {
		if service != "" && c.Service != service {
			continue
		}
		wg.Add(1)
		go func(c docker.Instance) {
			defer wg.Done()
			_ = m.docker.Logs(ctx, c, tail, follow, func(l docker.LogLine) {
				mu.Lock()
				defer mu.Unlock()
				l.Container = c.Container
				onLine(l)
			})
		}(c)
	}
	wg.Wait()
	return nil
}

// ---- 终端 ----

// defaultShell 优先用 bash，没有 bash 就用 sh。
var defaultShell = []string{"/bin/sh", "-c", "if command -v bash >/dev/null 2>&1; then exec bash; else exec sh; fi"}

// Exec 在容器（容器组里的某个服务）正在运行的 Docker 容器里打开交互式终端。单个容器的 service 可以为空。
// cmd 为空时打开 shell：先确认容器里有 /bin/sh，distroless、scratch 这类不带 shell 的镜像直接说明原因，
// 不往容器里放工具，也不显示 Docker 的原始报错。
func (m *Manager) Exec(ctx context.Context, projectID, container, service string, cmd []string, cols, rows uint) (*docker.Exec, error) {
	if _, err := m.Get(ctx, projectID, container); err != nil {
		return nil, err
	}
	instances, err := m.docker.Instances(ctx, containerLabel(projectID, container))
	if err != nil {
		return nil, err
	}
	for _, c := range instances {
		if (service == "" || c.Service == service) && c.State == "running" {
			if len(cmd) == 0 {
				ok, err := m.docker.HasPath(ctx, c.ID, defaultShell[0])
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, invalid("容器里没有 /bin/sh：镜像不带 shell（例如 distroless、scratch），无法打开终端")
				}
				cmd = defaultShell
			}
			return m.docker.StartExec(ctx, c.ID, cmd, cols, rows)
		}
	}
	return nil, invalid("容器 %s 未运行", service)
}

// ---- 工具 ----

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
