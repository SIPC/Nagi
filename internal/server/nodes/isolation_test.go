package nodes

import (
	"context"
	"crypto/rand"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/pkg/db"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/audit"
	"github.com/SIPC/nagi/internal/server/sealer"
	"github.com/SIPC/nagi/internal/server/store"
)

// 节点上报越权：上报的节点记为操作者，被指控的一方记为对象；同一个发起方 10 分钟内只告警一次；
// 被隔离的节点的上报只记录、不告警。
func TestReportViolations(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.OpenMigrated(ctx, filepath.Join(dir, "panel.db"), store.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	key, _ := sealer.Load(filepath.Join(dir, "master.key"))
	q := store.New(d)
	log, err := audit.Open(ctx, filepath.Join(dir, "audit.db"), slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	r := NewRegistry(q, slog.Default(), key, nil)
	r.Audit = log
	evil := make([]byte, 32)
	evil[0] = 7
	for _, n := range []store.CreateNodeParams{{ID: "good", Name: "good", MeshKey: make([]byte, 32)}, {ID: "evil", Name: "evil", MeshKey: evil}} {
		if err := q.CreateNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	reporter := &Conn{NodeID: "good", name: "good"}
	p := &panelService{r: r, conn: reporter}
	report := func() {
		if _, err := p.ReportViolations(ctx, &nagiv1.ReportViolationsRequest{Violations: []*nagiv1.Violation{
			{Caller: evil, Method: "intranet:connect", ProjectId: "p1", Container: "db", Port: 5432},
			{Caller: evil, Method: "meshservice:VolumeDownload"},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	report()
	report()
	rows, _ := log.List(ctx, audit.Filter{Limit: 50})
	violations, alerts := 0, 0
	for _, e := range rows {
		switch {
		case e.Category == audit.Security && e.Action == "violation":
			violations++
			if e.ActorID != "good" || e.TargetID != "evil" || e.TargetName != "evil" || !strings.Contains(e.Params, `"reporter":"good"`) {
				t.Fatalf("记录不对：%+v", e)
			}
		case e.Category == audit.Alert && strings.Contains(e.Params, "报告 evil 越权"):
			alerts++
		}
	}
	if violations != 4 || alerts != 1 {
		t.Fatalf("记录 %d 条越权、%d 条告警", violations, alerts)
	}
	// 被隔离的节点上报：只记录。
	if err := r.SetIsolated(ctx, "good", true); err != nil {
		t.Fatal(err)
	}
	r.iso.windows = nil
	report()
	rows, _ = log.List(ctx, audit.Filter{Limit: 50})
	alerts = 0
	for _, e := range rows {
		if e.Category == audit.Alert && strings.Contains(e.Params, "报告 evil 越权") {
			alerts++
		}
	}
	if alerts != 1 {
		t.Fatalf("被隔离的节点的上报不应告警：%d", alerts)
	}
}

// M8：被攻破的节点 X 诬陷 Y、用随机公钥刷屏。审计的操作者是 X，Y 只是对象；告警写明是 X 报告的；
// 随机公钥合并成一条告警；每个节点 10 分钟最多记 200 条，字段截短，告警窗口不会无限增长。
func TestReportViolationsForgedAndFlood(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.OpenMigrated(ctx, filepath.Join(dir, "panel.db"), store.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	key, _ := sealer.Load(filepath.Join(dir, "master.key"))
	q := store.New(d)
	log, err := audit.Open(ctx, filepath.Join(dir, "audit.db"), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	r := NewRegistry(q, slog.New(slog.DiscardHandler), key, nil)
	r.Audit = log
	victim := make([]byte, 32)
	victim[0] = 9
	for _, n := range []store.CreateNodeParams{{ID: "x", Name: "attacker", MeshKey: make([]byte, 32)}, {ID: "y", Name: "victim", MeshKey: victim}} {
		if err := q.CreateNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	p := &panelService{r: r, conn: &Conn{NodeID: "x", name: "attacker"}}
	_, _ = p.ReportViolations(ctx, &nagiv1.ReportViolationsRequest{Violations: []*nagiv1.Violation{{Caller: victim, Method: "meshservice:VolumeDownload"}}})
	long := strings.Repeat("A", 100000)
	for range 5 {
		var list []*nagiv1.Violation
		for range 200 {
			k := make([]byte, 32)
			_, _ = rand.Read(k)
			list = append(list, &nagiv1.Violation{Caller: k, Method: long, ProjectId: long, Container: long})
		}
		_, _ = p.ReportViolations(ctx, &nagiv1.ReportViolationsRequest{Violations: list})
	}
	rows, _ := log.List(ctx, audit.Filter{Limit: 5000})
	viol, alerts, maxLen := 0, 0, 0
	for _, e := range rows {
		switch {
		case e.Category == audit.Security && e.Action == "violation":
			viol++
			if e.ActorID != "x" {
				t.Fatalf("操作者应该是上报的节点 x：%+v", e)
			}
			maxLen = max(maxLen, len(e.Params))
		case e.Category == audit.Alert:
			alerts++
			if strings.Contains(e.Params, "victim 疑似被攻破") {
				t.Errorf("上报的越权不应写成「victim 疑似被攻破」：%s", e.Params)
			}
		}
	}
	if viol != violationRecordLimit {
		t.Errorf("记了 %d 条越权，上限是 %d", viol, violationRecordLimit)
	}
	if maxLen > 1000 {
		t.Errorf("参数没截短：%d 字节", maxLen)
	}
	// 一条「attacker 报告 victim 越权」，一条未登记地址的合并告警。
	if alerts != 2 {
		t.Errorf("告警 %d 条，应该是 2 条", alerts)
	}
	if n := len(r.iso.windows); n > 2 {
		t.Errorf("告警窗口 %d 个，随机公钥不应各开一个", n)
	}
}

// M11：备用面板的隔离状态经数据库同步过来（不经 SetIsolated），同步以后要重新加载，否则一直按旧的状态放行。
func TestStandbyReloadsIsolation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.OpenMigrated(ctx, filepath.Join(dir, "panel.db"), store.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	key, _ := sealer.Load(filepath.Join(dir, "master.key"))
	q := store.New(d)
	r := NewRegistry(q, slog.New(slog.DiscardHandler), key, nil)
	r.ReadOnly = true
	k := make([]byte, 32)
	k[0] = 5
	if err := q.CreateNode(ctx, store.CreateNodeParams{ID: "x", Name: "x", MeshKey: k}); err != nil {
		t.Fatal(err)
	}
	_ = r.Isolated(ctx, "x")
	// 同步来的主面板数据：x 被隔离了。
	if err := q.SetNodeIsolated(ctx, "x", true); err != nil {
		t.Fatal(err)
	}
	r.ReloadIsolation(ctx)
	if !r.Isolated(ctx, "x") || len(r.isolatedKeys()) != 1 {
		t.Fatal("同步以后应该知道 x 被隔离了")
	}
	if err := q.SetNodeIsolated(ctx, "x", false); err != nil {
		t.Fatal(err)
	}
	r.ReloadIsolation(ctx)
	if r.Isolated(ctx, "x") {
		t.Fatal("主面板解除隔离以后，备用面板也应该知道")
	}
	// 自动切路总开关：默认关闭；主面板打开以后同步过来，备用面板下发的成员列表也带上。
	if r.AutoRoute(ctx) {
		t.Fatal("自动切路默认应该关闭")
	}
	if err := q.SetSetting(ctx, store.SetSettingParams{Key: SettingMeshAutoRoute, Value: "1"}); err != nil {
		t.Fatal(err)
	}
	r.ReloadIsolation(ctx)
	if !r.AutoRoute(ctx) {
		t.Fatal("同步以后应该知道自动切路打开了")
	}
	if err := r.SetAutoRoute(ctx, false); err != nil || r.AutoRoute(ctx) {
		t.Fatalf("关闭自动切路：%v", err)
	}
	if v, _ := q.GetSetting(ctx, SettingMeshAutoRoute); v != "" {
		t.Fatalf("关闭以后不应该留下设置：%q", v)
	}
}

// 隔离不能因为请求取消或查询失败而解除：SetIsolated 等 r.alerts.mu（告警保存可能占着它等日志库）时请求被取消，
// 隔离照样生效，以前隔离的也还在；重新加载时查询失败，保留原来的隔离状态。
func TestIsolationSurvivesCanceledRequest(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	defer stop()
	p := newSessionPanel(t)
	if err := p.r.SetIsolated(ctx, p.nodeID, true); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	key[0] = 1
	if err := p.q.CreateNode(ctx, store.CreateNodeParams{ID: "other", Name: "other", MeshKey: key}); err != nil {
		t.Fatal(err)
	}

	p.r.alerts.mu.Lock()
	request, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- p.r.SetIsolated(request, "other", true) }()
	for {
		ids, _, err := p.q.IsolatedNodes(ctx)
		if err != nil {
			p.r.alerts.mu.Unlock()
			t.Fatal(err)
		}
		if slices.Contains(ids, "other") {
			break
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // 让它停在等锁那里
	cancel()
	p.r.alerts.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !p.r.Isolated(ctx, p.nodeID) || !p.r.Isolated(ctx, "other") {
		t.Fatalf("请求取消后隔离失效：%v %v", p.r.Isolated(ctx, p.nodeID), p.r.Isolated(ctx, "other"))
	}

	// 隔离写进了数据库、重新加载却查询失败：原来的隔离保留，下次用到时再读，新隔离的节点随之生效。
	key[0] = 2
	if err := p.q.CreateNode(ctx, store.CreateNodeParams{ID: "third", Name: "third", MeshKey: key}); err != nil {
		t.Fatal(err)
	}
	if err := p.q.SetNodeIsolated(ctx, "third", true); err != nil {
		t.Fatal(err)
	}
	canceled, cancel2 := context.WithCancel(ctx)
	cancel2()
	p.r.ReloadIsolation(canceled)
	if !p.r.Isolated(canceled, p.nodeID) || !p.r.Isolated(canceled, "other") {
		t.Fatal("查询失败时不能清掉隔离状态")
	}
	if !p.r.Isolated(ctx, "third") {
		t.Fatal("查询失败以后应该再读，新隔离的节点要生效")
	}
}
