package api

import (
	"context"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/auth"
	"github.com/SIPC/nagi/internal/server/nodes"
	"github.com/SIPC/nagi/internal/server/projects"
	"github.com/SIPC/nagi/internal/server/sealer"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/protobuf/proto"
)

func TestListOrders(t *testing.T) {
	a, q := scopeTestAPI(t,
		`UPDATE nodes SET name = 'Zulu', created_at = 10 WHERE id = 'n1'`,
		`UPDATE nodes SET name = 'Alpha', created_at = 20 WHERE id = 'n2'`,
		`INSERT INTO nodes (id, name, created_at, mesh_key) VALUES ('n3', 'Bravo', 30, x'03')`,
		`UPDATE projects SET name = 'Zulu', created_at = 10 WHERE id = 'p1'`,
		`UPDATE projects SET name = 'Alpha', created_at = 20 WHERE id = 'p2'`,
		`INSERT INTO projects (id, name, network_name, revision, created_at, settings) VALUES ('p3', 'Bravo', 'three', 1, 30, x''), ('p4', 'Delta', 'four', 1, 40, x'')`,
	)
	ctx := auth.WithUser(context.Background(), auth.User{ID: 2, Role: auth.RoleAdmin})
	key, err := sealer.Load(filepath.Join(t.TempDir(), "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	a.Nodes = nodes.NewRegistry(q, slog.Default(), key, nil)
	a.Projects = &projects.Service{Q: q, Nodes: a.Nodes, Sealer: key, Log: slog.Default()}
	for _, id := range []string{"p1", "p2", "p3", "p4"} {
		sealed, err := key.Seal(nil, []byte("project/"+id+"/settings"))
		if err != nil {
			t.Fatal(err)
		}
		if err := q.SetProjectSettings(ctx, store.SetProjectSettingsParams{ID: id, Settings: sealed}); err != nil {
			t.Fatal(err)
		}
	}
	for i, group := range []string{"Zulu", "Alpha", "Beta"} {
		if err := q.SetNodeGroup(ctx, []string{"n1", "n2", "n3"}[i], group); err != nil {
			t.Fatal(err)
		}
		if err := q.SetProjectGroup(ctx, []string{"p1", "p2", "p3"}[i], group); err != nil {
			t.Fatal(err)
		}
	}
	account := &authService{a}
	for _, tc := range []struct {
		sort                    string
		nodes, projects, groups []string
	}{
		{"", []string{"n1", "n2", "n3"}, []string{"p4", "p3", "p2", "p1"}, []string{"Alpha", "Beta", "Zulu"}},
		{"name", []string{"n2", "n3", "n1"}, []string{"p2", "p3", "p4", "p1"}, []string{"Alpha", "Beta", "Zulu"}},
		// 未列出的项目按最近创建在前插到开头，未列出的节点、分组放在末尾；过期 ID 不影响它们。
		{"custom", []string{"n2", "n1", "n3"}, []string{"p4", "p3", "p1", "p2"}, []string{"Zulu", "Alpha", "Beta"}},
	} {
		t.Run(tc.sort, func(t *testing.T) {
			if _, err := account.SetNodeOrder(ctx, connect.NewRequest(&nagiv1.NodeOrder{Sort: tc.sort, Nodes: []string{"gone", "n2", "n1"}, Groups: []string{"gone", "Zulu"}})); err != nil {
				t.Fatal(err)
			}
			if _, err := account.SetProjectOrder(ctx, connect.NewRequest(&nagiv1.ProjectOrder{Sort: tc.sort, Projects: []string{"gone", "p1", "p2"}, Groups: []string{"gone", "Zulu"}})); err != nil {
				t.Fatal(err)
			}
			nr, err := (&nodeService{a}).ListNodes(ctx, connect.NewRequest(&nagiv1.ListNodesRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			pr, err := (&projectService{a}).ListProjects(ctx, connect.NewRequest(&nagiv1.ListProjectsRequest{}))
			if err != nil {
				t.Fatal(err)
			}
			var ns, ps []string
			for _, n := range nr.Msg.GetNodes() {
				ns = append(ns, n.GetId())
			}
			for _, p := range pr.Msg.GetProjects() {
				ps = append(ps, p.GetProject().GetId())
			}
			if !slices.Equal(ns, tc.nodes) || !slices.Equal(ps, tc.projects) || !slices.Equal(nr.Msg.GetGroups(), tc.groups) || !slices.Equal(pr.Msg.GetGroups(), tc.groups) {
				t.Fatalf("nodes=%v projects=%v node groups=%v project groups=%v", ns, ps, nr.Msg.GetGroups(), pr.Msg.GetGroups())
			}
			// 分组元数据不能泄漏范围外的分组。
			x := &access{projects: map[string]bool{"p1": true}, nodes: map[string]bool{"n1": true}, perms: auth.PresetViewer}
			a.filterReply(ctx, x, nr.Msg)
			a.filterReply(ctx, x, pr.Msg)
			if !slices.Equal(nr.Msg.GetGroups(), []string{"Zulu"}) || !slices.Equal(pr.Msg.GetGroups(), []string{"Zulu"}) {
				t.Fatal("范围外的分组出现在回复中")
			}
		})
	}
	// 另一个成员没有保存偏好，仍然按加入时间。
	nr, err := (&nodeService{a}).ListNodes(auth.WithUser(ctx, auth.User{ID: 99}), connect.NewRequest(&nagiv1.ListNodesRequest{}))
	if err != nil || nr.Msg.GetNodes()[0].GetId() != "n1" {
		t.Fatalf("成员之间的顺序互相影响：%v %v", nr, err)
	}
	// 排序语言跟随浏览器而不是界面语言：瑞典语的 Ä 排在 Z 后，英语排在 B 前。
	if _, err := q.RenameNode(ctx, store.RenameNodeParams{ID: "n2", Name: "Älg"}); err != nil {
		t.Fatal(err)
	}
	if _, err := account.SetNodeOrder(ctx, connect.NewRequest(&nagiv1.NodeOrder{Sort: "name"})); err != nil {
		t.Fatal(err)
	}
	for locale, want := range map[string][]string{"en-US": {"n2", "n3", "n1"}, "sv-SE": {"n3", "n1", "n2"}} {
		req := connect.NewRequest(&nagiv1.ListNodesRequest{})
		req.Header().Set("Nagi-Sort-Locale", locale)
		res, err := (&nodeService{a}).ListNodes(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, n := range res.Msg.GetNodes() {
			got = append(got, n.GetId())
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", locale, got, want)
		}
	}
}

func TestNodeColumns(t *testing.T) {
	a, q := scopeTestAPI(t, `INSERT INTO users (id, username, password_hash, created_at, role, role_id) VALUES (3, 'other', 'x', 0, 'viewer', 3)`)
	account := &authService{a}
	ctx := auth.WithUser(context.Background(), auth.User{ID: 2, Role: auth.RoleViewer})
	other := auth.WithUser(ctx, auth.User{ID: 3, Role: auth.RoleViewer})
	get := func(ctx context.Context, want []string) {
		t.Helper()
		r, err := account.GetNodeColumns(ctx, connect.NewRequest(&nagiv1.GetNodeColumnsRequest{}))
		if err != nil || !slices.Equal(r.Msg.GetHidden(), want) {
			t.Fatalf("columns = %v, %v; want %v", r, err, want)
		}
	}
	get(ctx, nil)
	if _, err := account.SetNodeOrder(ctx, connect.NewRequest(&nagiv1.NodeOrder{Sort: "name"})); err != nil {
		t.Fatal(err)
	}
	for _, hidden := range [][]string{{"network"}, {"cpu", "memory", "disk", "network", "diskIO", "containers"}, {"diskIO"}, nil} {
		if _, err := account.SetNodeColumns(ctx, connect.NewRequest(&nagiv1.NodeColumns{Hidden: hidden})); err != nil {
			t.Fatal(err)
		}
		get(ctx, hidden)
		get(other, nil)
	}
	for _, hidden := range [][]string{{"name"}, {"network\ndiskIO"}, {"cpu", "cpu", "cpu", "cpu", "cpu", "cpu", "cpu"}} {
		if _, err := account.SetNodeColumns(ctx, connect.NewRequest(&nagiv1.NodeColumns{Hidden: hidden})); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("accepted invalid columns %v: %v", hidden, err)
		}
		get(ctx, nil)
	}
	if o, err := q.GetNodeOrder(ctx, 2); err != nil || o.Sort != "name" {
		t.Fatalf("column changes affected sorting: %v, %v", o, err)
	}
	if _, err := account.SetNodeColumns(ctx, connect.NewRequest(&nagiv1.NodeColumns{Hidden: []string{"network"}})); err != nil {
		t.Fatal(err)
	}
	if err := q.DeleteUser(ctx, 2); err != nil {
		t.Fatal(err)
	}
	get(ctx, nil)
}

// The node list reads counts, tags, groups, update channels and alert rules for
// all nodes at once; each node still gets exactly its own values.
func TestListNodesPerNodeFields(t *testing.T) {
	a, q := scopeTestAPI(t,
		`INSERT INTO nodes (id, name, created_at, mesh_key) VALUES ('n3', 'three', 30, x'03'), ('n10', 'ten', 40, x'10')`,
		`INSERT INTO containers (project_id, name, position, node_id, dir, revision, created_at, webhook_hash, secrets, deploy_key_pub)
			VALUES ('p1','a',1,'n2','/a',1,0,'ha',x'',''), ('p1','b',2,'n2','/b',1,0,'hb',x'',''), ('p2','c',1,'n10','/c',1,0,'hc',x'','')`,
		`INSERT INTO node_tags (node_id, tag) VALUES ('n2','zeta'), ('n2','alpha'), ('n10','x')`,
		`INSERT INTO settings (key, value) VALUES ('node_update_channel:n1','pre'), ('node_update_channel:n10','garbage'), ('node_update_channel:n1x','pre')`,
		`INSERT INTO settings (key, value) VALUES ('alert_policy', '{"rules":{"disk":{"threshold":70}}}')`,
	)
	ctx := auth.WithUser(context.Background(), auth.User{ID: 2, Role: auth.RoleAdmin})
	key, err := sealer.Load(filepath.Join(t.TempDir(), "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	a.Nodes = nodes.NewRegistry(q, slog.Default(), key, nil)
	a.Projects = &projects.Service{Q: q, Nodes: a.Nodes, Sealer: key, Log: slog.Default()}
	if err := q.SetNodeGroup(ctx, "n3", "edge"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Nodes.SetAlertOverride(ctx, &nagiv1.AlertOverride{Scope: "node", NodeId: "n10", Rules: map[string]*nagiv1.AlertRule{"disk": {Threshold: proto.Float64(85)}}}, 0); err != nil {
		t.Fatal(err)
	}
	res, err := (&nodeService{a}).ListNodes(ctx, connect.NewRequest(&nagiv1.ListNodesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		containers int32
		tags       string
		group      string
		channel    string
		disk       uint32
	}
	got := map[string]row{}
	for _, n := range res.Msg.GetNodes() {
		got[n.GetId()] = row{n.GetContainers(), strings.Join(n.GetTags(), ","), n.GetGroup(), n.GetUpdateChannel(), n.GetAlertRules().GetDiskPercent()}
	}
	want := map[string]row{
		"n1":  {0, "", "", "pre", 70},
		"n2":  {2, "alpha,zeta", "", "stable", 70},
		"n3":  {0, "", "edge", "stable", 70},
		"n10": {1, "x", "", "stable", 85},
	}
	if !maps.Equal(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

// 离线节点显示最后一次的来源地址；没有记录的留空；移除节点时一起删掉，重新加入后不沿用。
func TestListNodesOfflineAddress(t *testing.T) {
	a, q := scopeTestAPI(t, `INSERT INTO settings (key, value) VALUES ('`+nodes.SettingNodeAddressPrefix+`n1', '9.9.9.9'), ('`+nodes.SettingNodeAddressPrefix+`n2', '192.168.1.4')`)
	ctx := auth.WithUser(context.Background(), auth.User{ID: 2, Role: auth.RoleAdmin})
	info, err := proto.Marshal(&nagiv1.NodeInfo{Version: "v0.38.0", PublicEgressIps: []string{
		"2606:4700:0::7", "1.2.3.4", "::ffff:8.8.4.4", "192.168.1.4", "fd4e:6167::1", "203.0.113.7", "8.8.4.4",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.UpdateNodeSeen(ctx, store.UpdateNodeSeenParams{ID: "n1", LastSeen: 42, Info: info}); err != nil {
		t.Fatal(err)
	}
	key, err := sealer.Load(filepath.Join(t.TempDir(), "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	a.Nodes = nodes.NewRegistry(q, slog.Default(), key, nil)
	a.Projects = &projects.Service{Q: q, Nodes: a.Nodes, Sealer: key, Log: slog.Default()}
	a.Log = slog.Default()
	r, err := (&nodeService{a}).ListNodes(ctx, connect.NewRequest(&nagiv1.ListNodesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Msg.GetNodes()) != 2 {
		t.Fatalf("expected both nodes: %v", r.Msg)
	}
	for _, n := range r.Msg.GetNodes() {
		if n.GetOnline() {
			t.Fatalf("%s 不应在线", n.GetId())
		}
		switch n.GetId() {
		case "n1":
			want := []string{"1.2.3.4", "8.8.4.4", "9.9.9.9", "2606:4700::7"}
			if n.GetAddress() != "9.9.9.9" || !slices.Equal(n.GetInfo().GetPublicEgressIps(), want) {
				t.Fatalf("node with observations: %v", n)
			}
		case "n2":
			if n.GetAddress() != "192.168.1.4" || len(n.GetInfo().GetPublicEgressIps()) != 0 {
				t.Fatalf("legacy node: %v", n)
			}
		}
	}
	if err := (&nodeService{a}).forgetNode(ctx, "n1"); err != nil {
		t.Fatal(err)
	}
	if v, _ := q.GetSetting(ctx, nodes.SettingNodeAddressPrefix+"n1"); v != "" {
		t.Fatalf("移除后还留着地址 %q", v)
	}
}
