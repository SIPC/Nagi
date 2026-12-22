package projects

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/nodes"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// 面板把容器的完整配置（ContainerSpec）下发给它所在的节点，节点缓存起来（见 docs/panel.md#项目数据）。
// 每次修改都推一次；节点离线时等它上报，发现缓存的修订号和面板上的不一样再补推。

// HashToken 计算 webhook 令牌的哈希（数据库里只存哈希）。
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// nodeErr 把节点离线的错误换成带节点名称的（errors.Is 照样能识别为 nodes.ErrOffline）。
func (s *Service) nodeErr(ctx context.Context, nodeID string, err error) error {
	if errors.Is(err, nodes.ErrOffline) {
		return nodes.NewOfflineError(nodeID, s.NodeName(ctx, nodeID))
	}
	return err
}

// specFor 组装容器的配置：version 是要运行的版本（0 表示还没部署过，配置用最新版本的），
// cfg、shared、images 为 nil 时按 version 的版本记录（或最新版本）取。
func (s *Service) specFor(ctx context.Context, p store.Project, c store.Container, version int64) (*nagiv1.ContainerSpec, error) {
	settings, err := s.settings(p)
	if err != nil {
		return nil, err
	}
	sec, err := s.secrets(c)
	if err != nil {
		return nil, err
	}
	docker, err := s.dockerConfig(p)
	if err != nil {
		return nil, err
	}
	sp := &nagiv1.ContainerSpec{
		ProjectId: p.ID, ProjectName: p.Name, NetworkName: p.NetworkName, Name: c.Name, Dir: c.Dir,
		Revision: c.Revision, ProjectRevision: p.Revision, Version: version,
		DeployKey: sec.DeployKey, DeployKeyPub: c.DeployKeyPub, DockerConfig: docker, BackupPassword: sec.BackupPassword,
		SnapshotLimit: settings.GetSnapshotLimit(), InternalPorts: settings.GetInternalPorts(),
		SnapshotBudgetMib: settings.GetSnapshotBudgetMib(),
		DisplayName:       c.DisplayName,
		SnapshotSchedule:  effectiveSnapshotSchedule(settings, c), ProjectSnapshotSchedule: spec.ProjectSnapshotSchedule(settings),
	}
	sp.SnapshotIntervalMinutes = spec.LegacySnapshotInterval(sp.SnapshotSchedule)
	sp.EffectiveAlertRules, sp.AlertRules = s.containerRules(ctx, settings, c)
	if s.Nodes != nil && sp.EffectiveAlertRules != nil {
		sp.RouteAlertRules = s.Nodes.RouteAlertRules(ctx, c.ProjectID, c.Name)
	}
	var v store.Version
	if version > 0 {
		v, err = s.Q.GetVersion(ctx, store.GetVersionParams{ProjectID: p.ID, Container: c.Name, Version: version})
	} else {
		v, err = s.Q.LatestVersion(ctx, store.LatestVersionParams{ProjectID: p.ID, Container: c.Name})
	}
	if err != nil {
		return nil, err
	}
	if sp.Config, sp.SharedEnv, err = s.versionData(v); err != nil {
		return nil, err
	}
	if version > 0 {
		_ = json.Unmarshal([]byte(v.Images), &sp.Images)
	}
	routes, err := s.Q.ListRoutes(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	for _, r := range routes {
		if r.Container == c.Name {
			sp.Routes = append(sp.Routes, spec.SplitRoute(RouteProto(r))...)
		}
	}
	sp.Stateful = s.stateful(ctx, sp.GetConfig(), c, sp.GetSharedEnv())
	if s.Fingerprint != nil {
		sp.Panel = s.Fingerprint()
	}
	ids := store.BackupNodes(c)
	var dirs map[string]string
	if len(ids) > 0 {
		dirs, err = s.Q.ListBackupReplicaDirs(ctx, c.ProjectID, c.Name)
		if err != nil {
			return nil, err
		}
	}
	for _, id := range ids {
		if n, err := s.Q.GetNode(ctx, id); err == nil && len(n.MeshKey) > 0 {
			target := backupTarget(n)
			target.ReplicaDir = proto.String(dirs[id])
			sp.Backups = append(sp.Backups, target)
		}
	}
	if len(sp.Backups) > 0 {
		sp.Backup = sp.Backups[0]
	}
	return sp, nil
}

// push 把容器当前部署的配置推给它所在的节点。节点不在线时返回错误（上线后由 Sync 补推）。
func (s *Service) push(ctx context.Context, projectID, name string) error {
	p, err := s.project(ctx, projectID)
	if err != nil {
		return err
	}
	c, err := s.container(ctx, projectID, name)
	if err != nil {
		return err
	}
	sp, err := s.specFor(ctx, p, c, c.DeployedVersion)
	if err != nil {
		return err
	}
	// 设置了顶替的容器，热备上的配置也要跟着更新。
	s.pushStandby(ctx, c)
	agent, err := s.agent(ctx, c.NodeID)
	if err != nil {
		return err
	}
	_, err = agent.PutContainer(ctx, &nagiv1.PutContainerRequest{Spec: sp})
	return err
}

// pushProject 把项目里所有容器的配置推给各自的节点（项目设置改了以后）。不在线的节点等它上线后补推。
func (s *Service) pushProject(ctx context.Context, projectID string) {
	rows, err := s.Q.ListContainers(ctx, projectID)
	if err != nil {
		return
	}
	for _, c := range rows {
		if err := s.push(ctx, projectID, c.Name); err != nil && !errors.Is(err, nodes.ErrOffline) {
			s.Log.Warn("下发容器配置失败", "project", projectID, "container", c.Name, "err", err)
		}
	}
}

const reportPushTimeout = 5 * time.Second

// syncReportedContainer 先确定节点和最新配置，只在需要创建或完整更新缓存时才走原来的串行下发。
func (s *Service) syncReportedContainer(ctx context.Context, conn *nodes.Conn, projectID, name string, sameCache bool) error {
	ctx, cancel := context.WithTimeout(ctx, reportPushTimeout)
	defer cancel()
	l := s.lock(projectID)
	if !l.TryLock() {
		return nil
	}
	c, err := s.container(ctx, projectID, name)
	if err != nil || c.NodeID != conn.NodeID {
		l.Unlock()
		return err
	}
	if !sameCache {
		defer l.Unlock()
		return s.push(ctx, projectID, name)
	}
	p, err := s.project(ctx, projectID)
	if err != nil {
		l.Unlock()
		return err
	}
	sp, err := s.specFor(ctx, p, c, c.DeployedVersion)
	l.Unlock()
	if err != nil {
		return err
	}
	_, err = conn.Agent.RefreshContainerDisplayName(ctx, &nagiv1.PutContainerRequest{Spec: sp})
	if !needsFullCachePush(err) || !l.TryLock() {
		return err
	}
	defer l.Unlock()
	c, err = s.container(ctx, projectID, name)
	if err != nil || c.NodeID != conn.NodeID {
		return err
	}
	return s.push(ctx, projectID, name)
}

// 旧节点或其他配置也发生变化时，保留原来的完整下发规则。
func needsFullCachePush(err error) bool {
	return status.Code(err) == codes.Unimplemented || status.Code(err) == codes.FailedPrecondition
}

// PrepareHandover 刷新即将移交的容器缓存。升级前写入的缓存不一定带备份位置，
// 必须在节点改换信任的面板之前写进去。
func (s *Service) PrepareHandover(ctx context.Context, projectID string) error {
	l := s.lock(projectID)
	l.Lock()
	defer l.Unlock()
	return s.PrepareHandoverLocked(ctx, projectID)
}

// PrepareHandoverLocked 要求调用方已持有项目锁。
func (s *Service) PrepareHandoverLocked(ctx context.Context, projectID string) error {
	rows, err := s.Q.ListContainers(ctx, projectID)
	if err != nil {
		return err
	}
	for _, c := range rows {
		if c.DeployedVersion > 0 && c.BackupNodeID != "" {
			if err := s.push(ctx, projectID, c.Name); err != nil {
				return i18n.Errorf("未能为容器 %s 保存移交所需的备份设置：%w", c.Name, err)
			}
		}
	}
	return nil
}

// Sync 在节点上报后调用：节点缓存的修订号和面板上的不一样（节点离线时改过配置），就补推。
// 节点上有、面板上没有的容器不动（面板丢失后由新面板接管时要用到这些缓存）。
func (s *Service) Sync(c *nodes.Conn, req *nagiv1.ReportRequest) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	have := map[string]*nagiv1.ContainerStatus{}
	for _, cs := range req.GetContainers() {
		have[cs.GetProjectId()+"/"+cs.GetName()] = cs
	}
	own := map[string]bool{}
	if list, err := s.Q.ListNodeContainers(ctx, c.NodeID); err == nil {
		for _, x := range list {
			own[x.ProjectID+"/"+x.Name] = true
		}
	}
	s.rememberBackups(c.NodeID, req.GetContainers(), own)
	// 节点上有面板不知道的容器（换了面板、换了主密钥）：从它的缓存把项目拼回来。
	stale := map[string]bool{}
	if !c.Pending() {
		// 节点上的配置是别的面板写的（本面板离开期间节点归别的面板管过）：本面板的记录可能旧了。
		// 这只是节点的一面之词，以节点为准要删掉项目的记录，所以列在节点页上，等管理员确认（AdoptStaleProject）。
		for _, id := range s.staleProjects(ctx, c.NodeID, req.GetContainers(), req.GetPanels()) {
			stale[id] = true
			s.warnOnce("stale:"+c.NodeID+"/"+id, "节点上的配置由别的面板写过，等管理员确认后以节点为准", "project", id, "node", c.NodeID)
		}
		if s.needsRebuild(ctx, req.GetContainers()) {
			s.rebuildFrom(ctx, c, false)
		}
	}
	s.mu.Lock()
	if s.stale == nil {
		s.stale = map[string]map[string]bool{}
	}
	s.stale[c.NodeID] = stale
	s.mu.Unlock()
	rows, err := s.Q.ListNodeContainers(ctx, c.NodeID)
	if err != nil {
		return
	}
	s.syncFailovers(ctx, c, req.GetFailovers())
	s.mu.Lock()
	if s.synced == nil {
		s.synced = map[*nodes.Conn]bool{}
	}
	// 这次连接第一次上报：更新它作为备份节点的副本登记（它离线期间源节点可能变了）。
	if !s.synced[c] && !c.Pending() {
		go s.registerBackupsOn(context.WithoutCancel(ctx), c)
	}
	s.synced[c] = true
	live := map[*nodes.Conn]bool{}
	for _, x := range s.Nodes.Conns() {
		live[x] = true
	}
	for x := range s.synced {
		if !live[x] && x != c {
			delete(s.synced, x)
		}
	}
	s.mu.Unlock()
	if rows, err = s.Q.ListNodeContainers(ctx, c.NodeID); err != nil {
		return
	}
	s.retireMoved(ctx, c, req.GetContainers(), rows)
	s.saveDeclaredPorts(ctx, rows, have)
	projects := map[string]store.Project{}
	self := s.ownPanels(ctx)
	for _, r := range rows {
		p, ok := projects[r.ProjectID]
		if !ok {
			if p, err = s.Q.GetProject(ctx, r.ProjectID); err != nil {
				continue
			}
			projects[r.ProjectID] = p
		}
		cs := have[r.ProjectID+"/"+r.Name]
		if stale[r.ProjectID] {
			continue // 等管理员确认，不拿本面板可能过期的配置覆盖节点上的
		}
		if cs != nil && otherPanelActive(cs, self, req.GetPanels()) {
			s.warnOnce("conflict:"+c.NodeID+"/"+r.ProjectID+"/"+r.Name, "节点同时被另一个面板管着，它改过这个容器的配置；本面板不覆盖。请在节点上移除不用的那个面板",
				"project", r.ProjectID, "container", r.Name, "node", c.NodeID)
			continue
		}
		// 节点缓存的配置是别的面板（拼回之前的旧面板、提升之前的主面板）写的，也重新推一次：
		// 缓存里记上本面板，下次就不会再被当成别的面板写的、又以节点为准重建一遍。推不进去时（节点报错）10 分钟后再试。
		ownCache := s.Fingerprint == nil || cs.GetPanel() == s.Fingerprint()
		if cs != nil && cs.GetRevision() == r.Revision && cs.GetProjectRevision() == p.Revision &&
			(ownCache || !s.restampDue(c.NodeID+"/"+r.ProjectID+"/"+r.Name)) {
			continue
		}
		// 设置了顶替的容器还没在这个节点上：节点正在（或将要）用副本恢复它，不能先放一份空的。
		if cs == nil && len(r.Failover) > 0 {
			continue
		}
		err := s.syncReportedContainer(ctx, c, r.ProjectID, r.Name, cs != nil && ownCache)
		if err != nil {
			s.Log.Warn("补推容器配置失败", "project", r.ProjectID, "container", r.Name, "node", c.NodeID, "err", err)
		}
	}
	s.pushAllLinks(ctx)
}

