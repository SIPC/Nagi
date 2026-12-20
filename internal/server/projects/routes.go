package projects

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/store"
	"github.com/compose-spec/compose-go/v2/types"
	"google.golang.org/protobuf/proto"
)

// 端口映射（见 docs/exposure.md）：属于容器，存在面板上，开在入口节点（默认是容器所在的节点）上，改了立即生效（推给节点）。

func (s *Service) stateful(ctx context.Context, cfg *nagiv1.ContainerConfig, c store.Container, shared []*nagiv1.EnvVar) bool {
	cp, err := spec.Load(ctx, cfg, c.Name, shared, checkData(c), spec.ComposeProjectName(c.ProjectID, c.Name))
	if err != nil {
		return false
	}
	return spec.IsStateful(cfg, cp, spec.PreservePaths(cfg, cp, checkData(c)))
}

// SaveRoute 新建或修改一条映射，立即生效。
func (s *Service) SaveRoute(ctx context.Context, projectID string, in *nagiv1.Exposure) (*nagiv1.Project, error) {
	return s.saveRoute(ctx, projectID, in, "")
}

func (s *Service) saveRoute(ctx context.Context, projectID string, in *nagiv1.Exposure, batch string) (*nagiv1.Project, error) {
	if in == nil {
		return nil, invalid("缺少端口映射")
	}
	r := spec.NormalizeRoute(in)
	r.Error = ""
	if err := spec.CheckRoute(r); err != nil {
		return nil, err
	}
	l := s.lock(projectID)
	l.Lock()
	defer l.Unlock()
	if batch != "" {
		owned, err := s.HandoverOwns(ctx, batch, projectID)
		if err != nil {
			return nil, err
		}
		if !owned || r.GetName() == "" {
			return nil, invalid("目标项目或映射身份不匹配")
		}
	}
	c, err := s.container(ctx, projectID, r.GetContainer())
	if err != nil {
		return nil, invalid("容器 %s 不存在", r.GetContainer())
	}
	if err := s.checkService(ctx, c, r.GetService()); err != nil {
		return nil, err
	}
	existing, err := s.Q.ListRoutes(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var old *store.Route
	taken := map[string]bool{}
	for i, e := range existing {
		taken[e.Name] = true
		if e.Name == r.GetName() {
			old = &existing[i]
		}
	}
	if r.GetName() == "" {
		r.Name = spec.NewRouteName(r, taken)
	} else if old == nil && batch == "" {
		return nil, invalid("端口映射 %s 不存在", r.GetName())
	}
	if batch != "" && old != nil {
		if !proto.Equal(r, spec.NormalizeRoute(RouteProto(*old))) {
			return nil, invalid("目标端口映射已变化，不会覆盖")
		}
		if old.PendingConfirmation == 0 {
			return s.reload(ctx, projectID)
		}
	}
	if err := s.checkConflicts(ctx, c.NodeID, projectID, r.GetName(), r); err != nil {
		return nil, err
	}
	if err := s.checkEntries(ctx, c, old, r); err != nil {
		return nil, err
	}
	if err := s.checkRouteNodes(ctx, c, r); err != nil {
		return nil, err
	}
	if err := s.upsertRoute(ctx, projectID, r); err != nil {
		return nil, err
	}
	_ = s.Q.BumpContainer(ctx, store.BumpContainerParams{ProjectID: projectID, Name: c.Name})
	// 映射原来属于另一个容器时，那个容器的缓存也要更新。
	if old != nil && old.Container != c.Name {
		_ = s.Q.BumpContainer(ctx, store.BumpContainerParams{ProjectID: projectID, Name: old.Container})
		_ = s.push(ctx, projectID, old.Container)
	}
	if err := s.push(ctx, projectID, c.Name); err != nil {
		// 节点检查端口失败（被其他程序占用）时撤销。
		if old != nil {
			_ = s.upsertRoute(ctx, projectID, RouteProto(*old))
		} else {
			_ = s.Q.DeleteRoute(ctx, store.DeleteRouteParams{ProjectID: projectID, Name: r.GetName()})
		}
		_ = s.Q.BumpContainer(ctx, store.BumpContainerParams{ProjectID: projectID, Name: c.Name})
		return nil, s.nodeErr(ctx, c.NodeID, err)
	}
	s.refreshLinks()
	return s.reload(ctx, projectID)
}

func (s *Service) upsertRoute(ctx context.Context, projectID string, r *nagiv1.Exposure) error {
	domains, _ := json.Marshal(r.GetDomains())
	if r.GetDomains() == nil {
		domains = []byte("[]")
	}
	entries, _ := json.Marshal(r.GetEntryNodes())
	if r.GetEntryNodes() == nil {
		entries = []byte("[]")
	}
	return s.Q.UpsertRoute(ctx, store.UpsertRouteParams{
		ProjectID: projectID, Name: r.GetName(), Container: r.GetContainer(), Service: r.GetService(), Target: int64(r.GetTarget()),
		Protocol: r.GetProtocol(), Published: int64(r.GetPublished()), Domains: string(domains), HttpOnly: boolInt(r.GetHttpOnly()),
		EntryNodes: string(entries), NoLocalEntry: boolInt(r.GetNoLocalEntry()), ProxyProtocol: boolInt(r.GetProxyProtocol()),
		PendingConfirmation: boolInt(r.GetError() == errPendingEntry.Error()),
	})
}

// checkEntries 检查映射的入口节点：入口节点在线、版本支持、没有关掉 Caddy，端口没被节点上的其他程序占用；
// 容器所在节点和顶替节点也要支持（要由它们放行入口节点的连接）。old 是修改前的映射：入口和端口都没变的节点不用再查，它不在线也能改别的。
func (s *Service) checkEntries(ctx context.Context, c store.Container, old *store.Route, r *nagiv1.Exposure) error {
	var before *nagiv1.Exposure
	if old != nil && old.PendingConfirmation == 0 {
		before = RouteProto(*old)
	}
	samePorts := before != nil && slices.Equal(spec.ListenPorts(before), spec.ListenPorts(r))
	// 容器所在节点上的域名：80 和 443 被其他程序占着时，那里的 Caddy 整个起不来。旧版本和没有 Caddy 的节点不查；不在线的等下发配置时报错。
	if !r.GetNoLocalEntry() && !(samePorts && !before.GetNoLocalEntry()) && len(r.GetDomains()) > 0 {
		if conn, err := s.Nodes.Get(c.NodeID); err == nil {
			if info := conn.LastReport().GetNode(); info.GetCrossNodeEntry() && !info.GetProxyDisabled() {
				cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				_, err := conn.Agent.CheckPorts(cctx, &nagiv1.CheckPortsRequest{Routes: spec.SplitRoute(r)})
				cancel()
				if err != nil {
					return err
				}
			}
		}
	}
	if len(r.GetEntryNodes()) == 0 {
		return nil
	}
	for _, id := range failoverNodes(c) {
		if conn, err := s.Nodes.Peek(id); err == nil && !conn.LastReport().GetNode().GetCrossNodeEntry() {
			return invalid("节点 %s 版本过低，升级后才能作为跨节点入口", s.NodeRef(ctx, id))
		}
	}
	for _, id := range r.GetEntryNodes() {
		if samePorts && slices.Contains(before.GetEntryNodes(), id) {
			continue
		}
		conn, n, err := s.targetNode(ctx, id)
		if err != nil {
			return err
		}
		info := conn.LastReport().GetNode()
		if !info.GetCrossNodeEntry() {
			return invalid("节点 %s 版本过低，升级后才能作为跨节点入口", i18n.NodeRef(n.ID, n.Name))
		}
		if info.GetProxyDisabled() {
			return invalid("节点 %s 没有启动 Caddy，无法作为入口节点", i18n.NodeRef(n.ID, n.Name))
		}
		cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		_, err = conn.Agent.CheckPorts(cctx, &nagiv1.CheckPortsRequest{Routes: spec.SplitRoute(r)})
		cancel()
		if err != nil {
			return err
		}
	}
	return nil
}

// checkRouteNodes 检查映射用到的新功能节点是否支持：PROXY protocol 要容器所在的节点、顶替节点（从本地进来时）和入口节点都支持；
// 同时开 TCP 和 UDP 时入口节点要支持（旧版本的入口节点分不清两条同名的入口）。只查在线的节点，不在线的上线后由用户自己留意。
func (s *Service) checkRouteNodes(ctx context.Context, c store.Container, r *nagiv1.Exposure) error {
	var ids []string
	if r.GetProxyProtocol() && !r.GetNoLocalEntry() {
		ids = append(ids, failoverNodes(c)...)
	}
	if r.GetProxyProtocol() || r.GetProtocol() == spec.ProtoTCPUDP {
		ids = append(ids, r.GetEntryNodes()...)
	}
	for _, id := range ids {
		if conn, err := s.Nodes.Peek(id); err == nil && !conn.LastReport().GetNode().GetProxyProtocol() {
			if r.GetProxyProtocol() {
				return invalid("节点 %s 版本过低，升级后才能使用 PROXY protocol", s.NodeRef(ctx, id))
			}
			return invalid("节点 %s 版本过低，升级后才能作为同时开 TCP 和 UDP 的入口节点", s.NodeRef(ctx, id))
		}
	}
	return nil
}

// ForgetEntryNode 把节点从所有映射的入口里去掉（节点被移除时）。入口都没了的映射标为无效，不会悄悄改回从容器所在节点开放。
func (s *Service) ForgetEntryNode(ctx context.Context, nodeID string) {
	all, err := s.Q.ListAllRoutes(ctx)
	if err != nil {
		s.Log.Warn("整理映射的入口节点失败", "node", nodeID, "err", err)
		return
	}
	for _, row := range all {
		r := RouteProto(row)
		if !slices.Contains(r.GetEntryNodes(), nodeID) {
			continue
		}
		l := s.lock(row.ProjectID)
		l.Lock()
		r.EntryNodes = slices.DeleteFunc(r.EntryNodes, func(n string) bool { return n == nodeID })
		if err := s.upsertRoute(ctx, row.ProjectID, r); err != nil {
			s.Log.Warn("整理映射的入口节点失败", "project", row.ProjectID, "route", row.Name, "err", err)
		} else {
			_ = s.Q.BumpContainer(ctx, store.BumpContainerParams{ProjectID: row.ProjectID, Name: row.Container})
			if err := s.push(ctx, row.ProjectID, row.Container); err != nil {
				s.Log.Warn("去掉入口节点后下发配置失败（节点上线后补推）", "project", row.ProjectID, "container", row.Container, "err", err)
			}
		}
		l.Unlock()
	}
	s.refreshLinks()
}

// DeleteRoute 删除一条映射，立即生效。
func (s *Service) DeleteRoute(ctx context.Context, projectID, name string) (*nagiv1.Project, error) {
	l := s.lock(projectID)
	l.Lock()
	defer l.Unlock()
	existing, err := s.Q.ListRoutes(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for _, e := range existing {
		if e.Name != name {
			continue
		}
		if err := s.Q.DeleteRoute(ctx, store.DeleteRouteParams{ProjectID: projectID, Name: name}); err != nil {
			return nil, err
		}
		_ = s.Q.BumpContainer(ctx, store.BumpContainerParams{ProjectID: projectID, Name: e.Container})
		if err := s.push(ctx, projectID, e.Container); err != nil {
			s.Log.Warn("删除映射后下发配置失败（节点上线后补推）", "project", projectID, "container", e.Container, "err", err)
		}
		s.refreshLinks()
		return s.reload(ctx, projectID)
	}
	return nil, invalid("端口映射 %s 不存在", name)
}

// checkService 检查服务在容器的 compose（最新版本或草稿）里，且不是 host 网络。
func (s *Service) checkService(ctx context.Context, c store.Container, service string) error {
	var cfgs []*nagiv1.ContainerConfig
	if _, cfg, _, err := s.latest(ctx, c); err == nil {
		cfgs = append(cfgs, cfg)
	}
	if d, err := s.draft(c); err == nil && d != nil {
		cfgs = append(cfgs, d)
	}
	for _, cfg := range cfgs {
		cp, err := spec.Load(ctx, cfg, c.Name, nil, checkData(c), spec.ComposeProjectName(c.ProjectID, c.Name))
		if err != nil {
			continue
		}
		if svc, ok := cp.Services[service]; ok {
			if svc.NetworkMode == "host" {
				return invalid("容器 %s 使用 host 网络，端口已直接对外，无法再经 Caddy 开放", service)
			}
			return nil
		}
	}
	return invalid("容器组 %s 中没有容器 %s", c.Name, service)
}

// checkConflicts 检查一条映射和同一节点上所有映射的端口、整个面板上的域名是否冲突。
// nodeID 是容器要放的节点；映射占用它所有入口节点上的端口。skipProject/skipName 是正在修改的这条映射本身。
func (s *Service) checkConflicts(ctx context.Context, nodeID, skipProject, skipName string, r *nagiv1.Exposure) error {
	mine := spec.EntryNodesOf(r, nodeID)
	for _, d := range r.GetDomains() {
		if s.ReservedDomain != nil && s.ReservedDomain(d) {
			return invalid("域名 %s 已绑定给面板", d)
		}
	}
	ports := map[spec.PortKey]bool{}
	for _, k := range spec.UsedPorts(r) {
		ports[k] = true
	}
	all, err := s.Q.ListAllRoutes(ctx)
	if err != nil {
		return err
	}
	containers, err := s.Q.ListAllContainers(ctx)
	if err != nil {
		return err
	}
	nodeOf := map[string]string{}
	for _, c := range containers {
		nodeOf[c.ProjectID+"/"+c.Name] = c.NodeID
	}
	names := map[string]string{}
	for _, other := range all {
		if other.PendingConfirmation != 0 {
			continue
		}
		if other.ProjectID == skipProject && other.Name == skipName {
			continue
		}
		name, ok := names[other.ProjectID]
		if !ok {
			name = other.ProjectID
			if p, err := s.Q.GetProject(ctx, other.ProjectID); err == nil {
				name = p.Name
			}
			names[other.ProjectID] = name
		}
		o := RouteProto(other)
		for _, d := range o.GetDomains() {
			for _, mine := range r.GetDomains() {
				if d == mine {
					return invalid("域名 %s 已被项目 %s 的端口映射 %s 使用", d, name, other.Name)
				}
			}
		}
		if !slices.ContainsFunc(spec.EntryNodesOf(o, nodeOf[other.ProjectID+"/"+other.Container]), func(n string) bool { return slices.Contains(mine, n) }) {
			continue
		}
		for _, k := range spec.UsedPorts(o) {
			if ports[k] {
				return invalid("%s 端口 %d 已被项目 %s 的端口映射 %s 使用（同一节点）", strings.ToUpper(k.Proto), k.Port, name, other.Name)
			}
		}
	}
	return nil
}

// importPorts 把容器 compose 里新出现的 ports 导入成映射：导入过的端口记在容器的记录里，用户改过或删掉的映射
// 不会被覆盖或加回来。和其他映射冲突的不导入，只在部署日志里提示。
func (s *Service) importPorts(ctx context.Context, p store.Project, c store.Container, cp *types.Project, out Output) error {
	imported := map[string]bool{}
	var list []string
	if err := json.Unmarshal([]byte(c.ImportedPorts), &list); err == nil {
		for _, k := range list {
			imported[k] = true
		}
	}
	existing, err := s.Q.ListRoutes(ctx, p.ID)
	if err != nil {
		return err
	}
	taken := map[string]bool{}
	for _, e := range existing {
		taken[e.Name] = true
	}
	changed := false
	for _, port := range spec.ComposePorts(c.Name, cp) {
		if imported[port.Key] {
			continue
		}
		imported[port.Key], changed = true, true
		if port.Skip != nil {
			out(i18n.Localize(i18n.FromContext(ctx), port.Skip))
			continue
		}
		r := port.Route
		if err := s.checkConflicts(ctx, c.NodeID, p.ID, "", r); err != nil {
			out(i18n.T(ctx, "compose 中 %s 的端口 %d 未开放：%v", r.GetService(), r.GetTarget(), err))
			continue
		}
		r.Name = spec.NewRouteName(r, taken)
		taken[r.Name] = true
		if err := s.upsertRoute(ctx, p.ID, r); err != nil {
			return err
		}
		if port.Guessed {
			out(i18n.T(ctx, "已按配置中的端口添加端口映射：%s（按端口推测为网站，以 HTTP 开放；如果不是，请在端口映射中改为 TCP）", spec.RouteLabel(r)))
		} else {
			out(i18n.T(ctx, "已按配置中的端口添加端口映射：%s", spec.RouteLabel(r)))
		}
	}
	if !changed {
		return nil
	}
	list = list[:0]
	for k := range imported {
		list = append(list, k)
	}
	sort.Strings(list)
	data, _ := json.Marshal(list)
	return s.Q.SetContainerImportedPorts(ctx, store.SetContainerImportedPortsParams{ImportedPorts: string(data), ProjectID: p.ID, Name: c.Name})
}
