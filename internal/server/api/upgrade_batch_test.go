package api

import (
	"slices"
	"testing"
	"time"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/nodes"
	"github.com/SIPC/nagi/internal/server/projects"
)

func TestBatchUpgradeRollingParallelism(t *testing.T) {
	topology := projects.UpgradeTopology{
		Order:   []string{"host", "backup", "entry", "slow", "fast", "other", "later", "last"},
		Before:  map[string][]string{"host": {"backup"}, "later": {"fast"}, "last": {"other"}},
		Reports: map[string]projects.UpgradeReport{},
		Groups: []projects.UpgradeGroup{
			{Nodes: map[string]bool{"host": true, "backup": true, "entry": true}, Ready: true},
			{Nodes: map[string]bool{"fast": true, "later": true}, Ready: true},
		},
	}
	queued, done := map[string]*updateState{}, map[string]bool{}
	for _, id := range topology.Order {
		queued[id], done[id] = &updateState{}, false
		topology.Reports[id] = projects.UpgradeReport{Report: &nagiv1.ReportRequest{}}
	}
	reserved := map[string]map[string]bool{}
	admit := func(slots int, want ...string) {
		t.Helper()
		got := nextNodeUpgrades(topology, queued, done, reserved, slots)
		if !slices.Equal(got, want) {
			t.Fatalf("admitted %v, want %v", got, want)
		}
		for _, id := range got {
			delete(queued, id)
		}
	}
	admit(maxNodeUpgrades, "slow", "fast", "other", "backup")
	t.Log("同一拓扑的首轮并行度：旧调度 1，新调度 4；host 和 entry 未与 backup 重叠")
	delete(reserved, "fast") // faster lane recovers first
	done["fast"] = true
	admit(1, "later") // no barrier on slow or backup
	delete(reserved, "other")
	done["other"] = true
	groups := topology.Groups
	topology.Groups = nil // relay/dependency data can change after a failure
	admit(1, "last")      // failed backup still reserves host and entry
	admit(1)
	delete(reserved, "backup")
	done["backup"] = true
	topology.Groups = groups
	admit(1, "host")
}

func TestBatchUpgradeFillsIndependentLanesBeforeSharedRelay(t *testing.T) {
	topology := projects.UpgradeTopology{
		Order: []string{"relay", "a", "b"},
		Groups: []projects.UpgradeGroup{
			{Nodes: map[string]bool{"relay": true, "a": true}, Ready: true},
			{Nodes: map[string]bool{"relay": true, "b": true}, Ready: true},
		},
		Reports: map[string]projects.UpgradeReport{},
	}
	queued := map[string]*updateState{}
	for _, id := range topology.Order {
		queued[id] = &updateState{}
		topology.Reports[id] = projects.UpgradeReport{Report: &nagiv1.ReportRequest{}}
	}
	got := nextNodeUpgrades(topology, queued, nil, map[string]map[string]bool{}, maxNodeUpgrades)
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("shared relay shouldn't serialize independent work; got %v", got)
	}
}

func TestBatchUpgradeWaitsForHealthAndNewReports(t *testing.T) {
	old, newConn := &nodes.Conn{NodeID: "n"}, &nodes.Conn{NodeID: "n"}
	now := time.Now()
	r := nodeRecovery{old: old}
	report := projects.UpgradeReport{Conn: old, At: now, Report: &nagiv1.ReportRequest{Node: &nagiv1.NodeInfo{Version: "v1.2.0"}}}
	if r.recovered(report, "v1.2.0") {
		t.Fatal("old connection cannot confirm recovery")
	}
	report.Conn = newConn
	if r.recovered(report, "v1.2.0") || r.recovered(report, "v1.2.0") {
		t.Fatal("one report cannot confirm recovery")
	}
	report.At = now.Add(4 * time.Second)
	if r.recovered(report, "v1.2.0") {
		t.Fatal("node has not stabilized yet")
	}
	report.At = now.Add(5 * time.Second)
	if !r.recovered(report, "v1.2.0") {
		t.Fatal("second fresh report should confirm recovery")
	}
	report.Report.Node.Version = "dev"
	if r.recovered(report, "v1.2.0") {
		t.Fatal("an incomparable version cannot confirm recovery")
	}
	group := projects.UpgradeGroup{Nodes: map[string]bool{"n": true, "offline-witness": true}}
	topology := projects.UpgradeTopology{
		Order: []string{"n", "independent"}, Groups: []projects.UpgradeGroup{group},
		Reports: map[string]projects.UpgradeReport{"n": report, "independent": {Report: &nagiv1.ReportRequest{}}},
	}
	queued := map[string]*updateState{"n": {}, "independent": {}}
	reserved := map[string]map[string]bool{}
	if got := nextNodeUpgrades(topology, queued, nil, reserved, 4); !slices.Equal(got, []string{"independent"}) {
		t.Fatalf("dependency degraded: admitted %v, want [independent]", got)
	}
	topology.Groups[0].Ready = true
	if got := nextNodeUpgrades(topology, queued, nil, reserved, 4); !slices.Equal(got, []string{"n"}) {
		t.Fatalf("dependency recovered: admitted %v, want [n]", got)
	}
}

func TestBatchUpgradeRespectsUnselectedReplicaVersion(t *testing.T) {
	topology := projects.UpgradeTopology{
		Order: []string{"source"}, Before: map[string][]string{"source": {"replica"}},
		Reports: map[string]projects.UpgradeReport{
			"source":  {Report: &nagiv1.ReportRequest{}},
			"replica": {Report: &nagiv1.ReportRequest{Node: &nagiv1.NodeInfo{Version: "v1.1.0"}}},
		},
	}
	queued := map[string]*updateState{"source": {Target: "v1.2.0"}}
	reserved := map[string]map[string]bool{}
	if got := nextNodeUpgrades(topology, queued, nil, reserved, 1); len(got) != 0 {
		t.Fatalf("older unselected replica should block its source, got %v", got)
	}
	topology.Reports["replica"].Report.Node.Version = "v1.2.0"
	if got := nextNodeUpgrades(topology, queued, nil, reserved, 1); !slices.Equal(got, []string{"source"}) {
		t.Fatalf("compatible unselected replica should not prevent upgrade, got %v", got)
	}
}
