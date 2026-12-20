package projects

import (
	"slices"
	"testing"
	"time"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/protobuf/proto"
)

func TestOrderUpgrades(t *testing.T) {
	failover, err := proto.Marshal(&nagiv1.FailoverConfig{
		A: &nagiv1.FailoverParticipant{NodeId: "host"},
		B: &nagiv1.FailoverParticipant{NodeId: "standby"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rows := []store.Container{
		{NodeID: "host", Failover: failover},
		{NodeID: "both", BackupNodeID: "backup"},
		{NodeID: "plain"},
		{NodeID: "host", BackupNodeID: "both"},
	}
	got := orderUpgrades([]string{"idle", "plain", "host", "both", "backup", "standby"}, rows)
	want := []string{"backup", "standby", "both", "plain", "host", "idle"}
	if !slices.Equal(got, want) {
		t.Fatalf("顺序 = %v，应为 %v", got, want)
	}
}

func TestUpgradeTopologyProtectsProjectPaths(t *testing.T) {
	now := time.Now()
	cfg := &nagiv1.FailoverConfig{ProjectId: "app", Container: "web",
		A: &nagiv1.FailoverParticipant{NodeId: "host", Key: []byte("host")},
		B: &nagiv1.FailoverParticipant{NodeId: "spare"}, Witness: &nagiv1.FailoverParticipant{NodeId: "witness"}}
	encoded, err := proto.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rows := []store.Container{
		{ProjectID: "app", Name: "web", NodeID: "host", Failover: encoded, BackupNodeID: "backup,backup2"},
		{ProjectID: "db", Name: "db", NodeID: "database"},
	}
	routes := []store.Route{{ProjectID: "app", Container: "web", EntryNodes: `["entry"]`},
		{ProjectID: "app", Container: "web", EntryNodes: `["pending"]`, PendingConfirmation: 1}}
	links := []store.ProjectLink{{A: "app", B: "db"}}
	reports, mesh := map[string]UpgradeReport{}, map[string]*nagiv1.MeshInfo{}
	for _, id := range []string{"host", "spare", "witness", "backup", "backup2", "entry", "relay", "database", "pending", "idle"} {
		reports[id] = UpgradeReport{Report: &nagiv1.ReportRequest{Node: &nagiv1.NodeInfo{CrossNodeEntry: true}}, At: now}
		mesh[id] = &nagiv1.MeshInfo{PublicKey: []byte(id)}
	}
	mesh["relay"].Relay = true
	mesh["relay"].Directs = []*nagiv1.MeshDirect{{PublicKey: []byte("host")}, {PublicKey: []byte("entry")}}
	for id, role := range map[string]string{"host": "holder", "spare": "standby", "witness": "witness"} {
		reports[id].Report.Failovers = []*nagiv1.FailoverStatus{{Config: cfg, Role: role, Epoch: 7, HolderKey: []byte("host"), LeaseRemainingMs: 20000}}
	}
	backup2 := &nagiv1.BackupStatus{TargetNodeId: "backup2"}
	reports["host"].Report.Containers = []*nagiv1.ContainerStatus{{ProjectId: "app", Name: "web",
		Backups: []*nagiv1.BackupStatus{{TargetNodeId: "backup"}, backup2}}}
	check := func(wantReady bool) {
		t.Helper()
		topology, err := upgradeTopology(nil, rows, routes, links, reports, mesh, nil, nil, now)
		if err != nil {
			t.Fatal(err)
		}
		if got := topology.Before["host"]; !slices.Equal(got, []string{"backup", "backup2", "spare"}) {
			t.Fatalf("host prerequisites = %v", got)
		}
		for _, g := range topology.Groups {
			if !g.Nodes["host"] || !g.Nodes["database"] {
				continue
			}
			for _, id := range []string{"entry", "backup", "backup2", "spare", "witness", "relay"} {
				if !g.Nodes[id] {
					t.Errorf("linked projects do not protect %s", id)
				}
			}
			if g.Nodes["pending"] || g.Nodes["idle"] || g.Ready != wantReady {
				t.Errorf("group = %+v, want readiness %t and no unrelated members", g, wantReady)
			}
			return
		}
		t.Fatal("linked projects do not share a group")
	}
	check(true)
	backup2.Syncing = true
	check(false)
	backup2.Syncing = false
	reports["witness"].Report.Failovers[0].Epoch = 6
	check(false)
	reports["witness"].Report.Failovers[0].Epoch = 7
	reports["entry"].Report.Node.ProxyDisabled = true
	check(false)
	routes[0].EntryNodes = `{"unknown":"entry"}`
	if _, err := upgradeTopology(nil, rows, routes, links, reports, mesh, nil, nil, now); err == nil {
		t.Fatal("unknown entry topology must prevent scheduling")
	}
}
