// Package projects 是面板上的项目和容器：配置、草稿、版本记录、部署记录、端口映射都以面板为准
// （见 docs/panel.md#项目数据）。面板把容器的完整配置（ContainerSpec）下发给它所在的节点执行，
// 涉及多个容器的操作（一起部署、回到某次部署）由这里按顺序指挥。
package projects

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/SIPC/nagi/internal/pkg/alert"
	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/nodes"
	"github.com/SIPC/nagi/internal/server/sealer"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// 错误类型，供接口层转换成对应的错误码。参数错误用 spec.ErrInvalid。
var (
	ErrNotFound = i18n.New("项目或容器不存在")
	ErrConflict = i18n.New("已被其他人修改，请刷新后重试")
)

// notFoundError 是"某个东西不存在"：errors.Is 能识别为 ErrNotFound，消息是具体原因（用 i18n 创建，按请求的语言显示）。
type notFoundError struct{ err error }

func (e notFoundError) Error() string        { return e.err.Error() }
func (e notFoundError) Unwrap() error        { return e.err }
func (e notFoundError) Is(target error) bool { return target == ErrNotFound }

// Redact 换掉里面提到的对象的名称，仍是「不存在」的错误（见 i18n.Redact）。
func (e notFoundError) Redact(hide func(i18n.Ref) (string, bool)) (error, bool) {
	inner, ok := i18n.Redact(e.err, hide)
	if !ok {
		return e, false
	}
	return notFoundError{inner}, true
}

func invalid(format string, args ...any) error { return spec.Invalid(format, args...) }

const (
	versionsKept    = 20
	deploymentsKept = 100
)

// Service 是面板上的项目和容器。
type Service struct {
	// onHolderChanged 换掉 holderChanged 的默认做法，witnessReport 换掉取见证人节点上报的做法，测试用。
	onHolderChanged func(pid, name string, register bool)
	witnessReport   func(nodeID string) *nagiv1.ReportRequest
	// onForeignReport 换掉 foreignReport 记越权的做法，测试用。
	onForeignReport func(nodeID, container string)
	Q               *store.Queries
	Sealer          *sealer.Sealer
	Nodes           *nodes.Registry
	Log             *slog.Logger
	// Fingerprint 返回本面板的公钥指纹，写在下发的配置里（ContainerSpec.panel）。
	Fingerprint func() string
	// ReservedDomain 返回 true 的域名已经绑定给面板，项目不能再用。
	ReservedDomain func(domain string) bool

	mu    sync.Mutex
	locks map[string]*sync.Mutex
	// 每个节点上次下发的代理计划（连接 + 摘要），连接换了或计划变了才重新下发。
	linkSent map[string]linkSent
	// 从节点缓存拼回项目：每条连接只做一次，同一时间只有一次。
	rebuilt   map[*nodes.Conn]bool
	rebuildMu sync.Mutex
	// 上次尝试把某个容器的见证人换成本面板的时间。
	adoptTried map[string]time.Time
	// 以节点为准重建项目时，保留本面板原来的 webhook 令牌（项目 ID/容器名 → 令牌）。
	keepTokens map[string]string
	adoptedAt  map[string]time.Time
	// restamped：上次只为在节点缓存里记上本面板而重推的时间；warned：上次记某条警告的时间。
	restamped map[string]time.Time
	// unknown：节点上有、面板不认识、没有自动加入的容器（节点 ID → "项目/容器" → 容器）。
	unknown map[string]map[string]*nagiv1.UnknownContainer
	// stale：节点说配置由别的面板写过的项目（节点 ID → 项目 ID 集合），等管理员确认后才以节点为准重建。
	stale  map[string]map[string]bool
	warned map[string]time.Time
	// 第一次上报已经处理完的连接（之后才给它推代理计划）。
	synced map[*nodes.Conn]bool
	// backupReports：容器所在节点最近一次上报的、同步到各个备份节点的状态（"项目 ID/容器名" → 状态）。
	// 节点离线以后还留着：从备份节点恢复时要知道哪个备份节点的数据最新。只在内存里，面板重启后等节点重新上报。
	backupReports map[string]backupReport
	// oldSyncs：面板在后台等旧版本的源节点同步完的（容器，备份节点），"项目 ID/容器名/节点 ID"，见 waitOldSync。
	oldSyncs map[string]bool
	// retired：让原节点停掉已换到别的节点的容器的时间（"节点 ID/项目 ID/容器名"），见 retireMoved。
	retired map[string]time.Time
}

