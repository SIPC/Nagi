package api

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/SIPC/nagi/internal/pkg/invite"
	"github.com/SIPC/nagi/internal/pkg/mesh"
	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/auth"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *nodeService) ExportHandoverManifest(ctx context.Context, req *connect.Request[nagiv1.ExportHandoverManifestRequest]) (*connect.Response[nagiv1.HandoverManifest], error) {
	ids := req.Msg.GetNodeIds()
	if len(ids) == 0 || len(ids) > inviteMaxUses {
		return nil, connect.NewError(connect.CodeInvalidArgument, i18n.Errorf("请选择 1 到 %d 个要移交的节点", inviteMaxUses))
	}
	pids, err := s.handoverProjects(ctx, ids)
	if err != nil {
		return nil, err
	}
	m, err := s.handoverManifest(ctx, ids, pids)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(m), nil
}

func (s *nodeService) handoverManifest(ctx context.Context, ids, pids []string) (*nagiv1.HandoverManifest, error) {
	m := &nagiv1.HandoverManifest{Version: 1, SourcePanel: s.Panel.Fingerprint, CapturedAt: timestamppb.Now()}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		n, err := s.Q.GetNode(ctx, id)
		if err != nil {
			return nil, err
		}
		if n.Revoked != 0 || n.Pending != 0 {
			return nil, connect.NewError(connect.CodeFailedPrecondition, i18n.Errorf("节点 %s 尚未批准或已撤销", i18n.NodeRef(n.ID, n.Name)))
		}
		isolated, err := s.Q.HandoverNodeIsolated(ctx, id)
		if err != nil {
			return nil, err
		}
		m.Nodes = append(m.Nodes, &nagiv1.HandoverManifestNode{Id: id, Name: n.Name, MeshKey: n.MeshKey, Isolated: isolated})
	}
	items, err := s.Projects.HandoverItems(ctx, pids)
	if err != nil {
		return nil, err
	}
	m.Items = items
	policy, err := s.Nodes.AlertPolicy(ctx)
	if err != nil {
		return nil, err
	}
	m.Items = append(m.Items, &nagiv1.HandoverItem{Id: "alert_policy", Kind: "alert_policy", Label: "告警策略",
		AlertPolicy: policy, Source: &nagiv1.HandoverValue{Summary: "全局告警策略，不含渠道"}})
	overrides, err := s.Nodes.AlertOverrides(ctx)
	if err != nil {
		return nil, err
	}
	for _, o := range overrides {
		if seen[o.GetNodeId()] || slices.Contains(pids, o.GetProjectId()) {
			key := strings.Join([]string{o.GetScope(), o.GetNodeId(), o.GetProjectId(), o.GetContainer(), o.GetRoute()}, ":")
			m.Items = append(m.Items, &nagiv1.HandoverItem{Id: "alert:" + key, Kind: "alert_policy", Label: key,
				NodeId: o.GetNodeId(), ProjectId: o.GetProjectId(), Container: o.GetContainer(), RouteName: o.GetRoute(), AlertOverride: o,
				Source: &nagiv1.HandoverValue{Summary: key}})
		}
	}
	return m, nil
}

func cleanHandoverItems(m *nagiv1.HandoverManifest) {
	// Source rows cannot carry browser confirmation state or cached target values.
	for _, i := range m.GetItems() {
		i.Revision, i.Status, i.Action, i.Reason = "", "", "", ""
		i.Target, i.Effective = nil, nil
		if p := i.GetProjectSettings(); p != nil {
			p.SharedEnv, p.AlertRules = nil, nil
		}
	}
}

// The manifest has already been validated and cleaned on both panels. Node
// selection order, row enumeration, and export time don't change its meaning.
func handoverDigest(m *nagiv1.HandoverManifest) (string, error) {
	m = proto.CloneOf(m)
	m.CapturedAt = nil
	slices.SortFunc(m.Nodes, func(a, b *nagiv1.HandoverManifestNode) int { return strings.Compare(a.GetId(), b.GetId()) })
	slices.SortFunc(m.Items, func(a, b *nagiv1.HandoverItem) int { return strings.Compare(a.GetId(), b.GetId()) })
	raw, err := (proto.MarshalOptions{Deterministic: true}).Marshal(m)
	if err != nil {
		return "", err
	}
	return auth.HashToken(string(raw)), nil
}