// retireMoved 处理节点上报、但面板上已经换到别的节点的容器（原节点离线时在备份节点上恢复了，或者重新部署到了其他节点）：
// 让这个节点停止并删除它，目录改名保留。正在操作的项目跳过（例如迁移进行到一半，面板还没改所在节点）。
// 面板上没有这个项目的不动：可能是换了面板、项目还没拼回来。
//
// 拿着项目锁只做核对，释放锁以后再调用节点：上报的节点可能被攻破，它报一个不属于它的容器、
// 收到删除请求不回应，就能把它知道 ID 的项目的锁一直占着，部署、改配置、迁移都被拖住。
// 核对一个、调用一个，不一次核对完再逐个调用：调用可能各要十几秒，这期间排在后面的容器可能被迁回或部署到这个节点，
// 按早先核对的结果去停，停掉的就是刚部署的那一份。
func (s *Service) retireMoved(ctx context.Context, c *nodes.Conn, reported []*nagiv1.ContainerStatus, rows []store.Container) {
	here := map[string]bool{}
	for _, r := range rows {
		here[r.ProjectID+"/"+r.Name] = true
	}
	for _, cs := range reported {
		if here[cs.GetProjectId()+"/"+cs.GetName()] || !s.shouldRetire(ctx, c, cs) {
			continue
		}
		key := c.NodeID + "/" + cs.GetProjectId() + "/" + cs.GetName()
		switch s.retireState(key, time.Now()) {
		case retireSettling:
			continue
		case retireRepeated:
			// 刚让它停掉的容器又报上来：正常节点停掉以后就不再上报，这是节点在报不属于它的容器。
			s.foreignReport(ctx, c, cs.GetProjectId(), cs.GetName())
			continue
		}
		// 带上核对的是哪一份（节点上报的修订号）：核对以后、调用之前容器又部署到了这个节点时，节点上的比它新，节点拒绝。
		// 旧版本节点不认这个字段，照旧停掉。
		_, err := c.Agent.DeleteContainer(ctx, &nagiv1.DeleteContainerRequest{ProjectId: cs.GetProjectId(), Container: cs.GetName(), Retire: true, Revision: cs.GetRevision()})
		if err != nil {
			s.Log.Warn("让原节点停止已换到其他节点的容器失败", "project", cs.GetProjectId(), "container", cs.GetName(), "node", c.NodeID, "err", err)
			continue
		}
		s.markRetired(key, time.Now())
		s.Log.Info("原节点上的容器已停止，目录改名保留", "project", cs.GetProjectId(), "container", cs.GetName(), "node", c.NodeID)
	}
}