type backupReport struct {
	node   string // 上报的节点
	states []*nagiv1.BackupStatus
}

// lock 返回项目的互斥锁：同一个项目的修改和部署串行执行。
func (s *Service) lock(id string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.locks == nil {
		s.locks = map[string]*sync.Mutex{}
	}
	l, ok := s.locks[id]
	if !ok {
		l = &sync.Mutex{}
		s.locks[id] = l
	}
	return l
}

// ---- 加密 ----

func (s *Service) seal(m proto.Message, context string) ([]byte, error) {
	b, err := proto.Marshal(m)
	if err != nil {
		return nil, err
	}
	return s.Sealer.Seal(b, []byte(context))
}

func (s *Service) open(data []byte, context string, m proto.Message) error {
	b, err := s.Sealer.Open(data, []byte(context))
	if err != nil {
		return i18n.Detail(i18n.New("无法解密项目数据，面板主密钥可能已重新生成，请恢复原来的主密钥文件"), fmt.Errorf("解密 %s: %w", context, err))
	}
	return proto.Unmarshal(b, m)
}

func settingsCtx(id string) string      { return "project/" + id + "/settings" }
func sharedDraftCtx(id string) string   { return "project/" + id + "/shared-env-draft" }
func dockerCtx(id string) string        { return "project/" + id + "/docker" }
func draftCtx(id, name string) string   { return "container/" + id + "/" + name + "/draft" }
func secretsCtx(id, name string) string { return "container/" + id + "/" + name + "/secrets" }
func versionCtx(id, name string, v int64) string {
	return fmt.Sprintf("version/%s/%s/%d", id, name, v)
}

// secrets 是容器的密钥：webhook 令牌、deploy key 私钥、快照仓库密码。
type secrets struct {
	WebhookToken   string `json:"webhook_token"`
	DeployKey      []byte `json:"deploy_key"`
	BackupPassword string `json:"backup_password"`
}

func (s *Service) secrets(c store.Container) (secrets, error) {
	var out secrets
	b, err := s.Sealer.Open(c.Secrets, []byte(secretsCtx(c.ProjectID, c.Name)))
	if err != nil {
		return out, i18n.Detail(i18n.Errorf("无法解密容器 %s 的密钥，面板主密钥可能已重新生成，请恢复原来的主密钥文件", c.Name), err)
	}
	return out, json.Unmarshal(b, &out)
}

func (s *Service) settings(p store.Project) (*nagiv1.ProjectSettings, error) {
	out := &nagiv1.ProjectSettings{}
	return out, s.open(p.Settings, settingsCtx(p.ID), out)
}

func (s *Service) sharedEnvDraft(p store.Project) ([]*nagiv1.EnvVar, bool, error) {
	if p.SharedEnvDraft == nil {
		return nil, false, nil
	}
	l := &nagiv1.EnvList{}
	// 先解密再取值：写成一个 return 时 l.GetVars() 会先于 s.open 求值，拿到的是空的。
	if err := s.open(p.SharedEnvDraft, sharedDraftCtx(p.ID), l); err != nil {
		return nil, false, err
	}
	return l.GetVars(), true, nil
}

func (s *Service) dockerConfig(p store.Project) ([]byte, error) {
	if p.DockerConfig == nil {
		return nil, nil
	}
	return s.Sealer.Open(p.DockerConfig, []byte(dockerCtx(p.ID)))
}

