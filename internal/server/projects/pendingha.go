package projects

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path"
	"slices"
	"time"

	"github.com/SIPC/nagi/internal/pkg/spec"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/protobuf/proto"
)

// 从节点缓存拼回的顶替设置和备份节点（见 docs/panel.md#项目数据）：先记成待确认，管理员确认后才生效。
// 它们会让另一个节点登记接收这个容器的副本、在顶替时以缓存里的配置运行它；只凭一个节点的缓存就生效的话，
// 被攻破的节点可以伪造一个带特权 compose 和顶替设置的项目，借顶替在别的节点上以 root 运行它。
// 容器本身照常拼回：它只运行在上报的节点上，不会影响别的节点。

// pendingHAOf 返回容器待确认的设置，没有时为 nil。
func pendingHAOf(c store.Container) *nagiv1.PendingHA {
	if len(c.PendingHa) == 0 {
		return nil
	}
	p := &nagiv1.PendingHA{}
	if proto.Unmarshal(c.PendingHa, p) != nil {
		return nil
	}
	return p
}

// pendingBackups 返回待确认的备份节点（旧版本的面板只记了一个）。
func pendingBackups(p *nagiv1.PendingHA) []string {
	if len(p.GetBackupNodeIds()) > 0 {
		return p.GetBackupNodeIds()
	}
	if id := p.GetBackupNodeId(); id != "" {
		return []string{id}
	}
	return nil
}

// pendingReplicaDir 只认目标节点现有的登记，不猜测磁盘目录。旧节点没有上报路径时仍是未知。
func pendingReplicaDir(list *nagiv1.ListReplicasResponse, projectID, name, sourceID string, pending *nagiv1.PendingHA) (string, bool) {
	for _, r := range list.GetReplicas() {
		source := r.GetSourceNodeId()
		if r.GetProjectId() != projectID || r.GetContainer() != name || source == "" || (source != sourceID && !isParticipant(pending.GetFailover(), source)) {
			continue
		}
		root, err := cleanReplicaDir(r.GetDir())
		if err != nil || root == "" || path.Base(root) != projectID+"-"+name {
			return "", false
		}
		if r.GetCustomDir() {
			return path.Dir(root), true
		}
		return "", true
	}
	return "", false
}

// FillPendingReplicaDirs 为旧的待确认记录补上在线备份节点能核实的位置，仅用于显示，确认时重新核对。
func (s *Service) FillPendingReplicaDirs(ctx context.Context, project *nagiv1.Project, allowedNode func(string) bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	lists := map[string]*nagiv1.ListReplicasResponse{}
	for _, c := range project.GetContainers() {
		p := c.GetPendingHa()
		for _, id := range pendingBackups(p) {
			if _, known := p.GetBackupReplicaDirs()[id]; known || !allowedNode(id) {
				continue
			}
			list, checked := lists[id]
			if !checked {
				if conn, err := s.Nodes.Get(id); err == nil {
					list, _ = conn.Agent.ListReplicas(ctx, &nagiv1.ListReplicasRequest{})
				}
				lists[id] = list
			}
			if dir, ok := pendingReplicaDir(list, project.GetId(), c.GetName(), c.GetNodeId(), p); ok {
				if p.BackupReplicaDirs == nil {
					p.BackupReplicaDirs = map[string]string{}
				}
				p.BackupReplicaDirs[id] = dir
			}
		}
	}
}

// rebuiltHA 从节点缓存里取出可以待确认的设置：备份节点和顶替设置里的节点都要是面板上登记过的，
// 顶替的一方必须是上报的节点，两方的公钥要和登记的一致。对不上的直接丢掉。都没有时返回 nil。
func (s *Service) rebuiltHA(ctx context.Context, nodeID string, sp *nagiv1.ContainerSpec, fo *nagiv1.FailoverStatus) *nagiv1.PendingHA {
	p := &nagiv1.PendingHA{BackupReplicaDirs: map[string]string{}}
	targets := sp.GetBackups()
	if len(targets) == 0 && sp.GetBackup() != nil {
		targets = []*nagiv1.BackupTarget{sp.GetBackup()}
	}
	for _, t := range targets {
		if t.GetNodeId() == nodeID || slices.Contains(p.BackupNodeIds, t.GetNodeId()) {
			continue
		}
		if n, err := s.Q.GetNode(ctx, t.GetNodeId()); err == nil {
			p.BackupNodeIds = append(p.BackupNodeIds, t.GetNodeId())
			if t.ReplicaDir != nil && len(n.MeshKey) > 0 && bytes.Equal(n.MeshKey, t.GetKey()) {
				if dir, err := cleanReplicaDir(t.GetReplicaDir()); err == nil {
					p.BackupReplicaDirs[n.ID] = dir
				}
			}
		}
	}
	if len(p.BackupNodeIds) > 0 {
		p.BackupNodeId = p.BackupNodeIds[0]
	}
	if cfg := fo.GetConfig(); cfg != nil && s.failoverMatches(ctx, nodeID, cfg) {
		p.Failover, p.FailoverEpoch = cfg, fo.GetEpoch()
	}
	if len(p.GetBackupNodeIds()) == 0 && p.GetFailover() == nil {
		return nil
	}
	p.Privileged, _ = spec.PrivilegeReasons(sp.GetConfig(), sp.GetName())
	return p
}