// shouldRetire 拿着项目锁核对节点 c 上报的容器是不是已经换到了别的节点、该让 c 停掉。读的是此刻的记录，返回时锁已释放。
func (s *Service) shouldRetire(ctx context.Context, c *nodes.Conn, cs *nagiv1.ContainerStatus) bool {
	row, err := s.container(ctx, cs.GetProjectId(), cs.GetName())
	if err != nil || row.NodeID == c.NodeID {
		return false
	}
	// 设置了顶替的容器由节点之间的租约决定谁运行，被顶替的一方自己会退位。
	if cfg := failoverOf(row); cfg != nil && isParticipant(cfg, c.NodeID) {
		return false
	}
	l := s.lock(cs.GetProjectId())
	if !l.TryLock() {
		return false
	}
	defer l.Unlock()
	// 项目刚从节点缓存拼回，而这个节点上的这份比拼回的那份新（例如容器在备份节点上恢复过，
	// 拼回时先报上来的是旧的原节点）：换成这一份，旧的那份等它的节点下次上报时停掉。
	if p, perr := s.project(ctx, cs.GetProjectId()); perr == nil && recentlyRebuilt(p) && cs.GetRevision() > row.Revision {
		s.preferNewerCopy(ctx, c, row)
		return false
	}
	// 拿到锁以后再确认一次。
	row, err = s.container(ctx, cs.GetProjectId(), cs.GetName())
	return err == nil && row.NodeID != c.NodeID
}