func (s *Service) draft(c store.Container) (*nagiv1.ContainerConfig, error) {
	if c.Draft == nil {
		return nil, nil
	}
	cfg := &nagiv1.ContainerConfig{}
	return cfg, s.open(c.Draft, draftCtx(c.ProjectID, c.Name), cfg)
}

// versionData 解开一个版本的配置和当时的共享变量。
func (s *Service) versionData(v store.Version) (*nagiv1.ContainerConfig, []*nagiv1.EnvVar, error) {
	cfg := &nagiv1.ContainerConfig{}
	if err := s.open(v.Config, versionCtx(v.ProjectID, v.Container, v.Version)+"/config", cfg); err != nil {
		return nil, nil, err
	}
	env := &nagiv1.EnvList{}
	if err := s.open(v.SharedEnv, versionCtx(v.ProjectID, v.Container, v.Version)+"/shared-env", env); err != nil {
		return nil, nil, err
	}
	return cfg, env.GetVars(), nil
}

func (s *Service) sealVersion(id, name string, version int64, cfg *nagiv1.ContainerConfig, shared []*nagiv1.EnvVar) ([]byte, []byte, error) {
	c, err := s.seal(cfg, versionCtx(id, name, version)+"/config")
	if err != nil {
		return nil, nil, err
	}
	e, err := s.seal(&nagiv1.EnvList{Vars: shared}, versionCtx(id, name, version)+"/shared-env")
	return c, e, err
}

// ---- 读取 ----

func (s *Service) project(ctx context.Context, id string) (store.Project, error) {
	p, err := s.Q.GetProject(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return p, notFoundError{i18n.New("项目不存在")}
	}
	return p, err
}

func (s *Service) container(ctx context.Context, id, name string) (store.Container, error) {
	c, err := s.Q.GetContainer(ctx, store.GetContainerParams{ProjectID: id, Name: name})
	if errors.Is(err, sql.ErrNoRows) {
		return c, notFoundError{i18n.Errorf("容器 %s 不存在", name)}
	}
	return c, err
}

// latest 返回容器最新版本的记录、配置和共享变量。
func (s *Service) latest(ctx context.Context, c store.Container) (store.Version, *nagiv1.ContainerConfig, []*nagiv1.EnvVar, error) {
	v, err := s.Q.LatestVersion(ctx, store.LatestVersionParams{ProjectID: c.ProjectID, Container: c.Name})
	if err != nil {
		return v, nil, nil, err
	}
	cfg, env, err := s.versionData(v)
	return v, cfg, env, err
}

