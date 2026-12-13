package api

import (
	"context"
	"net/http/cookiejar"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/SIPC/nagi/internal/pkg/logstore"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/proto/nagi/v1/nagiv1connect"
	"github.com/SIPC/nagi/internal/server/auth"
	"github.com/SIPC/nagi/internal/server/nodes"
	"github.com/SIPC/nagi/internal/server/standby"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestNodeLogQueryRequiresAdminAndNeverHidesMeshFailure(t *testing.T) {
	h := newAuditHarness(t)
	h.a.Nodes = nodes.NewRegistry(h.a.Q, h.a.Log, h.a.Sealer, nil)
	logs, err := logstore.Open(t.Context(), filepath.Join(t.TempDir(), "logs.db"), 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	h.a.Logs = logs
	logs.SetMigration(logstore.Migration{ID: "metrics", Phase: "copying", Completed: 2048, Total: 8193})
	if err := logs.Record(t.Context(), logstore.Event{Category: logstore.Runtime, Kind: "host.journal", Data: "local marker 20%"}); err != nil {
		t.Fatal(err)
	}
	copies, err := logs.OpenCopies(t.Context(), logstore.Config{RecentCapacityMiB: 16, RecentHours: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer copies.Close()
	h.a.Nodes.LogCopies = copies
	if _, err := copies.Receive(t.Context(), "offline-node", logstore.CopyBatch{Source: "s", Category: logstore.Audit, Through: 5, Events: []logstore.Event{{Seq: 5, Time: time.Now(), Category: logstore.Audit, Kind: "operation", Data: "copy survives"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := copies.Receive(t.Context(), "panel:fingerprint", logstore.CopyBatch{Source: "panel-source", Category: logstore.Audit, Through: 9, Events: []logstore.Event{{Seq: 9, Time: time.Now(), Category: logstore.Audit, Kind: "panel.operation", Data: "panel marker 20%"}}}); err != nil {
		t.Fatal(err)
	}
	auditor, err := h.a.Q.CreateRole(t.Context(), "audit-only", time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	if err := h.a.Q.SetRolePermissions(t.Context(), auditor, []string{"panel.audit"}); err != nil {
		t.Fatal(err)
	}
	for _, u := range []struct {
		name string
		role int64
		want connect.Code
	}{{"viewer", auth.ViewerRoleID, connect.CodePermissionDenied}, {"auditor", auditor, connect.CodePermissionDenied}, {"admin", auth.AdminRoleID, connect.CodeUnavailable}} {
		if _, err := h.a.Auth.CreateUser(t.Context(), u.name, "password-for-logs", u.role); err != nil {
			t.Fatal(err)
		}
		jar, _ := cookiejar.New(nil)
		hc := *h.srv.Client()
		hc.Jar = jar
		ac := nagiv1connect.NewAuthServiceClient(&hc, h.srv.URL)
		if _, err := ac.Login(t.Context(), connect.NewRequest(&nagiv1.LoginRequest{Username: u.name, Password: "password-for-logs"})); err != nil {
			t.Fatal(err)
		}
		lc := nagiv1connect.NewNodeLogServiceClient(&hc, h.srv.URL)
		local, localErr := lc.QueryNodeLogs(t.Context(), connect.NewRequest(&nagiv1.NodeLogQuery{PanelLocal: true, Query: &nagiv1.LogQuery{Search: "MARKER 20%", KindPrefix: "host."}}))
		if u.role != auth.AdminRoleID {
			if connect.CodeOf(localErr) != connect.CodePermissionDenied {
				t.Fatalf("local permissions: %v", localErr)
			}
		} else {
			if localErr != nil || local.Msg.GetRecentCopy() || len(local.Msg.GetEntries()) != 1 {
				t.Fatalf("local search: %v %v", local, localErr)
			}
			migrations := local.Msg.GetMigrations()
			if len(migrations) != 1 || migrations[0].GetPhase() != "copying" || migrations[0].GetCompleted() != 2048 || migrations[0].GetTotal() != 8193 {
				t.Fatalf("live migration progress lost: %v", migrations)
			}
			// A busy archive must not also block its own progress display.
			func() {
				entered, release := make(chan struct{}), make(chan struct{})
				defer close(release)
				go logs.WriteArchive(t.Context(), 2, 0, func() error {
					close(entered)
					<-release
					return nil
				})
				<-entered
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				progress, err := lc.QueryNodeLogs(ctx, connect.NewRequest(&nagiv1.NodeLogQuery{PanelLocal: true, Query: &nagiv1.LogQuery{MigrationsOnly: true, Limit: 1}}))
				if err != nil || len(progress.Msg.GetMigrations()) != 1 || progress.Msg.GetMigrations()[0].GetCompleted() != 2048 || len(progress.Msg.GetEntries()) != 0 {
					t.Fatalf("progress waited for the disk writer: %v %v", progress, err)
				}
			}()
			_, err := lc.QueryNodeLogs(t.Context(), connect.NewRequest(&nagiv1.NodeLogQuery{PanelLocal: true, Query: &nagiv1.LogQuery{Source: "replaced-source"}}))
			if connect.CodeOf(err) != connect.CodeFailedPrecondition {
				t.Fatalf("source replacement not detected: %v", err)
			}
		}
		if _, err := lc.QueryNodeLogs(t.Context(), connect.NewRequest(&nagiv1.NodeLogQuery{NodeId: "offline-node"})); connect.CodeOf(err) != u.want {
			t.Fatalf("%s: %v", u.name, err)
		}
		page, err := lc.QueryNodeLogs(t.Context(), connect.NewRequest(&nagiv1.NodeLogQuery{NodeId: "offline-node", RecentCopy: true, Query: &nagiv1.LogQuery{Category: logstore.Audit}}))
		if u.role != auth.AdminRoleID {
			if connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatalf("copy permissions: %v", err)
			}
		} else if err != nil || !page.Msg.GetRecentCopy() || len(page.Msg.GetEntries()) != 1 || page.Msg.GetNextAfter() != 5 || len(page.Msg.GetMigrations()) != 0 {
			t.Fatalf("explicit offline copy: %v %v", page, err)
		}
		panel, err := lc.QueryNodeLogs(t.Context(), connect.NewRequest(&nagiv1.NodeLogQuery{NodeId: "panel:fingerprint", RecentCopy: true, Query: &nagiv1.LogQuery{Category: logstore.Audit, Search: "MARKER 20%", KindPrefix: "panel."}}))
		if u.role != auth.AdminRoleID {
			if connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatalf("panel copy permissions: %v", err)
			}
		} else {
			if err != nil || panel.Msg.Source != "panel-source" || len(panel.Msg.Entries) != 1 || panel.Msg.Entries[0].Seq != 9 {
				t.Fatalf("panel identity or filters lost: %v %v", panel, err)
			}
			h.a.Panel = &PanelInfo{Standby: &standby.Client{}}
			_, err = lc.QueryNodeLogs(t.Context(), connect.NewRequest(&nagiv1.NodeLogQuery{NodeId: "offline-node"}))
			if connect.CodeOf(err) != connect.CodeUnavailable || !strings.Contains(err.Error(), "面板 mesh 没有启动") {
				t.Fatalf("standby query did not reach the mesh path: %v", err)
			}
			h.a.Panel = nil
		}
	}
	lc := nagiv1connect.NewNodeLogServiceClient(h.srv.Client(), h.srv.URL)
	if _, err := lc.QueryNodeLogs(t.Context(), connect.NewRequest(&nagiv1.NodeLogQuery{NodeId: "n1"})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("匿名查询没有被登录检查拦截: %v", err)
	}
}

// 节点明确不认识 LogService 才提示升级；其他 mesh 错误照原样报，不能被当成旧节点吞掉。
func TestLogErrorOnlyTreatsUnimplementedAsOutdated(t *testing.T) {
	a, _ := scopeTestAPI(t)
	err := a.logError("n2", status.Error(codes.Unimplemented, "unknown service nagi.v1.LogService"))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "版本过旧") || !strings.Contains(err.Error(), "b") {
		t.Fatalf("旧节点应提示升级：%v", err)
	}
	err = a.logError("n2", status.Error(codes.Unavailable, "connection refused"))
	if connect.CodeOf(err) != connect.CodeUnavailable || strings.Contains(err.Error(), "版本过旧") {
		t.Fatalf("新节点的 mesh 错误不能说成版本过旧：%v", err)
	}
}

// 离线节点的图表历史读面板近期副本里的指标样本，按前缀筛选、按步长合并；没有副本时照旧报离线。
func TestOfflineNodeMetricsFromRecentCopy(t *testing.T) {
	h := newAuditHarness(t)
	h.a.Nodes = nodes.NewRegistry(h.a.Q, h.a.Log, h.a.Sealer, nil)
	logs, err := logstore.Open(t.Context(), filepath.Join(t.TempDir(), "logs.db"), 32<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	copies, err := logs.OpenCopies(t.Context(), logstore.Config{RecentCapacityMiB: 16, RecentHours: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer copies.Close()
	h.a.Nodes.LogCopies = copies
	// 两次采样相隔一分钟，各自是数据块加结束标记，和节点 CaptureMetrics 发来的一样。
	t0 := time.Now().Add(-10 * time.Minute).Truncate(2 * time.Minute)
	sample := func(seq int64, at time.Time, cpu float64) []logstore.Event {
		return []logstore.Event{
			{Seq: seq, Time: at, Category: logstore.Metrics, Kind: "sample", Data: map[string]any{"interval_seconds": 60, "values": []map[string]any{{"series": "node:cpu", "value": cpu}, {"series": "node:cpu@0:user_percent", "value": 7}, {"series": "c:p1/web/web:cpu", "value": 99}}}},
			{Seq: seq + 1, Time: at, Category: logstore.Metrics, Kind: "sample.end", Data: map[string]any{"interval_seconds": 60, "points": 3, "chunks": 1}},
		}
	}
	events := append(sample(1, t0, 10), sample(3, t0.Add(time.Minute), 30)...)
	if _, err := copies.Receive(t.Context(), "offline-node", logstore.CopyBatch{Source: "s", Category: logstore.Metrics, Through: 4, Events: events}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.a.Auth.CreateUser(t.Context(), "admin", "password-for-metrics", auth.AdminRoleID); err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	hc := *h.srv.Client()
	hc.Jar = jar
	if _, err := nagiv1connect.NewAuthServiceClient(&hc, h.srv.URL).Login(t.Context(), connect.NewRequest(&nagiv1.LoginRequest{Username: "admin", Password: "password-for-metrics"})); err != nil {
		t.Fatal(err)
	}
	nc := nagiv1connect.NewNodeServiceClient(&hc, h.srv.URL)
	from := timestamppb.New(t0.Add(-time.Hour))
	raw, err := nc.QueryNodeMetrics(t.Context(), connect.NewRequest(&nagiv1.QueryNodeMetricsRequest{NodeId: "offline-node", Prefix: "node:", From: from, Names: []string{"node:cpu", "node:mem"}}))
	if err != nil {
		t.Fatal(err)
	}
	if s := raw.Msg.GetSeries(); len(s) != 1 || s[0].GetName() != "node:cpu" || len(s[0].GetValues()) != 2 || s[0].GetValues()[0] != 10 || s[0].GetValues()[1] != 30 || s[0].GetTimes()[1] != t0.Add(time.Minute).Unix() {
		t.Fatalf("raw history: %v", s)
	}
	merged, err := nc.QueryNodeMetrics(t.Context(), connect.NewRequest(&nagiv1.QueryNodeMetricsRequest{NodeId: "offline-node", Prefix: "node:", From: from, Step: 120}))
	if err != nil {
		t.Fatal(err)
	}
	if s := merged.Msg.GetSeries(); len(s) != 2 {
		t.Fatalf("without names the whole prefix: %v", s)
	}
	merged.Msg.Series = merged.Msg.Series[:1]
	if s := merged.Msg.GetSeries(); len(s) != 1 || len(s[0].GetValues()) != 1 || s[0].GetValues()[0] != 20 || s[0].GetTimes()[0] != t0.Unix() {
		t.Fatalf("aggregated history: %v", s)
	}
	if _, err := nc.QueryNodeMetrics(t.Context(), connect.NewRequest(&nagiv1.QueryNodeMetricsRequest{NodeId: "never-copied", Prefix: "node:", From: from})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("node without a copy should still report offline: %v", err)
	}
}
