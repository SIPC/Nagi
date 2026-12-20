package projects

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/SIPC/nagi/internal/pkg/i18n"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/nodes"
	"github.com/SIPC/nagi/internal/server/store"
)

type UpgradeReport struct {
	Conn   *nodes.Conn
	Report *nagiv1.ReportRequest
	At     time.Time
}

type UpgradeTopology struct {
	Order   []string
	Reports map[string]UpgradeReport
	// Groups 是共享同一可用性预算的节点。节点可以属于多个组，但不会把这些组传递合并。
	Groups []UpgradeGroup
	// Before 是计划内应先升级的副本节点，避免新源节点向旧副本发送不兼容的目录格式。
	Before map[string][]string
}

type UpgradeGroup struct {
	Nodes map[string]bool
	Ready bool
}

// UpgradeTopology 每轮重读面板上的拓扑和节点的实时报告。数据库或配置解析失败时不做部分调度。
func (s *Service) UpgradeTopology(ctx context.Context, ids []string) (UpgradeTopology, error) {
	rows, err := s.Q.ListAllContainers(ctx)
	if err != nil {
		return UpgradeTopology{}, err
	}
	routes, err := s.Q.ListAllRoutes(ctx)
	if err != nil {
		return UpgradeTopology{}, err
	}
	links, err := s.Q.ListProjectLinks(ctx)
	if err != nil {
		return UpgradeTopology{}, err
	}
	registered, err := s.Q.ListNodes(ctx)
	if err != nil {
		return UpgradeTopology{}, err
	}
	isolated, _, err := s.Q.IsolatedNodes(ctx)
	if err != nil {
		return UpgradeTopology{}, err
	}
	pool, err := s.Q.RelayPoolNodes(ctx)
	if err != nil {
		return UpgradeTopology{}, err
	}
	reports := map[string]UpgradeReport{}
	mesh := map[string]*nagiv1.MeshInfo{}
	now := time.Now()
	for _, n := range registered {
		if slices.Contains(isolated, n.ID) {
			delete(pool, n.ID)
			continue
		}
		if c, err := s.Nodes.Peek(n.ID); err == nil {
			report, m, at := c.UpgradeReport()
			if report.GetNode().GetVersion() != "" && now.Sub(at) <= 30*time.Second {
				reports[n.ID] = UpgradeReport{c, report, at}
				mesh[n.ID] = m
			}
		}
	}
	return upgradeTopology(ids, rows, routes, links, reports, mesh, pool, s.Nodes.WitnessRecord, now)
}

func upgradeTopology(ids []string, rows []store.Container, routes []store.Route, links []store.ProjectLink,
	reports map[string]UpgradeReport, mesh map[string]*nagiv1.MeshInfo, pool map[string]bool,
	witness func(string, string) ([]byte, uint64, bool), now time.Time) (UpgradeTopology, error) {
	t := UpgradeTopology{Order: orderUpgrades(ids, rows), Reports: reports, Before: map[string][]string{}}
	projects := map[string]UpgradeGroup{}
	group := func(project string) UpgradeGroup {
		if g, ok := projects[project]; ok {
			return g
		}
		return UpgradeGroup{Nodes: map[string]bool{}, Ready: true}
	}
	unknown := i18n.New("无法确认节点升级所需的项目依赖")
	for _, c := range rows {
		if c.NodeID == "" || c.ProjectID == "" {
			return UpgradeTopology{}, unknown
		}
		g := group(c.ProjectID)
		g.Nodes[c.NodeID] = true
		backups := store.BackupNodes(c)
		for _, id := range backups {
			if id == "" {
				return UpgradeTopology{}, unknown
			}
			g.Nodes[id] = true
			t.Before[c.NodeID] = append(t.Before[c.NodeID], id)
		}
		if len(c.PendingHa) != 0 || !upgradeContainerReady(c, backups, reports[c.NodeID].Report) {
			g.Ready = false
		}
		if len(c.Failover) != 0 {
			cfg := failoverOf(c)
			a, b, w := cfg.GetA().GetNodeId(), cfg.GetB().GetNodeId(), cfg.GetWitness().GetNodeId()
			if a == "" || b == "" || a == b || !isParticipant(cfg, c.NodeID) ||
				(!cfg.GetWitnessIsPanel() && (w == "" || w == a || w == b)) {
				return UpgradeTopology{}, unknown
			}
			spare := standbyOf(cfg, c.NodeID).GetNodeId()
			g.Nodes[a], g.Nodes[b] = true, true
			if !cfg.GetWitnessIsPanel() {
				g.Nodes[w] = true
			}
			t.Before[c.NodeID] = append(t.Before[c.NodeID], spare)
			g.Ready = g.Ready && upgradeLeaseReady(c, cfg, spare, reports, witness, now)
		}
		projects[c.ProjectID] = g
	}
	for _, route := range routes {
		if route.PendingConfirmation != 0 {
			continue // 尚未下发，不是正在使用的入口。
		}
		var entries []string
		if err := json.Unmarshal([]byte(route.EntryNodes), &entries); err != nil {
			return UpgradeTopology{}, unknown
		}
		g := group(route.ProjectID)
		for _, id := range entries {
			if id == "" {
				return UpgradeTopology{}, unknown
			}
			g.Nodes[id] = true
			info := reports[id].Report.GetNode()
			g.Ready = g.Ready && info.GetCrossNodeEntry() && !info.GetProxyDisabled()
		}
		projects[route.ProjectID] = g
	}
	// 两个相连的项目共享一条项目内网路径，不合并无直接链接的项目。
	for _, link := range links {
		a, b := group(link.A), group(link.B)
		members := maps.Clone(a.Nodes)
		maps.Copy(members, b.Nodes)
		t.Groups = append(t.Groups, UpgradeGroup{Nodes: members, Ready: a.Ready && b.Ready})
	}
	for _, g := range projects {
		t.Groups = append(t.Groups, g)
	}
	// 只将可能参与项目路径的中转加入对应组。中转池可在有直连时参与，不能用直连排除。
	physical := map[string]map[string]bool{}
	for id, m := range mesh {
		physical[id] = map[string]bool{}
		for _, d := range m.GetDirects() {
			physical[id][string(d.GetPublicKey())] = true
		}
	}
	direct := func(from, to string) bool {
		return mesh[to] != nil && physical[from][string(mesh[to].GetPublicKey())]
	}
	for i, g := range t.Groups {
		members := slices.Collect(maps.Keys(g.Nodes))
		if len(members) > 1 {
			missing := 0
			for _, id := range members {
				if mesh[id] == nil {
					missing++
					g.Ready = false
				}
			}
			for id, on := range pool {
				if on && (mesh[id] == nil || mesh[id].GetRelay()) {
					g.Nodes[id] = true
				}
			}
			for id, m := range mesh {
				if g.Nodes[id] || !m.GetRelay() {
					continue
				}
				var reachable []string
				for _, member := range members {
					if direct(id, member) || direct(member, id) {
						reachable = append(reachable, member)
					}
				}
				// 缺少一端上报时，不能用缺失的直连数据排除中转。
				if missing > 0 && missing+len(reachable) >= 2 {
					g.Nodes[id] = true
					continue
				}
				for j, member := range reachable {
					for _, other := range reachable[:j] {
						if !direct(member, other) || !direct(other, member) {
							g.Nodes[id] = true
							break
						}
					}
					if g.Nodes[id] {
						break
					}
				}
			}
		}
		for id := range g.Nodes {
			g.Ready = g.Ready && reports[id].Report != nil
		}
		t.Groups[i] = g
	}
	return t, nil
}