// deployed 返回容器当前部署的版本；从未部署时返回 nil。
func (s *Service) deployed(ctx context.Context, c store.Container) (*store.Version, error) {
	if c.DeployedVersion == 0 {
		return nil, nil
	}
	v, err := s.Q.GetVersion(ctx, store.GetVersionParams{ProjectID: c.ProjectID, Container: c.Name, Version: c.DeployedVersion})
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// checkData 是面板上解析 compose 时用的 data/ 目录：用容器在节点上的真实路径，判断挂载的路径是不是在 data/ 下面。
func checkData(c store.Container) string { return path.Join(c.Dir, "data") }

// Get 返回项目和各容器的运行状态。
func (s *Service) Get(ctx context.Context, id string) (*nagiv1.ProjectSummary, error) {
	p, err := s.project(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.summary(ctx, p)
}

// List 返回所有项目。
func (s *Service) List(ctx context.Context) ([]*nagiv1.ProjectSummary, error) {
	rows, err := s.Q.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*nagiv1.ProjectSummary, 0, len(rows))
	for _, p := range rows {
		sum, err := s.summary(ctx, p)
		if err != nil {
			s.Log.Warn("读取项目失败", "project", p.ID, "err", err)
			continue
		}
		out = append(out, sum)
	}
	return out, nil
}

func (s *Service) summary(ctx context.Context, p store.Project) (*nagiv1.ProjectSummary, error) {
	proj, err := s.assemble(ctx, p)
	if err != nil {
		return nil, err
	}
	return &nagiv1.ProjectSummary{Project: proj, Status: s.status(proj)}, nil
}

// assemble 组装对外的项目信息：设置、容器（最新版本的配置和草稿）、映射。
func (s *Service) assemble(ctx context.Context, p store.Project) (*nagiv1.Project, error) {
	settings, err := s.settings(p)
	if err != nil {
		return nil, err
	}
	// 旧版本界面、MCP 看的规则：项目生效的规则换成旧格式（设置里以前存的不再使用）。
	settings.AlertRules = s.legacyProjectRules(ctx, p.ID)
	proj := &nagiv1.Project{
		Id: p.ID, Name: p.Name, NetworkName: p.NetworkName, Revision: p.Revision,
		CreatedAt: timestamppb.New(time.Unix(p.CreatedAt, 0)), Settings: settings,
	}
	if p.RebuiltAt > 0 {
		proj.RebuiltAt = timestamppb.New(time.Unix(p.RebuiltAt, 0))
	}
	if proj.Group, err = s.Q.ProjectGroup(ctx, p.ID); err != nil {
		return nil, err
	}
	if proj.Tags, err = s.Q.ProjectTags(ctx, p.ID); err != nil {
		return nil, err
	}
	if d, ok, err := s.sharedEnvDraft(p); err != nil {
		return nil, err
	} else if ok {
		proj.HasSharedEnvDraft, proj.SharedEnvDraft = true, d
	}
	rows, err := s.Q.ListContainers(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	for _, c := range rows {
		mem, err := s.containerInfo(ctx, c, settings)
		if err != nil {
			return nil, err
		}
		proj.Stateful = proj.Stateful || mem.Stateful
		proj.Containers = append(proj.Containers, mem)
	}
	routes, err := s.Q.ListRoutes(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	for _, r := range routes {
		pr := RouteProto(r)
		pr.Error = i18n.Text(i18n.FromContext(ctx), pr.Error)
		proj.Routes = append(proj.Routes, pr)
	}
	if proj.Links, err = s.linkedProjects(ctx, p.ID); err != nil {
		return nil, err
	}
	return proj, nil
}

func (s *Service) containerInfo(ctx context.Context, c store.Container, settings *nagiv1.ProjectSettings) (*nagiv1.Container, error) {
	v, cfg, env, err := s.latest(ctx, c)
	if err != nil {
		return nil, err
	}
	draft, err := s.draft(c)
	if err != nil {
		return nil, err
	}
	sec, err := s.secrets(c)
	if err != nil {
		return nil, err
	}
	mem := &nagiv1.Container{
		Name: c.Name, Revision: c.Revision, LatestVersion: v.Version, DeployedVersion: c.DeployedVersion,
		CreatedAt: timestamppb.New(time.Unix(c.CreatedAt, 0)), Config: cfg, HasDraft: draft != nil, Draft: draft,
		DeployKey: c.DeployKeyPub, WebhookToken: sec.WebhookToken, LastCommit: c.LastCommit, Kind: spec.Kind(cfg),
		NodeId: c.NodeID, Dir: c.Dir, BackupNodeIds: store.BackupNodes(c), DisplayName: c.DisplayName, AlertRules: s.legacyContainerRules(ctx, c),
		SnapshotSchedule: containerSnapshotSchedule(c), PendingHa: pendingHAOf(c),
	}
	if cfg := failoverOf(c); cfg != nil {
		mem.Failover = cfg
		mem.FailoverHolder = s.reportedFailover(c.NodeID, c.ProjectID, c.Name)
		mem.FailoverStandby = s.reportedFailover(standbyOf(cfg, c.NodeID).GetNodeId(), c.ProjectID, c.Name)
		if m := s.Nodes.Mesh(); m != nil && cfg.GetWitnessIsPanel() {
			self := m.PublicKey()
			mem.FailoverWitnessSelf = string(cfg.GetWitness().GetKey()) == string(self[:])
		}
	}
	if len(mem.BackupNodeIds) > 0 {
		mem.BackupNodeId = mem.BackupNodeIds[0]
		// 按 backup_node_ids 的顺序对上源节点上报的状态，还没有上报的（刚添加的）给一个空的。
		reported := s.reportedBackups(c)
		for _, id := range mem.BackupNodeIds {
			st := &nagiv1.BackupStatus{TargetNodeId: id}
			for _, r := range reported {
				if r.GetTargetNodeId() == id {
					st = r
				}
			}
			mem.Backups = append(mem.Backups, st)
		}
		mem.Backup = mem.Backups[0]
		mem.BackupReplicaDirs = s.backupReplicaDirs(ctx, c, mem.BackupNodeIds)
	}
	if f := loadFacts(cfg, c.Name, settings.GetSharedEnv(), checkData(c), spec.ComposeProjectName(c.ProjectID, c.Name), checkData(c)); f.ok {
		mem.Stateful = f.stateful
		mem.UnmanagedVolumes, mem.HostNetworkServices = f.unmanaged, f.hostNet
	}
	if c.DeployedVersion != 0 && c.DeployedVersion == v.Version {
		// 部署的就是最新版本（多数容器）：配置和共享变量上面已经读出来了，不再读一遍、解密一遍。
		mem.SharedEnvOutdated = spec.SharedEnvChanged(cfg, c.Name, env, settings.GetSharedEnv())
	} else if dv, err := s.deployed(ctx, c); err == nil && dv != nil {
		if dcfg, denv, err := s.versionData(*dv); err == nil {
			mem.SharedEnvOutdated = spec.SharedEnvChanged(dcfg, c.Name, denv, settings.GetSharedEnv())
		}
	}
	return mem, nil
}

// status 汇总各节点最近一次上报的容器状态。节点离线的容器只列出 compose 里的服务，没有运行状态。
func (s *Service) status(p *nagiv1.Project) *nagiv1.ProjectStatus {
	st := &nagiv1.ProjectStatus{}
	reports := map[string]map[string]*nagiv1.ContainerStatus{} // 节点 → 容器名 → 状态
	for _, c := range p.GetContainers() {
		if _, ok := reports[c.GetNodeId()]; ok {
			continue
		}
		m := map[string]*nagiv1.ContainerStatus{}
		if conn, err := s.Nodes.Peek(c.GetNodeId()); err == nil {
			for _, cs := range conn.LastReport().GetContainers() {
				if cs.GetProjectId() == p.GetId() {
					m[cs.GetName()] = cs
				}
			}
		}
		reports[c.GetNodeId()] = m
	}
	for _, c := range p.GetContainers() {
		cs := reports[c.GetNodeId()][c.GetName()]
		if cs != nil {
			st.Services = append(st.Services, cs.GetServices()...)
			st.ImageUpdates = append(st.ImageUpdates, cs.GetImageUpdates()...)
			continue
		}
		dataDir := path.Join(c.GetDir(), "data")
		if f := loadFacts(c.GetConfig(), c.GetName(), p.GetSettings().GetSharedEnv(), dataDir, spec.ComposeProjectName(p.GetId(), c.GetName()), dataDir); f.ok {
			for _, name := range f.services {
				st.Services = append(st.Services, &nagiv1.ServiceStatus{Container: c.GetName(), Name: name, Image: f.images[name]})
			}
		}
	}
	return st
}

// ---- 项目 ----

// DefaultNetworkName 由项目名生成网络名：小写字母、数字和 -，汉字转成拼音，不超过 32 个字符。项目名里没有能用的字符时返回空。
func DefaultNetworkName(name string) string { return spec.Slug(name) }

func checkProjectName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 64 {
		return "", invalid("项目名称不能为空，且不超过 64 个字符")
	}
	return name, nil
}

// checkNetworkName 检查网络名的格式和在面板上唯一（except 是正在修改的项目）。
func (s *Service) checkNetworkName(ctx context.Context, name, except string) error {
	if err := spec.CheckNetworkName(name); err != nil {
		return err
	}
	if id, err := s.Q.ProjectByNetworkName(ctx, name); err == nil && id != except {
		return invalid("网络名 %s 已被其他项目使用", name)
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

// 快照份数上限的范围。下限留几份，免得一次部署前快照和手动快照就把能恢复的都挤掉。
const (
	minSnapshotLimit = 3
	maxSnapshotLimit = 1000
)

func cleanSettings(in *nagiv1.ProjectSettings) (*nagiv1.ProjectSettings, error) {
	out := &nagiv1.ProjectSettings{SnapshotIntervalMinutes: in.GetSnapshotIntervalMinutes(), SnapshotLimit: in.GetSnapshotLimit()}
	if in != nil {
		out.SnapshotBudgetMib = in.SnapshotBudgetMib
	}
	ports, err := spec.CleanInternalPorts(in.GetInternalPorts())
	if err != nil {
		return nil, err
	}
	out.InternalPorts = ports
	if out.SnapshotIntervalMinutes > spec.MaxSnapshotIntervalMinutes {
		return nil, invalid("定时快照间隔不能超过 7 天")
	}
	if sch := in.GetSnapshotSchedule(); sch != nil {
		if out.SnapshotSchedule, err = spec.CleanSnapshotSchedule(sch); err != nil {
			return nil, err
		}
		out.SnapshotIntervalMinutes = out.SnapshotSchedule.GetIntervalMinutes()
	}
	if n := out.SnapshotLimit; n != 0 && (n < minSnapshotLimit || n > maxSnapshotLimit) {
		return nil, invalid("快照份数上限须在 %d–%d 之间", minSnapshotLimit, maxSnapshotLimit)
	}
	if r := in.GetAlertRules(); r != nil {
		if err := alert.CheckRules(r); err != nil {
			return nil, err
		}
		if r = alert.ContainerPart(r); !alert.IsEmpty(r) {
			out.AlertRules = r
		}
	}
	if out.Egress, err = spec.CleanEgress(in.GetEgress()); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateRequest 是新建项目的参数。
type CreateRequest struct {
	Name, NetworkName string
	Settings          *nagiv1.ProjectSettings
	// 可选：第一个容器。
	Container *AddRequest
}

// Create 新建项目，可以同时加入第一个容器（只保存，不部署）。
func (s *Service) Create(ctx context.Context, req CreateRequest) (*nagiv1.Project, error) {
	name, err := checkProjectName(req.Name)
	if err != nil {
		return nil, err
	}
	network := strings.TrimSpace(req.NetworkName)
	if network == "" {
		if network = DefaultNetworkName(name); network == "" {
			return nil, invalid("项目名称中没有英文字母或数字，请填写网络名（小写字母、数字和 -）")
		}
	}
	if err := s.checkNetworkName(ctx, network, ""); err != nil {
		return nil, err
	}
	settings, err := cleanSettings(req.Settings)
	if err != nil {
		return nil, err
	}
	if err := spec.CheckEnv(req.Settings.GetSharedEnv()); err != nil {
		return nil, err
	}
	settings.SharedEnv = req.Settings.GetSharedEnv()
	// 新项目默认拦截容器访问节点本机和内网（见 docs/agent.md#出站限制）；升级前创建的项目没有这一项，按仅记录。
	if settings.Egress == nil {
		settings.Egress = &nagiv1.Egress{Mode: spec.EgressBlock}
	}
	id, err := spec.RandomHex(8)
	if err != nil {
		return nil, err
	}
	sealed, err := s.seal(settings, settingsCtx(id))
	if err != nil {
		return nil, err
	}
	if err := s.Q.InsertProject(ctx, store.InsertProjectParams{ID: id, Name: name, NetworkName: network, CreatedAt: time.Now().Unix(), Settings: sealed}); err != nil {
		return nil, err
	}
	if req.Container != nil {
		req.Container.ProjectID = id
		if err := s.addContainer(ctx, *req.Container); err != nil {
			_ = s.Q.DeleteProject(ctx, id)
			return nil, err
		}
	}
	p, err := s.project(ctx, id)
	if err != nil {
		return nil, err
	}
	s.Log.Info("项目已创建", "project", id, "name", name)
	return s.assemble(ctx, p)
}

func checkRevision(have, base int64) error {
	if base != 0 && base != have {
		return ErrConflict
	}
	return nil
}

// UpdateSettings 修改项目的名称、网络名、快照间隔、内部端口，立即生效（更新各节点上的缓存）。共享变量不在这里改。
func (s *Service) UpdateSettings(ctx context.Context, id string, base int64, name, network string, in *nagiv1.ProjectSettings) (*nagiv1.Project, error) {
	name, err := checkProjectName(name)
	if err != nil {
		return nil, err
	}
	network = strings.TrimSpace(network)
	l := s.lock(id)
	l.Lock()
	defer l.Unlock()
	p, err := s.project(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := checkRevision(p.Revision, base); err != nil {
		return nil, err
	}
	if network == "" {
		network = p.NetworkName
	}
	if err := s.checkNetworkName(ctx, network, id); err != nil {
		return nil, err
	}
	if network != p.NetworkName {
		if err := s.checkRenameNetwork(ctx, id, network); err != nil {
			return nil, err
		}
	}
	next, err := cleanSettings(in)
	if err != nil {
		return nil, err
	}
	old, err := s.settings(p)
	if err != nil {
		return nil, err
	}
	next.SharedEnv = old.GetSharedEnv()
	// 告警规则改在 设置 → 告警 里（覆盖）。旧版本的界面、MCP 带来的项目规则换成项目的覆盖；设置里的旧字段不再改。
	next.AlertRules = old.GetAlertRules()
	if r := in.GetAlertRules(); r != nil && s.Nodes != nil {
		policy, err := s.Nodes.AlertPolicy(ctx)
		if err != nil {
			return nil, err
		}
		layer := nodes.DiffRules(alert.Merge(policy.GetRules()), alert.FromLegacy(r, alert.ContainerRules), alert.ContainerRules)
		if err := s.Nodes.ReplaceAlertOverride(ctx, &nagiv1.AlertOverride{Scope: "project", ProjectId: id, Rules: layer}); err != nil {
			return nil, err
		}
	}
	mergeSnapshotSchedule(next, old)
	// 没带出站限制（只改别的设置）时保留原来的。
	if in.GetEgress() == nil {
		next.Egress = old.GetEgress()
	}
	sealed, err := s.seal(next, settingsCtx(id))
	if err != nil {
		return nil, err
	}
	if err := s.Q.UpdateProject(ctx, store.UpdateProjectParams{Name: name, NetworkName: network, Settings: sealed, ID: id}); err != nil {
		return nil, err
	}
	s.pushProject(ctx, id)
	s.refreshLinks()
	return s.reload(ctx, id)
}

func (s *Service) reload(ctx context.Context, id string) (*nagiv1.Project, error) {
	p, err := s.project(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.assemble(ctx, p)
}

// SaveSharedEnv 保存共享变量的草稿，返回引用了改动变量的容器（部署共享变量时默认一起部署）。
func (s *Service) SaveSharedEnv(ctx context.Context, id string, base int64, vars []*nagiv1.EnvVar) (*nagiv1.Project, []string, error) {
	if err := spec.CheckEnv(vars); err != nil {
		return nil, nil, err
	}
	l := s.lock(id)
	l.Lock()
	defer l.Unlock()
	p, err := s.project(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if err := checkRevision(p.Revision, base); err != nil {
		return nil, nil, err
	}
	sealed, err := s.seal(&nagiv1.EnvList{Vars: vars}, sharedDraftCtx(id))
	if err != nil {
		return nil, nil, err
	}
	if err := s.Q.SetSharedEnvDraft(ctx, store.SetSharedEnvDraftParams{SharedEnvDraft: sealed, ID: id}); err != nil {
		return nil, nil, err
	}
	settings, err := s.settings(p)
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.Q.ListContainers(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	var affected []string
	for _, c := range rows {
		cfg, err := s.currentConfig(ctx, c)
		if err != nil {
			continue
		}
		if spec.SharedEnvChanged(cfg, c.Name, settings.GetSharedEnv(), vars) {
			affected = append(affected, c.Name)
		}
	}
	proj, err := s.reload(ctx, id)
	return proj, affected, err
}

// currentConfig 返回容器要部署的配置：有草稿时是草稿，否则是最新版本。
func (s *Service) currentConfig(ctx context.Context, c store.Container) (*nagiv1.ContainerConfig, error) {
	if d, err := s.draft(c); err != nil || d != nil {
		return d, err
	}
	_, cfg, _, err := s.latest(ctx, c)
	return cfg, err
}

// DiscardSharedEnv 放弃共享变量的草稿。
func (s *Service) DiscardSharedEnv(ctx context.Context, id string, base int64) (*nagiv1.Project, error) {
	l := s.lock(id)
	l.Lock()
	defer l.Unlock()
	p, err := s.project(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := checkRevision(p.Revision, base); err != nil {
		return nil, err
	}
	if err := s.Q.SetSharedEnvDraft(ctx, store.SetSharedEnvDraftParams{SharedEnvDraft: nil, ID: id}); err != nil {
		return nil, err
	}
	return s.reload(ctx, id)
}

// Delete 删除项目：删除所有容器（节点上停止并删除，目录默认保留），再删除面板上的记录。
// 有容器所在的节点不在线时拒绝，免得节点上留下没人管的容器。
func (s *Service) Delete(ctx context.Context, id string, base int64, deleteDir bool, confirmName string) error {
	ctx = context.WithoutCancel(ctx)
	l := s.lock(id)
	l.Lock()
	defer l.Unlock()
	p, err := s.project(ctx, id)
	if err != nil {
		return err
	}
	if err := checkRevision(p.Revision, base); err != nil {
		return err
	}
	if deleteDir && confirmName != p.Name {
		return invalid("要同时删除容器目录，请输入项目名称 %s 确认", p.Name)
	}
	rows, err := s.Q.ListContainers(ctx, id)
	if err != nil {
		return err
	}
	for _, c := range rows {
		if _, err := s.agent(ctx, c.NodeID); err != nil {
			return err
		}
	}
	for _, c := range rows {
		if err := s.deleteOnNode(ctx, c, deleteDir); err != nil {
			return err
		}
		if err := s.Q.DeleteContainer(ctx, store.DeleteContainerParams{ProjectID: id, Name: c.Name}); err != nil {
			return err
		}
	}
	if err := s.Q.DeleteProject(ctx, id); err != nil {
		return err
	}
	s.Log.Info("项目已删除", "project", id, "name", p.Name, "delete_dir", deleteDir)
	s.refreshLinks()
	return nil
}

// agent 返回节点的客户端；节点不在线时说明是哪个节点。
func (s *Service) agent(ctx context.Context, nodeID string) (nagiv1.AgentServiceClient, error) {
	conn, err := s.Nodes.Get(nodeID)
	if err != nil {
		return nil, s.nodeErr(ctx, nodeID, err)
	}
	return conn.Agent, nil
}

// NodeRef 是报错里提到节点时用的引用：文字里是名称，另外带着 ID，返回给成员前可以按他看不看得到这台节点换掉
// 名称（api 的 scrubError）。生成报错时用它，不要直接拼名称。
func (s *Service) NodeRef(ctx context.Context, nodeID string) i18n.Ref {
	return i18n.NodeRef(nodeID, s.NodeName(ctx, nodeID))
}

func (s *Service) NodeName(ctx context.Context, nodeID string) string {
	if n, err := s.Q.GetNode(ctx, nodeID); err == nil {
		return n.Name
	}
	return nodeID
}