// 让原节点停掉已换到别的节点的容器以后：retireSettle 之内又报上来的不管（那次上报可能是停掉之前发出的），
// 之后、retireMemory 之内又报上来的记一条越权、不再调用节点；过了 retireMemory 当作新的一次，再让它停一次。
const (
	retireSettle = 30 * time.Second
	retireMemory = 10 * time.Minute
)

type retireStatus int

const (
	retireNew retireStatus = iota
	retireSettling
	retireRepeated
)

// retireState 返回节点（key 是 节点/项目/容器）上报的这个容器最近有没有让它停过。
func (s *Service) retireState(key string, now time.Time) retireStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, ok := s.retired[key]
	switch {
	case !ok || now.Sub(at) >= retireMemory:
		return retireNew
	case now.Sub(at) < retireSettle:
		return retireSettling
	}
	return retireRepeated
}

// markRetired 记下节点已经停掉了这个容器，顺便删掉过期的记录。
func (s *Service) markRetired(key string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retired == nil {
		s.retired = map[string]time.Time{}
	}
	for k, at := range s.retired {
		if now.Sub(at) >= retireMemory {
			delete(s.retired, k)
		}
	}
	s.retired[key] = now
}

// foreignReport 记一条越权：节点上报了不属于它、刚让它停掉的容器。
func (s *Service) foreignReport(ctx context.Context, c *nodes.Conn, projectID, name string) {
	s.Log.Warn("节点上报了不属于它的容器", "project", projectID, "container", name, "node", c.NodeID)
	if s.onForeignReport != nil {
		s.onForeignReport(c.NodeID, projectID+"/"+name)
		return
	}
	if s.Nodes != nil {
		s.Nodes.PanelViolation(ctx, c, "report_foreign_container", projectID+"/"+name)
	}
}