func upgradeContainerReady(c store.Container, backups []string, report *nagiv1.ReportRequest) bool {
	for _, st := range report.GetContainers() {
		if st.GetProjectId() != c.ProjectID || st.GetName() != c.Name {
			continue
		}
		if st.GetError() != "" {
			return false
		}
		for _, svc := range st.GetServices() {
			// A stopped service or a completed job may be intentional.
			if svc.GetHealth() == "unhealthy" || svc.GetHealth() == "starting" || svc.GetState() == "restarting" || svc.GetState() == "dead" {
				return false
			}
		}
		for _, id := range backups {
			b := st.GetBackup()
			for _, candidate := range st.GetBackups() {
				if candidate.GetTargetNodeId() == id {
					b = candidate
					break
				}
			}
			if b.GetTargetNodeId() != id || b.GetSyncing() || (b.GetLastError() != "" && !b.GetStopped()) {
				return false
			}
		}
		return true
	}
	return c.DeployedVersion == 0 && len(backups) == 0
}

func upgradeLeaseReady(c store.Container, cfg *nagiv1.FailoverConfig, spare string, reports map[string]UpgradeReport,
	witness func(string, string) ([]byte, uint64, bool), now time.Time) bool {
	status := func(id, role string) *nagiv1.FailoverStatus {
		for _, st := range reports[id].Report.GetFailovers() {
			if st.GetRole() == role && st.GetConfig().GetProjectId() == c.ProjectID && st.GetConfig().GetContainer() == c.Name {
				return st
			}
		}
		return nil
	}
	h := status(c.NodeID, "holder")
	b := status(spare, "standby")
	key := participantKey(cfg, c.NodeID)
	if len(key) == 0 || !bytes.Equal(h.GetHolderKey(), key) || h.GetLeaseRemainingMs() <= now.Sub(reports[c.NodeID].At).Milliseconds() ||
		h.GetFailingBack() || h.GetFailbackInMs() > 0 || h.GetLastError() != "" || b == nil || b.GetPendingConfirm() ||
		b.GetLastError() != "" || b.GetEpoch() != h.GetEpoch() || !bytes.Equal(b.GetHolderKey(), key) {
		return false
	}
	if cfg.GetWitnessIsPanel() {
		k, epoch, ok := witness(c.ProjectID, c.Name)
		return ok && epoch == h.GetEpoch() && bytes.Equal(k, key)
	}
	w := status(cfg.GetWitness().GetNodeId(), "witness")
	return w.GetEpoch() == h.GetEpoch() && bytes.Equal(w.GetHolderKey(), key)
}

func orderUpgrades(ids []string, rows []store.Container) []string {
	hosts, spares := map[string]bool{}, map[string]bool{}
	for _, c := range rows {
		hosts[c.NodeID] = true
		for _, id := range store.BackupNodes(c) {
			spares[id] = true
		}
		if cfg := failoverOf(c); cfg != nil {
			spares[standbyOf(cfg, c.NodeID).GetNodeId()] = true
		}
	}
	rank := func(id string) int {
		switch {
		case spares[id] && !hosts[id]:
			return 0
		case spares[id]:
			return 1
		case hosts[id]:
			return 2
		}
		return 3
	}
	out := append([]string(nil), ids...)
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i]) < rank(out[j]) })
	return out
}
