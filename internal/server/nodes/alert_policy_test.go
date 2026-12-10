package nodes

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/SIPC/nagi/internal/pkg/alert"
	"github.com/SIPC/nagi/internal/pkg/db"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/sealer"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func newTestRegistry(t *testing.T) (*Registry, *store.Queries) {
	t.Helper()
	ctx := context.Background()
	d, err := db.OpenMigrated(ctx, filepath.Join(t.TempDir(), "panel.db"), store.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	key, err := sealer.Load(filepath.Join(t.TempDir(), "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	q := store.New(d)
	return NewRegistry(q, slog.Default(), key, nil), q
}

// 旧版本的节点、项目、容器规则升级后换成覆盖，每个容器的生效规则和升级前一样；之后容器没覆盖的字段跟随项目。
func TestMigrateAlertPolicy(t *testing.T) {
	ctx := context.Background()
	r, q := newTestRegistry(t)
	if err := q.CreateNode(ctx, store.CreateNodeParams{ID: "n1", Name: "n1"}); err != nil {
		t.Fatal(err)
	}
	b, _ := proto.Marshal(&nagiv1.AlertRules{DiskPercent: 80, Enabled: map[string]bool{"cpu": false}})
	if err := q.SetNodeAlertRules(ctx, store.SetNodeAlertRulesParams{ID: "n1", AlertRules: b}); err != nil {
		t.Fatal(err)
	}
	if err := q.InsertProject(ctx, store.InsertProjectParams{ID: "p", Name: "p", NetworkName: "p", Settings: []byte{}}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"web", "same", "plain"} {
		if err := q.InsertContainer(ctx, store.InsertContainerParams{ProjectID: "p", Name: c, NodeID: "n1", Secrets: []byte{}, WebhookHash: "h-" + c}); err != nil {
			t.Fatal(err)
		}
	}
	project := &nagiv1.AlertRules{RestartCount: 5, Enabled: map[string]bool{"errors": false}}
	legacy := func(context.Context) (map[string]*nagiv1.AlertRules, []LegacyContainerRules, error) {
		return map[string]*nagiv1.AlertRules{"p": project}, []LegacyContainerRules{
			// 以前单独设置整组替换项目的：没写 errors 的开关就是开着，5xx 阈值 10。
			{ProjectID: "p", Container: "web", Project: project, Own: &nagiv1.AlertRules{RestartCount: 5, ErrorPercent: 10}},
			// 和项目完全一样：不需要覆盖。
			{ProjectID: "p", Container: "same", Project: project, Own: proto.CloneOf(project)},
		}, nil
	}
	if err := r.MigrateAlertPolicy(ctx, legacy); err != nil {
		t.Fatal(err)
	}

	node, err := r.NodeAlertEffective(ctx, "n1")
	if err != nil {
		t.Fatal(err)
	}
	if d := node.GetRules()[alert.RuleDisk]; d.GetThreshold() != 80 || d.GetRecoverThreshold() != 75 {
		t.Errorf("节点磁盘应为 80，恢复阈值按默认回差跟着降到 75：%v", d)
	}
	if alert.On(node.GetRules()[alert.RuleCPU]) || !alert.On(node.GetRules()[alert.RuleMem]) {
		t.Errorf("节点只关了 CPU：%v", node.GetRules())
	}

	eff := func(c string) map[string]*nagiv1.AlertRule { return r.ContainerAlertRules(ctx, "p", c).GetRules() }
	web, same, plain := eff("web"), eff("same"), eff("plain")
	if !alert.On(web[alert.RuleErrors]) || web[alert.RuleErrors].GetThreshold() != 10 || web[alert.RuleRestart].GetThreshold() != 5 {
		t.Errorf("web 的生效规则要和升级前一样（5xx 开着、阈值 10，重启 5）：%v %v", web[alert.RuleErrors], web[alert.RuleRestart])
	}
	for name, rules := range map[string]map[string]*nagiv1.AlertRule{"same": same, "plain": plain} {
		if alert.On(rules[alert.RuleErrors]) || rules[alert.RuleRestart].GetThreshold() != 5 {
			t.Errorf("%s 跟随项目：5xx 关、重启 5：%v %v", name, rules[alert.RuleErrors], rules[alert.RuleRestart])
		}
	}
	list, err := r.AlertOverrides(ctx)
	if err != nil {
		t.Fatal(err)
	}
	scopes := map[string]bool{}
	for _, o := range list {
		scopes[o.GetScope()+":"+o.GetContainer()] = true
	}
	if !scopes["node:"] || !scopes["project:"] || !scopes["container:web"] || scopes["container:same"] || len(list) != 3 {
		t.Errorf("覆盖应为节点、项目和 web 三条：%v", list)
	}
	// web 的覆盖里只有和项目不一样的字段：项目以后改重启次数，web 跟着变。
	cur, _ := q.GetAlertOverride(ctx, store.AlertOverride{Scope: "project", ProjectID: "p"})
	if _, err := r.SetAlertOverride(ctx, &nagiv1.AlertOverride{Scope: "project", ProjectId: "p", Rules: map[string]*nagiv1.AlertRule{
		alert.RuleRestart: {Threshold: proto.Float64(7)}, alert.RuleErrors: {Enabled: proto.Bool(false)}}}, cur.Revision); err != nil {
		t.Fatal(err)
	}
	if got := eff("web")[alert.RuleRestart].GetThreshold(); got != 7 {
		t.Errorf("web 没覆盖重启次数，应该跟随项目改成 7，得到 %v", got)
	}
	// 旧修订号提交被拒绝。
	if _, err := r.SetAlertOverride(ctx, &nagiv1.AlertOverride{Scope: "project", ProjectId: "p"}, cur.Revision); err != ErrAlertConflict {
		t.Errorf("过期的修订号应该冲突：%v", err)
	}
	// 只迁移一次：再改旧规则也不会覆盖新的。
	project.RestartCount = 9
	if err := r.MigrateAlertPolicy(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if got := eff("plain")[alert.RuleRestart].GetThreshold(); got != 7 {
		t.Errorf("第二次启动不应再迁移：%v", got)
	}
}

// 覆盖的检查：恢复阈值不能比触发阈值更糟（和下面各层合并以后），规则要放在对的层上。
func TestSetAlertOverrideValidation(t *testing.T) {
	ctx := context.Background()
	r, q := newTestRegistry(t)
	if err := q.CreateNode(ctx, store.CreateNodeParams{ID: "n1", Name: "n1"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		rules map[string]*nagiv1.AlertRule
	}{
		{"触发阈值降到默认恢复阈值以下", map[string]*nagiv1.AlertRule{alert.RuleMem: {Threshold: proto.Float64(80)}}},
		{"容器规则放在节点上", map[string]*nagiv1.AlertRule{alert.RuleRestart: {Threshold: proto.Float64(2)}}},
		{"百分比超过 100", map[string]*nagiv1.AlertRule{alert.RuleDisk: {Threshold: proto.Float64(120)}}},
	} {
		if _, err := r.SetAlertOverride(ctx, &nagiv1.AlertOverride{Scope: "node", NodeId: "n1", Rules: c.rules}, 0); err == nil {
			t.Errorf("%s 应该被拒绝", c.name)
		}
	}
	if _, err := r.SetAlertOverride(ctx, &nagiv1.AlertOverride{Scope: "node", NodeId: "missing",
		Rules: map[string]*nagiv1.AlertRule{alert.RuleMem: {Threshold: proto.Float64(95)}}}, 0); err == nil {
		t.Error("不存在的节点应该被拒绝")
	}
	if _, err := r.SetAlertOverride(ctx, &nagiv1.AlertOverride{Scope: "node", NodeId: "n1",
		Rules: map[string]*nagiv1.AlertRule{alert.RuleMem: {Threshold: proto.Float64(80), RecoverThreshold: proto.Float64(70)}}}, 0); err != nil {
		t.Errorf("同时改恢复阈值就可以：%v", err)
	}
}

// 映射层的覆盖：只能放按映射判断的规则，只影响这条映射，盖在容器（和项目）之上；删掉映射时一起删掉。
func TestRouteAlertOverride(t *testing.T) {
	ctx := context.Background()
	r, q := newTestRegistry(t)
	if err := q.CreateNode(ctx, store.CreateNodeParams{ID: "n1", Name: "n1"}); err != nil {
		t.Fatal(err)
	}
	if err := q.InsertProject(ctx, store.InsertProjectParams{ID: "p", Name: "p", NetworkName: "p", Settings: []byte{}}); err != nil {
		t.Fatal(err)
	}
	if err := q.InsertContainer(ctx, store.InsertContainerParams{ProjectID: "p", Name: "web", NodeID: "n1", Secrets: []byte{}, WebhookHash: "h"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tcp", "other"} {
		if err := q.UpsertRoute(ctx, store.UpsertRouteParams{ProjectID: "p", Name: name, Container: "web", Target: 80, Protocol: "tcp", Domains: "[]", EntryNodes: "[]"}); err != nil {
			t.Fatal(err)
		}
	}
	set := func(scope, route string, rules map[string]*nagiv1.AlertRule) error {
		_, err := r.SetAlertOverride(ctx, &nagiv1.AlertOverride{Scope: scope, ProjectId: "p", Container: "web", Route: route, Rules: rules}, 0)
		return err
	}
	if err := set("route", "tcp", map[string]*nagiv1.AlertRule{alert.RuleRestart: {Threshold: proto.Float64(2)}}); err == nil {
		t.Error("容器规则不能放在映射上")
	}
	if err := set("route", "missing", map[string]*nagiv1.AlertRule{alert.RuleL4Fail: {Threshold: proto.Float64(30)}}); err == nil {
		t.Error("不存在的映射应该被拒绝")
	}
	// 容器把失败比例改成 40%（恢复 10%），映射 tcp 再改成 60%：other 跟随容器，tcp 用自己的阈值、容器的恢复阈值。
	if err := set("container", "", map[string]*nagiv1.AlertRule{alert.RuleL4Fail: {Threshold: proto.Float64(40), RecoverThreshold: proto.Float64(10)}}); err != nil {
		t.Fatal(err)
	}
	if err := set("route", "tcp", map[string]*nagiv1.AlertRule{alert.RuleL4Fail: {Threshold: proto.Float64(60)}}); err != nil {
		t.Fatal(err)
	}
	got := r.RouteAlertRules(ctx, "p", "web")
	if len(got) != 1 {
		t.Fatalf("只有有覆盖的映射单独下发：%v", got)
	}
	if f := got["tcp"].GetRules()[alert.RuleL4Fail]; f.GetThreshold() != 60 || f.GetRecoverThreshold() != 10 {
		t.Fatalf("映射应盖在容器之上：%v", f)
	}
	if err := q.DeleteRoute(ctx, store.DeleteRouteParams{ProjectID: "p", Name: "tcp"}); err != nil {
		t.Fatal(err)
	}
	if got := r.RouteAlertRules(ctx, "p", "web"); len(got) != 0 {
		t.Fatalf("删掉映射后覆盖应一起删掉：%v", got)
	}
}

// 事件通知的开关：版本不对时拒绝；关掉时 before 在保存之前调用；旧的三个登录安全开关升级时只迁移一次。
func TestAlertNotificationSwitches(t *testing.T) {
	ctx := context.Background()
	r, q := newTestRegistry(t)
	if err := q.SetSetting(ctx, store.SetSettingParams{Key: "alert_login_ratelimit", Value: "0"}); err != nil {
		t.Fatal(err)
	}
	if err := r.MigrateAlertPolicy(ctx, func(context.Context) (map[string]*nagiv1.AlertRules, []LegacyContainerRules, error) {
		return nil, nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	p, _ := r.AlertPolicy(ctx)
	if v, ok := p.GetNotifications()["login_ratelimit"]; !ok || v {
		t.Fatalf("关掉的登录限速应迁移成关掉的通知：%v", p.GetNotifications())
	}
	if !r.NoticeOn(ctx, "totp:alice") || r.NoticeOn(ctx, "ratelimit:hour") {
		t.Fatal("只有登录限速被关掉")
	}
	if _, err := r.SetAlertNotification(ctx, "takeover", false, p.GetRevision()-1, nil); err != ErrAlertConflict {
		t.Fatalf("旧版本应被拒绝：%v", err)
	}
	if _, err := r.SetAlertNotification(ctx, "takeover", false, p.GetRevision(), func() error { return context.DeadlineExceeded }); err != context.DeadlineExceeded {
		t.Fatalf("notification timeout must propagate: %v", err)
	}
	if cur, err := r.AlertPolicy(ctx); err != nil || cur.GetRevision() != p.GetRevision() || !r.NoticeOn(ctx, "takeover:node") {
		t.Fatalf("notification timeout changed the policy: %v, %v", cur, err)
	}
	var savedBefore bool
	p, err := r.SetAlertNotification(ctx, "takeover", false, p.GetRevision(), func() error {
		cur, _ := r.AlertPolicy(ctx)
		_, savedBefore = cur.GetNotifications()["takeover"]
		return nil
	})
	if err != nil || savedBefore {
		t.Fatalf("before 应在保存之前调用：%v %v", savedBefore, err)
	}
	if eff := alert.Effective(p, true); eff.GetNotifications()["takeover"] || len(eff.GetNotifications()) != 1 {
		t.Fatalf("节点只收到关掉的节点通知（顶替），面板的登录限速不下发：%v", eff.GetNotifications())
	}
	// 用户之后重新打开登录限速：再次启动不应再按旧设置关掉。
	if p, err = r.SetAlertNotification(ctx, "login_ratelimit", true, p.GetRevision(), nil); err != nil {
		t.Fatal(err)
	}
	if err := r.MigrateAlertPolicy(ctx, func(context.Context) (map[string]*nagiv1.AlertRules, []LegacyContainerRules, error) {
		return nil, nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if !r.NoticeOn(ctx, "ratelimit:hour") {
		t.Fatal("登录限速的迁移只做一次")
	}
}

// v0.37.6、v0.37.7 认识的规则名（两个版本相同）。它们保存规则时整层检查规则名，见到不认识的就拒绝；
// 回退以后旧面板读 alert_policy 和覆盖表，所以那里只能出现这些名字。
var rulesV037 = map[string]bool{"mem": true, "disk": true, "offline": true, "cert": true, "restart": true, "errors": true, "health": true,
	"snapshot": true, "backup": true, "cpu": true, "container_cpu": true, "traffic": true, "4xx": true, "egress": true, "inode": true,
	"node_cert": true, "upgrade": true, "logstore_write": true, "logstore_full": true, "migration": true, "mesh_peer": true, "mesh_loss": true,
	"mesh_rtt": true, "witness": true, "kernel_storage": true, "kernel_oom": true, "nic_errors": true, "conntrack": true, "clock_skew": true,
	"container_oom": true, "snapshot_stale": true, "backup_lag": true, "l4_conn_surge": true, "l4_active": true, "l4_fail": true,
	"l4_bandwidth": true, "l4_listen": true, "audit_verify": true, "token_expiry": true}

// 回退到 v0.37.x：新增规则在全局和节点上改过以后，旧版本读得到的地方只有它认识的规则名（它保存时原样带回，
// 见到新规则名会整层拒绝，回退后就改不了告警设置）；新版本读回来新旧规则都在，只改新增规则的节点也有修订号。
// 用 v0.37.6、v0.37.7 的代码直接读写这样的数据库验证过（见 docs/monitoring.md#回退）。
func TestNewRulesInvisibleToV037(t *testing.T) {
	ctx := context.Background()
	r, q := newTestRegistry(t)
	for _, id := range []string{"n1", "n2"} {
		if err := q.CreateNode(ctx, store.CreateNodeParams{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	for name := range alert.Since038 {
		if rulesV037[name] {
			t.Fatalf("%s 是旧版本就有的规则，不该单独存", name)
		}
	}
	for _, d := range alert.Defs {
		if !rulesV037[d.Name] && !alert.Since038[d.Name] {
			t.Fatalf("新规则 %s 没有加进 alert.Since038：回退到 v0.37.x 后会让告警设置保存不了", d.Name)
		}
	}
	hi, low := 95.0, 25.0
	if _, err := r.SetAlertPolicy(ctx, &nagiv1.AlertPolicy{Rules: map[string]*nagiv1.AlertRule{
		alert.RuleDisk: {Threshold: &hi}, alert.RuleSYNCookies: {Threshold: &low}, alert.RuleOfflineBurst: {Enabled: new(false)}}}, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SetAlertOverride(ctx, &nagiv1.AlertOverride{Scope: "node", NodeId: "n1", Rules: map[string]*nagiv1.AlertRule{
		alert.RuleMem: {Threshold: &hi}, alert.RuleNetRxSurge: {Enabled: new(false)}}}, 0); err != nil {
		t.Fatal(err)
	}
	o2, err := r.SetAlertOverride(ctx, &nagiv1.AlertOverride{Scope: "node", NodeId: "n2", Rules: map[string]*nagiv1.AlertRule{alert.RuleUDPErrors: {Enabled: new(false)}}}, 0)
	if err != nil || o2.GetRevision() != 1 {
		t.Fatalf("只改新增规则的节点也要有修订号：%v %v", o2, err)
	}
	if _, err := r.SetAlertOverride(ctx, &nagiv1.AlertOverride{Scope: "node", NodeId: "n2", Rules: map[string]*nagiv1.AlertRule{}}, 0); err != ErrAlertConflict {
		t.Fatalf("拿旧修订号保存应该冲突：%v", err)
	}

	// 旧版本读到的：alert_policy 和覆盖表（和 v0.37.x 的 AlertPolicy、overrideProto 读法一样）。
	raw, _ := q.GetSetting(ctx, settingAlertPolicy)
	stored := &nagiv1.AlertPolicy{}
	if err := protojson.Unmarshal([]byte(raw), stored); err != nil {
		t.Fatal(err)
	}
	if err := alert.CheckLayer(stored.GetRules(), ""); err != nil || len(stored.GetRules()) != 1 || stored.GetRules()[alert.RuleDisk].GetThreshold() != 95 {
		t.Fatalf("alert_policy 里只该有 disk：%v %v", stored.GetRules(), err)
	}
	rows, _ := q.ListAlertOverrides(ctx)
	if len(rows) != 2 {
		t.Fatalf("两个节点都该有一行：%v", rows)
	}
	for _, row := range rows {
		o := &nagiv1.AlertOverride{}
		if err := proto.Unmarshal(row.Rules, o); err != nil {
			t.Fatal(err)
		}
		for name := range o.GetRules() {
			if !rulesV037[name] {
				t.Fatalf("节点 %s 的覆盖表里有旧版本不认识的 %s", row.NodeID, name)
			}
		}
		if want := map[string]int{"n1": 1, "n2": 0}[row.NodeID]; len(o.GetRules()) != want {
			t.Fatalf("节点 %s 的覆盖表：%v", row.NodeID, o.GetRules())
		}
	}

	// 新版本读回来：合在一起生效。
	p, _ := r.AlertPolicy(ctx)
	if p.GetRules()[alert.RuleSYNCookies].GetThreshold() != 25 || alert.On(p.GetRules()[alert.RuleOfflineBurst]) || p.GetRules()[alert.RuleDisk].GetThreshold() != 95 {
		t.Fatalf("全局设置：%v", p.GetRules())
	}
	e1, _ := r.NodeAlertEffective(ctx, "n1")
	e2, _ := r.NodeAlertEffective(ctx, "n2")
	if alert.On(e1.GetRules()[alert.RuleNetRxSurge]) || e1.GetRules()[alert.RuleMem].GetThreshold() != 95 || e1.GetRules()[alert.RuleSYNCookies].GetThreshold() != 25 ||
		alert.On(e2.GetRules()[alert.RuleUDPErrors]) || !alert.On(e2.GetRules()[alert.RuleNetRxSurge]) {
		t.Fatalf("节点生效规则：n1 %v；n2 %v", e1.GetRules(), e2.GetRules())
	}
	// 旧接口（Android、MCP 的 set_node_alert_rules）改节点规则：新增规则的覆盖照留。
	if err := r.SetNodeAlertRules(ctx, "n1", &nagiv1.AlertRules{MemPercent: 80}); err != nil {
		t.Fatal(err)
	}
	if e1, _ = r.NodeAlertEffective(ctx, "n1"); alert.On(e1.GetRules()[alert.RuleNetRxSurge]) {
		t.Fatalf("旧接口不该清掉新增规则的覆盖：%v", e1.GetRules())
	}
	// 移除节点：两边都删。
	if err := r.ForgetNodeAlertRules(ctx, "n2"); err != nil {
		t.Fatal(err)
	}
	if e2, _ = r.NodeAlertEffective(ctx, "n2"); !alert.On(e2.GetRules()[alert.RuleUDPErrors]) {
		t.Fatalf("移除节点后它的新增规则覆盖还在：%v", e2.GetRules())
	}
}