// failoverMatches 核对顶替设置：A、B 是两个不同的、登记过的节点，其中一个是 nodeID，公钥和登记的 mesh 公钥一致。
func (s *Service) failoverMatches(ctx context.Context, nodeID string, cfg *nagiv1.FailoverConfig) bool {
	a, b := cfg.GetA(), cfg.GetB()
	if a.GetNodeId() == "" || a.GetNodeId() == b.GetNodeId() || (a.GetNodeId() != nodeID && b.GetNodeId() != nodeID) {
		return false
	}
	for _, p := range []*nagiv1.FailoverParticipant{a, b} {
		n, err := s.Q.GetNode(ctx, p.GetNodeId())
		if err != nil || len(n.MeshKey) == 0 || !bytes.Equal(n.MeshKey, p.GetKey()) {
			return false
		}
	}
	return true
}

// keepUnsetFailover 判断面板上没有顶替设置的容器，节点上的顶替设置要不要先留着（不让节点删掉）：
//   - 项目刚从节点缓存拼回时，容器可能还没从持有者那里拼回顶替设置（例如先从热备拼回的）；
//   - 拼回的顶替设置在等管理员确认：节点上的那份要留到确认，确认后照常运行；放弃以后才删。
func (s *Service) keepUnsetFailover(ctx context.Context, c store.Container) bool {
	if pendingHAOf(c).GetFailover() != nil {
		return true
	}
	p, err := s.project(ctx, c.ProjectID)
	return err == nil && recentlyRebuilt(p)
}

// ConfirmPendingHA 确认（或放弃）从节点缓存拼回的设置。缺少位置的旧缓存不能默认恢复。
func (s *Service) ConfirmPendingHA(ctx context.Context, projectID, name string, discard bool, overrides map[string]string, check func(string, bool) error) error {
	l := s.lock(projectID)
	l.Lock()
	defer l.Unlock()
	c, err := s.container(ctx, projectID, name)
	if err != nil {
		return err
	}
	p := pendingHAOf(c)
	if p == nil {
		return invalid("容器 %s 没有待确认的顶替或备份设置", name)
	}
	if discard {
		return s.Q.SetContainerPendingHA(ctx, store.SetContainerPendingHAParams{ProjectID: projectID, Name: name})
	}
	if len(c.Failover) > 0 || c.BackupNodeID != "" {
		return invalid("容器 %s 已经设置了顶替或备份节点，请先放弃待确认的设置", name)
	}
	f := p.GetFailover()
	if f != nil {
		if !s.failoverMatches(ctx, c.NodeID, f) {
			return invalid("顶替设置里的节点和面板上登记的不一致，不能恢复，请放弃后重新设置")
		}
		if c.Failover, err = proto.Marshal(f); err != nil {
			return err
		}
	}
	backups := pendingBackups(p)
	if batch, err := s.Q.HandoverProjectBatch(ctx, projectID); err == nil {
		ids := slices.Clone(backups)
		for _, part := range []*nagiv1.FailoverParticipant{f.GetA(), f.GetB(), f.GetWitness()} {
			if part.GetNodeId() != "" {
				ids = append(ids, part.GetNodeId())
			}
		}
		ready, err := s.handoverDependenciesReady(ctx, batch, ids)
		if err != nil {
			return err
		}
		if !ready {
			return invalid("备份、顶替或见证节点尚未获准、已隔离或身份不符")
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	for id := range overrides {
		if !slices.Contains(backups, id) {
			return invalid("只能为待确认的备份节点填写副本位置")
		}
	}
	dirs := make(map[string]string, len(backups))
	for _, id := range backups {
		if id == c.NodeID || f != nil && isParticipant(f, id) {
			return invalid("备份节点不能是容器所在的节点或顶替节点")
		}
		if _, err := s.Q.GetNode(ctx, id); err != nil {
			return invalid("备份节点已被移除，请放弃后重新设置")
		}
		dir, ok := overrides[id]
		if !ok {
			dir, ok = p.GetBackupReplicaDirs()[id]
		}
		if !ok && s.Nodes != nil {
			if check != nil {
				if err := check(id, false); err != nil {
					return err
				}
			}
			if conn, err := s.Nodes.Get(id); err == nil {
				probe, cancel := context.WithTimeout(ctx, 2*time.Second)
				list, _ := conn.Agent.ListReplicas(probe, &nagiv1.ListReplicasRequest{})
				cancel()
				dir, ok = pendingReplicaDir(list, projectID, name, c.NodeID, p)
			}
		}
		if !ok {
			return invalid("备份节点 %s 的原副本位置未知，请填写位置或明确选择默认目录", s.NodeRef(ctx, id))
		}
		if dir, err = cleanReplicaDir(dir); err != nil {
			return err
		}
		if check != nil {
			if err := check(id, dir != ""); err != nil {
				return err
			}
		}
		dirs[id] = dir
	}
	if len(backups) > 0 {
		project, err := s.project(ctx, projectID)
		if err != nil {
			return err
		}
		if err := s.checkBackupNodes(ctx, c, f, backups); err != nil {
			return err
		}
		for _, id := range backups {
			conn, _, err := s.targetNode(ctx, id)
			if err != nil {
				return err
			}
			if err := s.registerBackupInPlace(ctx, conn, project, c, dirs[id]); err != nil {
				return invalid("备份节点 %s 未能登记副本：%s", s.NodeRef(ctx, id), nodeMessage(err))
			}
		}
	}
	if err := s.Q.ConfirmRestoredHA(ctx, c, c.Failover, int64(p.GetFailoverEpoch()), backups, dirs); err != nil {
		return err
	}
	if f != nil {
		defer s.adoptWitness(c, f)
	}
	_ = s.push(context.WithoutCancel(ctx), projectID, name)
	s.refreshLinks()
	return nil
}