// ---- 转换 ----

// errNoEntry 是入口节点都被移除了的端口映射的说明。返回给浏览器时按语言翻译（见 Get）。
var errNoEntry = i18n.New("没有入口节点，请编辑端口映射重新选择")

var errPendingEntry = i18n.New("从节点恢复的跨节点入口尚未确认，请编辑并保存端口映射")

// RouteProto 把数据库里的映射转成 proto。
func RouteProto(r store.Route) *nagiv1.Exposure {
	e := &nagiv1.Exposure{
		Name: r.Name, Container: r.Container, Service: r.Service, Target: uint32(r.Target), Protocol: r.Protocol,
		Published: uint32(r.Published), HttpOnly: r.HttpOnly != 0, NoLocalEntry: r.NoLocalEntry != 0, ProxyProtocol: r.ProxyProtocol != 0,
	}
	_ = json.Unmarshal([]byte(r.Domains), &e.Domains)
	_ = json.Unmarshal([]byte(r.EntryNodes), &e.EntryNodes)
	// 入口节点都被移除了：映射留着让用户重新选，但不生效。
	if e.NoLocalEntry && len(e.EntryNodes) == 0 {
		e.Error = errNoEntry.Error()
	}
	if r.PendingConfirmation != 0 {
		e.Error = errPendingEntry.Error()
	}
	return e
}

func versionProto(v store.Version) *nagiv1.Version {
	out := &nagiv1.Version{
		Container: v.Container, Version: v.Version, CreatedAt: timestamppb.New(time.Unix(v.CreatedAt, 0)),
		HasFiles: v.HasFiles != 0, RollbackOf: v.RollbackOf, Commit: v.GitCommit,
	}
	if v.DeployedAt.Valid {
		out.DeployedAt = timestamppb.New(time.Unix(v.DeployedAt.Int64, 0))
	}
	_ = json.Unmarshal([]byte(v.Images), &out.Images)
	return out
}

