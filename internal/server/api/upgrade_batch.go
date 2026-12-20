package api

import (
	"context"
	"sort"
	"time"

	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/SIPC/nagi/internal/pkg/release"
	"github.com/SIPC/nagi/internal/server/nodes"
	"github.com/SIPC/nagi/internal/server/projects"
	"github.com/SIPC/nagi/internal/server/standby"
)

const maxNodeUpgrades = 4

type nodeRecovery struct {
	old   *nodes.Conn
	conn  *nodes.Conn
	first time.Time
}

// Require two reports separated by time from the new connection. Re-reading a
// cached report, even one with the target version, never releases a slot.
func (r *nodeRecovery) recovered(report projects.UpgradeReport, target string) bool {
	v := report.Report.GetNode().GetVersion()
	if report.Conn == nil || report.Conn == r.old || !release.IsVersion(v) || release.Older(v, target) {
		r.conn, r.first = nil, time.Time{}
		return false
	}
	if r.conn != report.Conn {
		r.conn, r.first = report.Conn, report.At
	}
	return report.At.Sub(r.first) >= 5*time.Second
}

// nextNodeUpgrades fills free slots in priority order, skipping a blocked node
// without blocking independent work. Keep observed conflicts for running and
// failed nodes even when their reports disappear or the topology changes.
func nextNodeUpgrades(t projects.UpgradeTopology, queued map[string]*updateState, done map[string]bool,
	reserved map[string]map[string]bool, slots int) []string {
	blocked := map[string]bool{}
	for id, peers := range reserved {
		blocked[id] = true
		for peer := range peers {
			blocked[peer] = true
		}
	}
	for _, g := range t.Groups {
		occupied := false
		for id := range g.Nodes {
			if peers := reserved[id]; peers != nil {
				occupied = true
				for peer := range g.Nodes {
					peers[peer] = true
				}
			}
		}
		if occupied || !g.Ready {
			for id := range g.Nodes {
				blocked[id] = true
			}
		}
	}
	if slots == 0 {
		return nil
	}
	var eligible []string
	conflicts := map[string]map[string]bool{}
	for _, id := range t.Order {
		if queued[id] == nil || blocked[id] || t.Reports[id].Report == nil {
			continue
		}
		waiting := false
		for _, predecessor := range t.Before[id] {
			ok, planned := done[predecessor]
			if !planned {
				// A channel filter must not put a newer source ahead of an older replica.
				v := t.Reports[predecessor].Report.GetNode().GetVersion()
				ok = release.IsVersion(v) && !release.Older(v, queued[id].Target)
			}
			if !ok {
				waiting = true
				break
			}
		}
		if !waiting {
			eligible = append(eligible, id)
			conflicts[id] = map[string]bool{}
		}
	}
	// Prefer nodes that block fewer other ready nodes so a shared relay does not
	// consume several otherwise independent lanes. Keep replica priority on ties.
	scores := map[string]int{}
	for _, g := range t.Groups {
		for id := range g.Nodes {
			peers := conflicts[id]
			if peers == nil {
				continue
			}
			for peer := range g.Nodes {
				if !peers[peer] && peer != id && conflicts[peer] != nil {
					scores[id]++
				}
				peers[peer] = true
			}
		}
	}
	sort.SliceStable(eligible, func(i, j int) bool { return scores[eligible[i]] < scores[eligible[j]] })
	var out []string
	for _, id := range eligible {
		if len(out) == slots {
			break
		}
		if blocked[id] {
			continue
		}
		for peer := range conflicts[id] {
			blocked[peer] = true
		}
		reserved[id] = conflicts[id]
		out = append(out, id)
	}
	return out
}

