package projects

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/protobuf/proto"
)

// LockHandoverProjects keeps edits and deploys to the selected projects out of
// the interval between manifest validation and removal of their source records.
func (s *Service) LockHandoverProjects(ids []string) func() {
	ordered := slices.Clone(ids)
	slices.Sort(ordered) // Connect takes two project locks in ID order too.
	for _, id := range ordered {
		s.lock(id).Lock()
	}
	return func() {
		for _, id := range ordered {
			s.lock(id).Unlock()
		}
	}
}

// HandoverItems captures panel-owned configuration without exporting runtime
// credentials, shared environment values or container configuration bodies.
func (s *Service) HandoverItems(ctx context.Context, projectIDs []string) ([]*nagiv1.HandoverItem, error) {
	var items []*nagiv1.HandoverItem
	for _, id := range projectIDs {
		p, err := s.project(ctx, id)
		if err != nil {
			return nil, err
		}
		settings, err := s.settings(p)
		if err != nil {
			return nil, err
		}
		settings.SharedEnv, settings.AlertRules = nil, nil
		nodes, err := s.RelatedNodes(ctx, id)
		if err != nil {
			return nil, err
		}
		deps := make([]string, 0, len(nodes))
		for n := range nodes {
			deps = append(deps, n)
		}
		sort.Strings(deps)
		items = append(items,
			&nagiv1.HandoverItem{Id: "project:" + id, Kind: "project", ProjectId: id, Label: p.Name, DependencyNodeIds: deps,
				Source: &nagiv1.HandoverValue{Summary: p.NetworkName}, ProjectSettings: settings},
			&nagiv1.HandoverItem{Id: "egress:" + id, Kind: "egress", ProjectId: id, Label: p.Name, DependencyNodeIds: deps,
				Source: &nagiv1.HandoverValue{Egress: &nagiv1.Egress{Mode: spec.EgressMode(settings.GetEgress()), Allow: settings.GetEgress().GetAllow()}}},
		)
		cs, err := s.Q.ListContainers(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			key := id + ":" + c.Name
			items = append(items, &nagiv1.HandoverItem{Id: "container:" + key, Kind: "container", ProjectId: id, Container: c.Name,
				Label: p.Name + " / " + c.Name, NodeId: c.NodeID, Source: &nagiv1.HandoverValue{Summary: c.NodeID}})
			for _, backup := range store.BackupNodes(c) {
				items = append(items, &nagiv1.HandoverItem{Id: "backup:" + key + ":" + backup, Kind: "backup", ProjectId: id, Container: c.Name,
					Label: p.Name + " / " + c.Name, NodeId: backup, Source: &nagiv1.HandoverValue{Summary: backup}, DependencyNodeIds: []string{c.NodeID, backup}})
			}
			if f := failoverOf(c); f != nil {
				participants := []string{f.GetA().GetNodeId(), f.GetB().GetNodeId()}
				witness := f.GetWitness().GetNodeId()
				if witness != "" {
					participants = append(participants, witness)
				} else if f.GetWitnessIsPanel() {
					witness = "原面板"
				}
				items = append(items,
					&nagiv1.HandoverItem{Id: "failover:" + key, Kind: "failover", ProjectId: id, Container: c.Name, Label: p.Name + " / " + c.Name,
						Source: &nagiv1.HandoverValue{Summary: strings.Join(participants[:2], " / ")}, DependencyNodeIds: participants, Failover: f},
					&nagiv1.HandoverItem{Id: "witness:" + key, Kind: "witness", ProjectId: id, Container: c.Name, Label: p.Name + " / " + c.Name,
						Source: &nagiv1.HandoverValue{Summary: witness}, DependencyNodeIds: participants})
			}
		}
		routes, err := s.Q.ListRoutes(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, row := range routes {
			r := RouteProto(row)
			deps := slices.Clone(r.GetEntryNodes())
			for _, c := range cs {
				if c.Name == r.GetContainer() {
					deps = append(deps, failoverNodes(c)...)
					break
				}
			}
			items = append(items, &nagiv1.HandoverItem{Id: "route:" + id + ":" + r.GetName(), Kind: "route", ProjectId: id,
				Container: r.GetContainer(), Label: r.GetName(), RouteName: r.GetName(), Route: r, DependencyNodeIds: deps,
				Source: &nagiv1.HandoverValue{Summary: handoverRouteSummary(r)}})
		}
	}
	links, err := s.Q.ListProjectLinks(ctx)
	if err != nil {
		return nil, err
	}
	for _, l := range links {
		if slices.Contains(projectIDs, l.A) || slices.Contains(projectIDs, l.B) {
			var deps []string
			for _, item := range items {
				if item.GetKind() == "project" && (item.GetProjectId() == l.A || item.GetProjectId() == l.B) {
					deps = append(deps, item.GetDependencyNodeIds()...)
				}
			}
			sort.Strings(deps)
			items = append(items, &nagiv1.HandoverItem{Id: "project_link:" + l.A + ":" + l.B, Kind: "project_link",
				ProjectId: l.A, OtherProjectId: l.B, Label: l.A + " / " + l.B, DependencyNodeIds: slices.Compact(deps),
				Source: &nagiv1.HandoverValue{Summary: "已连接"}})
		}
	}
	return items, nil
}

func handoverRouteSummary(r *nagiv1.Exposure) string {
	entry := strings.Join(r.GetEntryNodes(), ", ")
	if !r.GetNoLocalEntry() {
		entry = strings.TrimSuffix("容器所在节点, "+entry, ", ")
	}
	return fmt.Sprintf("%s · %s:%d → %s:%d · 域名 [%s] · 入口 [%s] · 仅 HTTP: %t · PROXY protocol: %t",
		r.GetName(), r.GetProtocol(), r.GetPublished(), r.GetService(), r.GetTarget(), strings.Join(r.GetDomains(), ", "),
		entry, r.GetHttpOnly(), r.GetProxyProtocol())
}

func (s *Service) nodeHandover(ctx context.Context, nodeID string) (string, *nagiv1.HandoverManifest, error) {
	b, err := s.Q.HandoverByNode(ctx, nodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	m := &nagiv1.HandoverManifest{}
	return b.ID, m, proto.Unmarshal(b.Manifest, m)
}

func manifestItem(m *nagiv1.HandoverManifest, id string) *nagiv1.HandoverItem {
	for _, item := range m.GetItems() {
		if item.GetId() == id {
			return item
		}
	}
	return nil
}

// Retain expected HA candidates even when a peer has not enrolled yet. The
// existing per-container approval validates identities and dependencies again.
func handoverPendingHA(m *nagiv1.HandoverManifest, node string, sp *nagiv1.ContainerSpec, fo *nagiv1.FailoverStatus, verified *nagiv1.PendingHA) *nagiv1.PendingHA {
	p := &nagiv1.PendingHA{}
	key := sp.GetProjectId() + ":" + sp.GetName()
	for _, n := range m.GetNodes() {
		if n.GetId() != node && manifestItem(m, "backup:"+key+":"+n.GetId()) != nil {
			p.BackupNodeIds = append(p.BackupNodeIds, n.GetId())
			if dir, ok := verified.GetBackupReplicaDirs()[n.GetId()]; ok {
				if p.BackupReplicaDirs == nil {
					p.BackupReplicaDirs = make(map[string]string)
				}
				p.BackupReplicaDirs[n.GetId()] = dir
			}
		}
	}
	if len(p.BackupNodeIds) > 0 {
		p.BackupNodeId = p.BackupNodeIds[0]
	}
	if f := manifestItem(m, "failover:"+key).GetFailover(); f != nil && fo.GetRole() == "holder" && isParticipant(f, node) && proto.Equal(f, fo.GetConfig()) {
		p.Failover, p.FailoverEpoch = f, fo.GetEpoch()
	}
	if len(p.BackupNodeIds) == 0 && p.GetFailover() == nil {
		return nil
	}
	p.Privileged, _ = spec.PrivilegeReasons(sp.GetConfig(), sp.GetName())
	return p
}

// The first report can produce a plan before every expected container exists.
// Keep known blocks in that plan; a missing container is not an authorization
// to replace a cached block with the default log-only behavior.
func (s *Service) preserveHandoverEgress(ctx context.Context, node string, plan *nagiv1.LinkPlan) error {
	batch, m, err := s.nodeHandover(ctx, node)
	if err != nil || batch == "" {
		return err
	}
	for _, i := range m.GetItems() {
		old := i.GetSource().GetEgress()
		if i.GetKind() != "egress" || spec.EgressMode(old) != spec.EgressBlock || !slices.Contains(i.GetDependencyNodeIds(), node) {
			continue
		}
		id := i.GetProjectId()
		idx := slices.IndexFunc(plan.GetEgress(), func(e *nagiv1.ProjectEgress) bool { return e.GetProjectId() == id })
		if idx < 0 {
			plan.Egress = append(plan.Egress, &nagiv1.ProjectEgress{ProjectId: id, Egress: old})
			continue
		}
		if !spec.EgressEqual(old, plan.Egress[idx].GetEgress()) {
			owned, err := s.HandoverOwns(ctx, batch, id)
			if err != nil {
				return err
			}
			if !owned {
				return invalid("目标项目 %s 的出站拦截规则与移交清单冲突", id)
			}
		}
	}
	return nil
}

// HandoverOwns distinguishes newly recovered projects from existing target data.
func (s *Service) HandoverOwns(ctx context.Context, batch, project string) (bool, error) {
	owner, err := s.Q.HandoverProjectBatch(ctx, project)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return owner == batch, err
}

func (s *Service) DiffHandoverItem(ctx context.Context, batch string, i *nagiv1.HandoverItem) error {
	i.Status, i.Action, i.Reason = "waiting", "", "等待项目恢复"
	if i.GetSource() == nil && i.GetKind() != "egress" {
		i.Status, i.Action, i.Reason = "unknown", "open", "没有可信的旧配置"
		return nil
	}
	id := i.GetProjectId()
	p, err := s.Q.GetProject(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	owned, err := s.HandoverOwns(ctx, batch, id)
	if err != nil {
		return err
	}
	if !owned {
		i.Status, i.Action, i.Reason = "conflict", "open", "目标项目不属于本次移交，不会覆盖"
	}
	switch i.GetKind() {
	case "project":
		i.Target = &nagiv1.HandoverValue{Summary: p.NetworkName}
		if owned {
			cur, err := s.settings(p)
			if err != nil {
				return err
			}
			old := i.GetProjectSettings()
			if p.Name == i.GetLabel() && p.NetworkName == i.GetSource().GetSummary() &&
				slices.Equal(cur.GetInternalPorts(), old.GetInternalPorts()) &&
				cur.GetSnapshotIntervalMinutes() == old.GetSnapshotIntervalMinutes() &&
				cur.GetSnapshotLimit() == old.GetSnapshotLimit() && cur.GetSnapshotBudgetMib() == old.GetSnapshotBudgetMib() &&
				proto.Equal(cur.GetSnapshotSchedule(), old.GetSnapshotSchedule()) {
				i.Status, i.Reason = "saved", "已恢复项目设置；运行状态待核对"
			} else {
				i.Status, i.Action, i.Reason = "manual", "open", "目标项目设置与旧值不同，请到项目设置核对"
			}
		}
		return nil
	case "egress":
		cur, err := s.settings(p)
		if err != nil {
			return err
		}
		e := cur.GetEgress()
		i.Target = &nagiv1.HandoverValue{Egress: &nagiv1.Egress{Mode: spec.EgressMode(e), Allow: e.GetAllow()}}
		if i.GetSource().GetEgress() == nil {
			i.Status, i.Action, i.Reason = "unknown", "open", "没有可信的旧出站策略；显示的仅是目标面板当前配置"
		} else if spec.EgressEqual(i.GetSource().GetEgress(), e) {
			i.Status, i.Action, i.Reason = "saved", "", "面板策略一致；不代表节点规则已生效"
		} else {
			i.Status, i.Action, i.Reason = "conflict", "open", "出站策略不同；请到项目设置核对，不会覆写目标"
		}
		return nil
	case "project_link":
		other := i.GetOtherProjectId()
		links, err := s.linkedMap(ctx)
		if err != nil {
			return err
		}
		if slices.Contains(links[id], other) {
			i.Status, i.Action, i.Reason = "saved", "", "项目连接已保存；等待两端连通验证"
			i.Target = &nagiv1.HandoverValue{Summary: "已连接"}
			return nil
		}
		i.Target = &nagiv1.HandoverValue{Summary: "未连接"}
		if !owned {
			return nil
		}
		if _, err := s.Q.GetProject(ctx, other); errors.Is(err, sql.ErrNoRows) {
			i.Reason = "等待另一端项目恢复"
			return nil
		} else if err != nil {
			return err
		}
		otherOwned, err := s.HandoverOwns(ctx, batch, other)
		if err != nil {
			return err
		}
		if otherOwned && id != other {
			ready, err := s.handoverDependenciesReady(ctx, batch, i.GetDependencyNodeIds())
			if err != nil {
				return err
			}
			if ready {
				i.Status, i.Action, i.Reason = "pending", "confirm", "两端属于本次移交，按旧面板清单恢复连接"
			} else {
				i.Reason = "等待关联节点通过批准且未受隔离限制"
			}
		} else {
			i.Status, i.Action, i.Reason = "conflict", "open", "另一端不属于本次移交，请在项目网络设置单独授权"
		}
		return nil
	}
	if !owned {
		return nil
	}
	c, err := s.Q.GetContainer(ctx, store.GetContainerParams{ProjectID: id, Name: i.GetContainer()})
	if errors.Is(err, sql.ErrNoRows) {
		i.Reason = "等待容器恢复"
		return nil
	}
	if err != nil {
		return err
	}
	ready, err := s.handoverDependenciesReady(ctx, batch, i.GetDependencyNodeIds())
	if err != nil {
		return err
	}
	if !ready {
		i.Reason = "等待依赖节点登记、批准且不再受隔离限制"
		return nil
	}
	i.Status, i.Action, i.Reason = "manual", "open", "请到容器详情单独核对并恢复"
	switch i.GetKind() {
	case "container":
		i.Target = &nagiv1.HandoverValue{Summary: c.NodeID}
		if c.NodeID == i.GetNodeId() {
			i.Status, i.Action, i.Reason = "saved", "", "容器记录已恢复；业务状态待核对"
		} else {
			i.Status, i.Reason = "conflict", "容器所在节点与旧记录不符"
		}
	case "backup":
		if slices.Contains(store.BackupNodes(c), i.GetNodeId()) {
			i.Target = &nagiv1.HandoverValue{Summary: i.GetNodeId()}
			i.Status, i.Reason = "saved", "备份关系已保存；目录、快照和同步结果需单独核对"
		}
	case "failover", "witness":
		if f := failoverOf(c); f != nil {
			value := strings.Join([]string{f.GetA().GetNodeId(), f.GetB().GetNodeId()}, " / ")
			if i.GetKind() == "witness" {
				value = f.GetWitness().GetNodeId()
				if f.GetWitnessIsPanel() {
					value = "面板见证"
				}
			}
			i.Target = &nagiv1.HandoverValue{Summary: value}
		}
	case "route":
		return s.diffHandoverRoute(ctx, c, i)
	}
	return nil
}

func (s *Service) handoverDependenciesReady(ctx context.Context, batch string, ids []string) (bool, error) {
	for _, id := range ids {
		n, err := s.Q.GetNode(ctx, id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (n.Revoked != 0 || n.Pending != 0) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		isolated, err := s.Q.HandoverNodeIsolated(ctx, id)
		if err != nil || isolated {
			return false, err
		}
		bound, m, err := s.nodeHandover(ctx, id)
		if err != nil || bound != batch {
			return false, err
		}
		if !slices.ContainsFunc(m.GetNodes(), func(expected *nagiv1.HandoverManifestNode) bool {
			return expected.GetId() == id && slices.Equal(expected.GetMeshKey(), n.MeshKey)
		}) {
			return false, nil
		}
	}
	return true, nil
}

func (s *Service) diffHandoverRoute(ctx context.Context, c store.Container, i *nagiv1.HandoverItem) error {
	if i.GetRoute().GetError() != "" {
		i.Reason = "旧面板的入口未启用，请在项目网络单独检查"
		return nil
	}
	r := spec.NormalizeRoute(i.GetRoute())
	if r == nil || r.GetName() == "" || r.GetContainer() != c.Name || r.GetName() != i.GetRouteName() {
		i.Status, i.Reason = "unknown", "没有完整的旧入口配置"
		return nil
	}
	r.Error = ""
	rows, err := s.Q.ListRoutes(ctx, c.ProjectID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Name != r.GetName() {
			continue
		}
		target := spec.NormalizeRoute(RouteProto(row))
		target.Error = ""
		i.Target = &nagiv1.HandoverValue{Summary: handoverRouteSummary(target)}
		if !proto.Equal(r, target) {
			i.Status, i.Reason = "conflict", "目标已有不同的端口映射，不会覆盖"
			return nil
		}
		if row.PendingConfirmation == 0 {
			i.Status, i.Action, i.Reason = "saved", "", "入口配置已保存；等待端口和业务验证"
			return nil
		}
		break
	}
	i.Status, i.Action, i.Reason = "pending", "confirm", "恢复旧面板清单中的入口；确认时重新检查占用和节点能力"
	return nil
}

func (s *Service) ConfirmHandoverNetwork(ctx context.Context, batch string, i *nagiv1.HandoverItem) error {
	cur := proto.CloneOf(i)
	cur.Target = nil
	if err := s.DiffHandoverItem(ctx, batch, cur); err != nil {
		return err
	}
	if cur.GetStatus() == "saved" {
		return nil
	}
	if cur.GetAction() != "confirm" || !proto.Equal(cur.GetTarget(), i.GetTarget()) {
		return invalid("目标配置已变化，请重新审阅")
	}
	switch i.GetKind() {
	case "project_link":
		_, err := s.connect(ctx, i.GetProjectId(), i.GetOtherProjectId(), batch)
		return err
	case "route":
		_, err := s.saveRoute(ctx, i.GetProjectId(), i.GetRoute(), batch)
		return err
	default:
		return invalid("此配置不能批量恢复")
	}
}

// CheckHandoverApproval rejects an already-existing project whose policy does
// not match the known old protection. It never modifies a pre-existing project.
func (s *Service) CheckHandoverApproval(ctx context.Context, nodeID string) error {
	batch, m, err := s.nodeHandover(ctx, nodeID)
	if err != nil || batch == "" {
		return err
	}
	for _, item := range m.GetItems() {
		if item.GetKind() != "egress" || !slices.Contains(item.GetDependencyNodeIds(), nodeID) {
			continue
		}
		old := item.GetSource().GetEgress()
		if old == nil {
			return invalid("旧出站限制未知，请先核对移交清单")
		}
		p, err := s.Q.GetProject(ctx, item.GetProjectId())
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		target, err := s.settings(p)
		if err != nil {
			return err
		}
		if spec.EgressMode(old) == spec.EgressBlock && !spec.EgressEqual(old, target.GetEgress()) {
			return invalid("目标项目 %s 的出站策略与旧拦截策略不一致，请到项目设置核对；未覆盖目标设置", p.Name)
		}
	}
	return nil
}