func deploymentProto(d store.Deployment) *nagiv1.Deployment {
	out := &nagiv1.Deployment{
		Id: d.ID, Time: timestamppb.New(time.Unix(d.CreatedAt, 0)), Source: d.Source,
		Success: d.Success == 1, Error: d.Error, RestoreOf: d.RestoreOf,
	}
	_ = json.Unmarshal([]byte(d.Containers), &out.Containers)
	_ = json.Unmarshal([]byte(d.Versions), &out.Versions)
	return out
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// declaredPorts 是容器各服务声明的端口，存在容器的记录里：服务名 → TCP 端口，"服务名/udp" → UDP 端口
// （服务名里不会有 /，不会撞；以前只记 TCP 的记录照样能读）。
type declaredPorts map[string][]uint32

func (d declaredPorts) tcp(svc string) []uint32 { return d[svc] }
func (d declaredPorts) udp(svc string) []uint32 { return d[svc+"/udp"] }

// add 加上节点上报的容器状态里各服务声明的端口。
func (d declaredPorts) add(cs *nagiv1.ContainerStatus) {
	put := func(key string, ports []uint32) {
		if len(ports) == 0 {
			return
		}
		all := append(d[key], ports...)
		slices.Sort(all)
		d[key] = slices.Compact(all)
	}
	for _, svc := range cs.GetServices() {
		put(svc.GetName(), svc.GetPorts())
		put(svc.GetName()+"/udp", svc.GetUdpPorts())
	}
}

// saveDeclaredPorts 记下节点上报的、本来就在这个节点上的容器声明的端口：节点断开时，
// 别的节点上的项目内网代理照旧按它放（见 docs/agent.md#项目内网）。
func (s *Service) saveDeclaredPorts(ctx context.Context, rows []store.Container, have map[string]*nagiv1.ContainerStatus) {
	for _, r := range rows {
		cs := have[r.ProjectID+"/"+r.Name]
		if cs == nil || !reportsPorts(cs) {
			continue // 容器停着时上报里没有端口，记下的保持不变
		}
		d := declaredPorts{}
		d.add(cs)
		b, _ := json.Marshal(d)
		if string(b) == r.DeclaredPorts {
			continue
		}
		if err := s.Q.SetContainerDeclaredPorts(ctx, store.SetContainerDeclaredPortsParams{DeclaredPorts: string(b), ProjectID: r.ProjectID, Name: r.Name}); err != nil {
			s.Log.Warn("保存容器声明的端口失败", "project", r.ProjectID, "container", r.Name, "err", err)
		}
	}
}

// preferNewerCopy 删掉容器的记录（保留 webhook 令牌），让节点 c 下次上报时按它缓存里更新的那份拼回。调用方持有项目的锁。
func (s *Service) preferNewerCopy(ctx context.Context, c *nodes.Conn, row store.Container) {
	if sec, err := s.secrets(row); err == nil {
		s.mu.Lock()
		if s.keepTokens == nil {
			s.keepTokens = map[string]string{}
		}
		s.keepTokens[row.ProjectID+"/"+row.Name] = sec.WebhookToken
		s.mu.Unlock()
	}
	if cfg := failoverOf(row); cfg != nil && cfg.GetWitnessIsPanel() {
		s.Nodes.ClearWitness(row.ProjectID, row.Name)
	}
	if err := s.Q.DeleteContainer(ctx, store.DeleteContainerParams{ProjectID: row.ProjectID, Name: row.Name}); err != nil {
		s.Log.Warn("换成更新的那份时删除旧记录失败", "project", row.ProjectID, "container", row.Name, "err", err)
		return
	}
	s.mu.Lock()
	delete(s.rebuilt, c)
	s.mu.Unlock()
	s.Log.Warn("节点上的这份比拼回的那份新，改用这一份", "project", row.ProjectID, "container", row.Name, "node", c.NodeID, "old_node", row.NodeID)
}

// reportsPorts 判断节点上报的容器状态里有没有端口（容器停着时没有）。
func reportsPorts(cs *nagiv1.ContainerStatus) bool {
	for _, svc := range cs.GetServices() {
		if len(svc.GetPorts()) > 0 || len(svc.GetUdpPorts()) > 0 {
			return true
		}
	}
	return false
}

// restampDue 判断是不是该再推一次（只为了在节点缓存里记上本面板）：同一个容器 10 分钟最多一次。
func (s *Service) restampDue(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.restamped == nil {
		s.restamped = map[string]time.Time{}
	}
	if time.Since(s.restamped[key]) < 10*time.Minute {
		return false
	}
	s.restamped[key] = time.Now()
	return true
}

// warnOnce 同一件事每小时最多记一条警告。
func (s *Service) warnOnce(key, msg string, args ...any) {
	s.mu.Lock()
	if s.warned == nil {
		s.warned = map[string]time.Time{}
	}
	due := time.Since(s.warned[key]) >= time.Hour
	if due {
		s.warned[key] = time.Now()
	}
	s.mu.Unlock()
	if due {
		s.Log.Warn(msg, args...)
	}
}