func (a *API) runNodeUpgrades(ctx context.Context, ids []string, queued map[string]*updateState) {
	type attempt struct {
		state      *updateState
		recovery   nodeRecovery
		oldStarted int64
		deadline   time.Time
	}
	type installResult struct {
		id  string
		err error
	}
	results := make(chan installResult, maxNodeUpgrades)
	active := map[string]*attempt{}
	reserved := map[string]map[string]bool{}
	done := map[string]bool{}
	for _, id := range ids {
		done[id] = false
	}
	noProgress := time.Now()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	defer a.withUpdates(ctx, func(*updateRecords) { a.updates.nodeBatch = false })
	for {
		check, cancel := context.WithTimeout(ctx, 5*time.Second)
		t, err := a.Projects.UpgradeTopology(check, ids)
		panelReady := err == nil && a.nodeUpgradePanelReady(check)
		cancel()
		now := time.Now()
		for id, u := range active {
			if u.deadline.IsZero() { // installing, including cancellation in flight
				continue
			}
			report := t.Reports[id]
			healthy := now.Before(u.deadline) && u.recovery.recovered(report, u.state.Target)
			for _, g := range t.Groups {
				healthy = healthy && (!g.Nodes[id] || g.Ready)
			}
			for peer := range reserved[id] {
				healthy = healthy && t.Reports[peer].Report != nil
			}
			node := report.Report.GetNode()
			rolledBack := report.Conn != nil && report.Conn != u.recovery.old && u.oldStarted > 0 &&
				node.GetStartedAt() > u.oldStarted && node.GetVersion() == u.state.From
			if !healthy && !rolledBack && now.Before(u.deadline) {
				continue
			}
			a.withUpdates(ctx, func(r *updateRecords) {
				if r.Nodes[id] == u.state {
					if healthy {
						delete(r.Nodes, id)
					} else if rolledBack {
						u.state.fail(i18n.Errorf("新版本没能在节点上正常运行，节点已自动回到 %s，请在节点上查看日志", node.GetVersion()), now)
					} else {
						u.state.fail(i18n.New("节点升级后 3 分钟内未确认恢复，请检查节点和项目依赖"), now)
					}
				}
			})
			if healthy {
				delete(reserved, id)
				done[id] = true
			}
			delete(active, id)
			noProgress = now
		}
		slots := 0
		if panelReady {
			slots = maxNodeUpgrades - len(active)
		}
		start := nextNodeUpgrades(t, queued, done, reserved, slots)
		a.withUpdates(ctx, func(r *updateRecords) {
			for id, n := range queued {
				if r.Nodes[id] != n { // canceled before admission
					delete(queued, id)
				}
			}
			for _, id := range start {
				n := queued[id]
				if n == nil { // canceled while computing admissions, no RPC was sent
					delete(reserved, id)
					continue
				}
				n.Phase, n.Changed = updateInstalling, now.Unix()
				report := t.Reports[id]
				active[id] = &attempt{state: n, recovery: nodeRecovery{old: report.Conn}, oldStarted: report.Report.GetNode().GetStartedAt()}
				delete(queued, id)
			}
			if len(active) == 0 && now.Sub(noProgress) >= updateRestartTimeout {
				for id, n := range queued {
					n.fail(i18n.New("未能确认升级依赖健康，已跳过节点升级"), now)
					delete(queued, id)
				}
			}
		})
		for _, id := range start {
			u := active[id]
			if u == nil {
				continue
			}
			checked := u.recovery.old
			go func() { results <- installResult{id, a.runNodeUpgrade(ctx, id, u.state, checked)} }()
		}
		if len(active) == 0 && len(queued) == 0 {
			return
		}
		select {
		case res := <-results:
			now := time.Now()
			noProgress = now
			if res.err != nil {
				delete(active, res.id) // keep the reservation; the RPC may have ended during replacement
			} else {
				active[res.id].deadline = now.Add(updateRestartTimeout)
			}
		case <-tick.C:
		}
	}
}

func (a *API) nodeUpgradePanelReady(ctx context.Context) bool {
	if a.Panel.Standby != nil {
		return false
	}
	if a.Panel.Primary == nil {
		return false
	}
	_, primary := standby.Term(ctx, a.Q)
	if primary == "" || primary != a.Panel.Fingerprint {
		return false
	}
	rows, err := a.Q.ListStandbyPanels(ctx)
	if err != nil {
		return false
	}
	for _, row := range rows {
		st := a.Panel.Primary.StatusOf(row.ID)
		if st.Connected && !st.LastSync.IsZero() {
			return true
		}
	}
	return len(rows) == 0
}