// Bind the digest to the opaque token itself: stripping or changing it also
// invalidates the token at the destination. Normal invite tokens have no colon.
const handoverTokenPrefix = "handover-v1:"

func (s *nodeService) PrepareHandover(ctx context.Context, req *connect.Request[nagiv1.PrepareHandoverRequest]) (*connect.Response[nagiv1.PrepareHandoverResponse], error) {
	m := req.Msg.GetManifest()
	review := req.Msg.GetReviewOnly()
	if len(req.Msg.GetLegacyNodeIds()) > 500 || len(req.Msg.GetLegacyNodeIds()) != 0 && (!review || m != nil) {
		return nil, connect.NewError(connect.CodeInvalidArgument, i18n.New("历史节点名单只可单独用于历史对账，最多 500 个节点"))
	}
	if m == nil && review && len(req.Msg.GetLegacyNodeIds()) > 0 {
		m = &nagiv1.HandoverManifest{Version: 1}
		for _, id := range req.Msg.GetLegacyNodeIds() {
			n, err := s.Q.GetNode(ctx, id)
			if err != nil {
				return nil, err
			}
			m.Nodes = append(m.Nodes, &nagiv1.HandoverManifestNode{Id: id, Name: n.Name})
		}
		projects, err := s.Q.ListProjects(ctx)
		if err != nil {
			return nil, err
		}
		for _, p := range projects {
			related, err := s.Projects.RelatedNodes(ctx, p.ID)
			if err != nil {
				return nil, err
			}
			if slices.ContainsFunc(m.Nodes, func(n *nagiv1.HandoverManifestNode) bool { return related[n.GetId()] }) {
				m.Items = append(m.Items, &nagiv1.HandoverItem{Id: "egress:" + p.ID, ProjectId: p.ID, Kind: "egress", Label: p.Name})
			}
		}
	}
	if err := validateHandoverManifest(m, review, s.Panel.Fingerprint); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	cleanHandoverItems(m)
	raw, err := proto.Marshal(m)
	if err != nil {
		return nil, err
	}
	id, err := auth.RandomToken()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := &nagiv1.PrepareHandoverResponse{BatchId: id}
	var tokenHash string
	var expires int64
	if !review {
		token, err := auth.RandomToken()
		if err != nil {
			return nil, err
		}
		digest, err := handoverDigest(m)
		if err != nil {
			return nil, err
		}
		token = handoverTokenPrefix + digest + ":" + token
		tokenHash = auth.HashToken(token)
		out.ExpiresAt = timestamppb.New(now.Add(inviteTTL))
		expires = out.ExpiresAt.GetSeconds()
		out.Invite = invite.Encode(invite.Invite{Address: s.Panel.PublicHostPort(ctx), Fingerprint: s.Panel.Fingerprint, Token: token})
	}
	if err := s.Q.CreateHandoverBatch(ctx, store.HandoverBatch{ID: id, CreatedAt: now.Unix(), Manifest: raw}, tokenHash, expires); err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

func (s *nodeService) checkHandoverDigest(ctx context.Context, ids, pids []string, expected string) error {
	m, err := s.handoverManifest(ctx, ids, pids)
	if err != nil {
		return err
	}
	if len(ids) == len(m.GetNodes()) && validateHandoverManifest(m, false, "") == nil {
		cleanHandoverItems(m)
		digest, err := handoverDigest(m)
		if err != nil {
			return err
		}
		if digest == expected {
			return nil
		}
	}
	return connect.NewError(connect.CodeFailedPrecondition, i18n.New("移交清单与当前配置或所选节点不符，请重新导出清单并生成接入码"))
}

func validateHandoverManifest(m *nagiv1.HandoverManifest, review bool, self string) error {
	maxNodes := inviteMaxUses
	if review {
		maxNodes = 500
	}
	if len(m.GetNodes()) > maxNodes {
		return i18n.Errorf("该模式最多支持 %d 个节点", maxNodes)
	}
	if m.GetVersion() != 1 || len(m.GetNodes()) == 0 || len(m.GetItems()) > 4000 {
		return i18n.New("移交清单版本不受支持，或清单大小不符")
	}
	if !review && (m.GetSourcePanel() == "" || m.GetSourcePanel() == self || !m.GetCapturedAt().IsValid()) {
		return i18n.New("需要由另一个面板导出的移交清单")
	}
	nodes := map[string]bool{}
	for _, n := range m.GetNodes() {
		key, err := mesh.ParseKey(n.GetMeshKey())
		if n.GetId() == "" || nodes[n.GetId()] || !review && (err != nil || !mesh.ValidPublicKey(key)) {
			return i18n.New("移交清单含重复或无效的节点身份")
		}
		nodes[n.GetId()] = true
	}
	items := map[string]*nagiv1.HandoverItem{}
	for _, i := range m.GetItems() {
		if i.GetId() == "" || strings.HasPrefix(i.GetId(), "node:") || items[i.GetId()] != nil {
			return i18n.New("移交清单含重复或无效的配置项")
		}
		items[i.GetId()] = i
		if !review && slices.ContainsFunc(i.GetDependencyNodeIds(), func(id string) bool { return !nodes[id] }) {
			return i18n.New("移交清单缺少配置所需的节点身份")
		}
		if i.GetKind() == "egress" {
			if review && i.GetSource() == nil {
				continue
			}
			p, err := spec.CleanEgress(i.GetSource().GetEgress())
			if err != nil || p == nil || i.Id != "egress:"+i.GetProjectId() {
				return i18n.New("移交清单含无效的出站策略")
			}
			i.Source.Egress = p
		}
	}
	for _, i := range m.GetItems() {
		if review {
			break
		}
		pid := i.GetProjectId()
		e := items["egress:"+pid]
		switch i.GetKind() {
		case "project":
			if i.GetId() != "project:"+pid || len(pid) != 16 || e.GetSource().GetEgress() == nil || !slices.Equal(e.GetDependencyNodeIds(), i.GetDependencyNodeIds()) {
				return i18n.New("移交项目缺少匹配的出站策略")
			}
		case "container":
			if i.GetId() != "container:"+pid+":"+i.GetContainer() || !nodes[i.GetNodeId()] || !slices.Contains(e.GetDependencyNodeIds(), i.GetNodeId()) ||
				items["project:"+pid] == nil || spec.CheckContainerName(i.GetContainer()) != nil {
				return i18n.New("移交容器与项目、出站策略或节点身份不匹配")
			}
		case "route":
			r := i.GetRoute()
			c := items["container:"+pid+":"+i.GetContainer()]
			if r.GetContainer() != i.GetContainer() || r.GetName() != i.GetRouteName() || c == nil ||
				!slices.Contains(i.GetDependencyNodeIds(), c.GetNodeId()) ||
				slices.ContainsFunc(r.GetEntryNodes(), func(id string) bool { return !slices.Contains(i.GetDependencyNodeIds(), id) }) {
				return i18n.New("移交入口与容器或入口节点身份不匹配")
			}
		}
	}
	return nil
}

func (s *enrollService) handoverEnrollment(ctx context.Context, tokenHash, nodeID string, meshKey []byte) (string, *nagiv1.HandoverManifestNode, error) {
	b, err := s.Q.HandoverByToken(ctx, tokenHash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	m := &nagiv1.HandoverManifest{}
	if err := proto.Unmarshal(b.Manifest, m); err != nil {
		return "", nil, err
	}
	for _, expected := range m.GetNodes() {
		if expected.GetId() == nodeID && bytes.Equal(expected.GetMeshKey(), meshKey) {
			return b.ID, expected, nil
		}
	}
	return "", nil, connect.NewError(connect.CodePermissionDenied, i18n.New("节点身份与该批次移交清单不匹配"))
}

func (s *enrollService) stageHandoverEnrollment(ctx context.Context, batch string, expected *nagiv1.HandoverManifestNode, now int64) error {
	s.enrollNames.Lock()
	defer s.enrollNames.Unlock()
	id := expected.GetId()
	n, err := s.Q.GetNode(ctx, id)
	if err == nil {
		b, err := s.Q.HandoverByNode(ctx, id)
		if err == nil && b.ID == batch && n.Revoked == 0 && bytes.Equal(n.MeshKey, expected.GetMeshKey()) {
			return nil
		}
		return connect.NewError(connect.CodeAlreadyExists, i18n.New("目标面板已有该节点；不会覆盖登记或隔离状态"))
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	rows, err := s.Q.ListNodes(ctx)
	if err != nil {
		return err
	}
	names := make(nodeNames, len(rows))
	for _, row := range rows {
		names.add(row.Name)
	}
	name := enrollName(expected.GetName(), id, names.taken)
	if err := s.Q.StageHandoverNode(ctx, batch, store.CreateNodeParams{ID: id, Name: name, CreatedAt: now, MeshKey: expected.GetMeshKey()}, expected.GetIsolated()); err != nil {
		return err
	}
	if expected.GetIsolated() {
		s.Nodes.ReloadIsolation(ctx)
	}
	return nil
}

func (s *nodeService) ListHandoverBatches(ctx context.Context, _ *connect.Request[nagiv1.ListHandoverBatchesRequest]) (*connect.Response[nagiv1.ListHandoverBatchesResponse], error) {
	rows, err := s.Q.ListHandoverBatches(ctx)
	if err != nil {
		return nil, err
	}
	out := &nagiv1.ListHandoverBatchesResponse{}
	for _, row := range rows {
		b, _, err := s.handoverBatch(ctx, row)
		if err != nil {
			return nil, err
		}
		out.Batches = append(out.Batches, b)
	}
	return connect.NewResponse(out), nil
}

func (s *nodeService) handoverBatch(ctx context.Context, row store.HandoverBatch) (*nagiv1.HandoverBatch, *nagiv1.HandoverManifest, error) {
	manifest := &nagiv1.HandoverManifest{}
	if err := proto.Unmarshal(row.Manifest, manifest); err != nil {
		return nil, nil, err
	}
	active, err := s.Q.HandoverHasInvite(ctx, row.ID)
	if err != nil {
		return nil, nil, err
	}
	return &nagiv1.HandoverBatch{Id: row.ID, SourcePanel: manifest.GetSourcePanel(), CreatedAt: timestamppb.New(time.Unix(row.CreatedAt, 0)), ReviewOnly: !active}, manifest, nil
}

func (s *nodeService) GetHandoverBatch(ctx context.Context, req *connect.Request[nagiv1.GetHandoverBatchRequest]) (*connect.Response[nagiv1.GetHandoverBatchResponse], error) {
	b, err := s.loadHandoverBatch(ctx, req.Msg.GetBatchId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&nagiv1.GetHandoverBatchResponse{Batch: b}), nil
}

func (s *nodeService) loadHandoverBatch(ctx context.Context, id string) (*nagiv1.HandoverBatch, error) {
	row, err := s.Q.GetHandoverBatch(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, connect.NewError(connect.CodeNotFound, i18n.New("移交批次不存在"))
	}
	if err != nil {
		return nil, err
	}
	b, manifest, err := s.handoverBatch(ctx, row)
	if err != nil {
		return nil, err
	}
	for _, n := range manifest.GetNodes() {
		i, err := s.diffHandoverNode(ctx, b, n)
		if err != nil {
			return nil, err
		}
		b.Items = append(b.Items, i)
	}
	for _, i := range manifest.GetItems() {
		if err := s.diffHandoverItem(ctx, b, i); err != nil {
			return nil, err
		}
		b.Items = append(b.Items, i)
	}
	for _, i := range b.Items {
		if b.ReviewOnly && i.GetAction() == "confirm" {
			i.Action = "open"
			i.Status, i.Reason = "manual", "历史批次只对账；请到原设置单独核对"
		}
		raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(i)
		if err != nil {
			return nil, err
		}
		i.Revision = auth.HashToken(string(raw))
	}
	return b, nil
}

func (s *nodeService) diffHandoverNode(ctx context.Context, b *nagiv1.HandoverBatch, expected *nagiv1.HandoverManifestNode) (*nagiv1.HandoverItem, error) {
	id := expected.GetId()
	i := &nagiv1.HandoverItem{Id: "node:" + id, Kind: "node", Label: expected.GetName(), NodeId: id, Status: "waiting", Reason: "等待节点加入"}
	if len(expected.GetMeshKey()) != 0 {
		i.Source = &nagiv1.HandoverValue{Summary: expected.GetName(), Isolated: proto.Bool(expected.GetIsolated())}
	}
	n, err := s.Q.GetNode(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return i, nil
	}
	if err != nil {
		return nil, err
	}
	isolated, err := s.Q.HandoverNodeIsolated(ctx, id)
	if err != nil {
		return nil, err
	}
	i.Target = &nagiv1.HandoverValue{Summary: n.Name, Isolated: proto.Bool(isolated)}
	if i.Source == nil {
		i.Status, i.Reason, i.Action = "unknown", "没有可信旧节点记录；核对节点详情和旧审计", "open"
		return i, nil
	}
	bound, err := s.Q.HandoverByNode(ctx, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	switch {
	case n.Revoked != 0 || bound.ID != b.GetId() || !bytes.Equal(n.MeshKey, expected.GetMeshKey()):
		i.Status, i.Reason, i.Action = "conflict", "节点身份、状态或批次与目标登记冲突；先到节点详情核对，不会替换现有登记", "open"
	case isolated || expected.GetIsolated() && n.Pending != 0:
		i.Status, i.Reason, i.Action = "manual", "旧面板或目标要求隔离；仅允许在节点详情独立授权", "open"
	case n.Pending == 0:
		i.Status, i.Reason = "saved", "目标已批准，等待业务验证"
	default:
		i.Status, i.Reason, i.Action = "pending", "目标已登记，待批准", "confirm"
		if err := s.Projects.CheckHandoverApproval(ctx, id); err != nil {
			i.Status, i.Action, i.Reason = "conflict", "open", errorText(i18n.Zh, err) // 发给浏览器时再翻译，Revision 不随语言变
		}
	}
	return i, nil
}

func (s *nodeService) ConfirmHandoverItems(ctx context.Context, req *connect.Request[nagiv1.ConfirmHandoverItemsRequest]) (*connect.Response[nagiv1.ConfirmHandoverItemsResponse], error) {
	refs := req.Msg.GetItems()
	if len(refs) == 0 || len(refs) > 50 {
		return nil, connect.NewError(connect.CodeInvalidArgument, i18n.New("每次确认 1 到 50 项"))
	}
	s.handoverMu.Lock()
	defer s.handoverMu.Unlock()
	b, err := s.loadHandoverBatch(ctx, req.Msg.GetBatchId())
	if err != nil {
		return nil, err
	}
	if b.GetReviewOnly() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, i18n.New("历史批次只能对账"))
	}
	out := &nagiv1.ConfirmHandoverItemsResponse{}
	for _, ref := range refs {
		r := &nagiv1.HandoverItemResult{ItemId: ref.GetItemId()}
		out.Results = append(out.Results, r)
		idx := slices.IndexFunc(b.GetItems(), func(i *nagiv1.HandoverItem) bool { return i.GetId() == ref.GetItemId() })
		if idx < 0 {
			r.Outcome, r.Error = "blocked", i18n.Text(i18n.FromContext(ctx), "移交项不存在")
			continue
		}
		i := b.Items[idx]
		if i.GetStatus() == "saved" && (i.Kind == "node" || i.Kind == "project_link" || i.Kind == "route" || i.Kind == "alert_policy") {
			r.Outcome = "unchanged"
			continue
		}
		if i.GetRevision() != ref.GetRevision() {
			r.Outcome, r.Error = "stale", i18n.Text(i18n.FromContext(ctx), "移交项已变化，请刷新后重试")
			continue
		}
		if i.GetAction() != "confirm" {
			r.Outcome, r.Error = "blocked", i.GetReason()
			continue
		}
		if err := s.confirmHandoverItem(ctx, b.GetId(), i); err != nil {
			r.Outcome, r.Error = "failed", errorText(i18n.FromContext(ctx), err)
		} else {
			r.Outcome = "confirmed"
			i.Status, i.Action = "saved", ""
		}
	}
	out.Batch, err = s.loadHandoverBatch(ctx, b.GetId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

func (s *nodeService) confirmHandoverItem(ctx context.Context, batch string, item *nagiv1.HandoverItem) error {
	switch item.GetKind() {
	case "node":
		if s.Nodes.Isolated(ctx, item.GetNodeId()) {
			return i18n.New("节点已隔离，不能批量批准")
		}
		if err := s.Projects.CheckHandoverApproval(ctx, item.GetNodeId()); err != nil {
			return err
		}
		return s.Nodes.Approve(ctx, item.GetNodeId())
	case "project_link", "route":
		return s.Projects.ConfirmHandoverNetwork(ctx, batch, item)
	case "alert_policy":
		return s.confirmHandoverAlert(ctx, item)
	default:
		return i18n.New("此移交项不能批量确认")
	}
}

func (s *nodeService) diffHandoverItem(ctx context.Context, b *nagiv1.HandoverBatch, item *nagiv1.HandoverItem) error {
	if item.GetKind() == "alert_policy" {
		return s.diffHandoverAlert(ctx, b.GetId(), item)
	}
	return s.Projects.DiffHandoverItem(ctx, b.GetId(), item)
}

func (s *nodeService) diffHandoverAlert(ctx context.Context, batch string, item *nagiv1.HandoverItem) error {
	item.Status, item.Action, item.Reason = "manual", "open", "请到设置 → 告警核对策略及通知渠道"
	o := item.GetAlertOverride()
	if o == nil {
		cur, err := s.Nodes.AlertPolicy(ctx)
		if err != nil {
			return err
		}
		item.Target = &nagiv1.HandoverValue{Summary: "目标面板告警策略"}
		if sameHandoverPolicy(cur, item.GetAlertPolicy()) {
			item.Status, item.Action, item.Reason = "saved", "", "目标策略一致；通知渠道需独立配置并试送"
		}
		return nil
	}
	if o.GetNodeId() != "" {
		b, err := s.Q.HandoverByNode(ctx, o.GetNodeId())
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if b.ID != batch {
			return nil
		}
	} else {
		owned, err := s.Projects.HandoverOwns(ctx, batch, o.GetProjectId())
		if err != nil || !owned {
			return err
		}
	}
	if o.GetContainer() != "" {
		if _, err := s.Q.GetContainer(ctx, store.GetContainerParams{ProjectID: o.GetProjectId(), Name: o.GetContainer()}); errors.Is(err, sql.ErrNoRows) {
			item.Status, item.Action, item.Reason = "waiting", "", "等待容器恢复"
			return nil
		} else if err != nil {
			return err
		}
	}
	if o.GetRoute() != "" {
		rows, err := s.Q.ListRoutes(ctx, o.GetProjectId())
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(rows, func(r store.Route) bool {
			return r.Name == o.GetRoute() && (o.GetContainer() == "" || r.Container == o.GetContainer())
		}) {
			item.Status, item.Action, item.Reason = "waiting", "", "等待映射恢复"
			return nil
		}
	}
	current, err := s.Nodes.AlertOverrides(ctx)
	if err != nil {
		return err
	}
	for _, a := range current {
		if a.GetScope() == o.GetScope() && a.GetNodeId() == o.GetNodeId() && a.GetProjectId() == o.GetProjectId() && a.GetContainer() == o.GetContainer() && a.GetRoute() == o.GetRoute() {
			copy := proto.CloneOf(o)
			copy.Revision = a.GetRevision()
			if proto.Equal(a, copy) {
				item.Status, item.Action, item.Reason = "saved", "", "目标规则覆盖一致，等待生效核对"
			} else {
				item.Status, item.Action, item.Reason = "conflict", "open", "目标已有不同告警覆盖；请在告警设置合并，不会覆盖"
			}
			return nil
		}
	}
	item.Status, item.Action, item.Reason = "pending", "confirm", "恢复旧规则覆盖，不修改通知渠道或全局策略"
	return nil
}

func sameHandoverPolicy(a, b *nagiv1.AlertPolicy) bool {
	if a == nil || b == nil {
		return a == b
	}
	c := proto.CloneOf(b)
	c.Revision = a.GetRevision()
	return proto.Equal(a, c)
}

func (s *nodeService) confirmHandoverAlert(ctx context.Context, item *nagiv1.HandoverItem) error {
	o := item.GetAlertOverride()
	if o == nil {
		return i18n.New("全局告警策略需要独立核对")
	}
	copy := proto.CloneOf(o)
	copy.Revision = 0
	_, err := s.Nodes.SetAlertOverride(ctx, copy, 0)
	if err == nil {
		s.Projects.PushAlertRules(context.WithoutCancel(ctx), o.GetProjectId())
	}
	return err
}
