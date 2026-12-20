package nodes

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/pkg/alert"
	"github.com/SIPC/nagi/internal/pkg/logstore"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestOfflineRecoveryDuringClusterRefresh(t *testing.T) {
	ctx := t.Context()
	p, _ := reportPanel(t)
	logs, err := logstore.Open(ctx, filepath.Join(t.TempDir(), "logs.db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	p.r.AlertLogs = logs
	p.r.AlertTerm.Store(7)
	p.r.Cluster = func() *nagiv1.PanelCluster { return &nagiv1.PanelCluster{Term: 7} }
	if _, err := p.r.trackPanelAlert(ctx, &nagiv1.Alert{Key: "offline:n", Status: "firing"}); err != nil {
		t.Fatal(err)
	}
	p.r.Cluster = func() *nagiv1.PanelCluster { return nil }
	p.r.AlertTerm.Store(8)
	if _, err := p.r.trackPanelAlert(ctx, &nagiv1.Alert{Key: "offline:n", Status: "resolved"}); err != nil {
		t.Fatal(err)
	}
	l, err := p.r.loadAlertLedger(ctx, "")
	if err != nil || l.Term != 8 || len(l.Current) != 0 || len(l.History) != 1 || l.History[0].Alert.Status != "resolved" {
		t.Fatalf("刷新期间恢复未落账：%+v，%v", l, err)
	}
}

func TestReportedAlertsPersistHandlingAndRecoveryOutsideBusinessDB(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var business *sql.DB
	p := newSessionPanelDB(t, func(d store.DBTX) store.DBTX { business = d.(*sql.DB); return d }, false)
	path := filepath.Join(t.TempDir(), "logs.db")
	logs, err := logstore.Open(ctx, path, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { logs.Close() }()
	p.r.AlertLogs = logs
	s := p.connect(t)
	defer s.sess.Close()
	source := &nagiv1.Alert{Key: "disk", Source: "source-one", Occurrence: "occurrence-secret-marker", Revision: 1, Status: "firing", Validity: "valid", Title: "Disk full", Message: "password=super-private-value", Since: timestamppb.Now()}
	report := func(rev uint64, current, history []*nagiv1.Alert) *nagiv1.ReportResponse {
		t.Helper()
		res, err := s.panel.Report(ctx, &nagiv1.ReportRequest{Alerts: &nagiv1.AlertSync{Source: source.Source, Revision: rev, Complete: true, Current: current, History: history}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := report(1, []*nagiv1.Alert{source}, nil)
	if len(res.AlertHandling) != 1 || res.AlertHandling[0].Alert.Key != "disk" {
		t.Fatalf("report snapshot not connected: %v", res)
	}
	if strings.Contains(res.AlertHandling[0].Alert.Message, "super-private-value") {
		t.Fatal("snapshot leaked credential")
	}
	req := &nagiv1.HandleAlertRequest{NodeId: p.nodeID, Key: source.Key, Occurrence: source.Occurrence, Action: "acknowledge"}
	a, err := p.r.HandleAlert(ctx, req, "user:42")
	if err != nil || !a.GetAcknowledged() || a.Alert.Status != "firing" {
		t.Fatalf("ack manufactured recovery: %v %v", a, err)
	}
	if _, err := p.r.HandleAlert(ctx, req, "user:43"); status.Code(err) != codes.Aborted {
		t.Fatalf("lost-update guard: %v", err)
	}
	req.Action, req.HandlingRevision, req.Conclusion = "conclusion", 1, "investigating password=another-private-value"
	if _, err := p.r.HandleAlert(ctx, req, "user:42"); err != nil {
		t.Fatal(err)
	}
	if err := logs.Close(); err != nil {
		t.Fatal(err)
	}
	logs, err = logstore.Open(ctx, path, 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	p.r.AlertLogs = logs
	res = report(1, []*nagiv1.Alert{source}, nil)
	if len(res.AlertHandling) != 1 || !res.AlertHandling[0].Acknowledged || res.AlertHandling[0].HandlingRevision != 2 || strings.Contains(res.AlertHandling[0].Conclusion, "another-private-value") {
		t.Fatalf("restart lost or exposed handling: %v", res)
	}
	terminal := proto.CloneOf(source)
	terminal.Status, terminal.EndReason, terminal.Revision = "resolved", "recovered", 2
	report(2, nil, []*nagiv1.Alert{terminal})
	report(1, []*nagiv1.Alert{source}, nil) // old reports cannot resurrect a recovered occurrence
	states, err := p.r.AlertStates(ctx, p.nodeID, true)
	if err != nil || len(states) != 1 || states[0].Alert.Status != "resolved" || !states[0].Acknowledged {
		t.Fatalf("recovery/ordering: %v %v", states, err)
	}
	// 基线进度：旧节点（不带 baselines_supported）算没上报过；新节点的完整快照整组替换，存在日志库里。
	if _, _, reported, err := p.r.AlertBaselines(ctx, p.nodeID); err != nil || reported {
		t.Fatalf("v0.37 node must be unsupported: %v %v", reported, err)
	}
	baseline := func(rev uint64, list ...*nagiv1.AlertBaseline) {
		t.Helper()
		if _, err := s.panel.Report(ctx, &nagiv1.ReportRequest{Alerts: &nagiv1.AlertSync{Source: source.Source, Revision: rev, Complete: true,
			BaselinesSupported: true, Baselines: list}}); err != nil {
			t.Fatal(err)
		}
	}
	baseline(3, &nagiv1.AlertBaseline{Rule: alert.RuleL4Surge, ProjectId: "p1", Subject: "tcp", RequiredSeconds: 21600, CollectedSeconds: 9000, Status: "building"},
		&nagiv1.AlertBaseline{Rule: alert.RuleTraffic, ProjectId: "p1", Subject: "web", Status: "ready"})
	baseline(4, &nagiv1.AlertBaseline{Rule: alert.RuleL4Surge, ProjectId: "p1", Subject: "tcp", RequiredSeconds: 21600, CollectedSeconds: 21600, Status: "ready"})
	if list, _, reported, err := p.r.AlertBaselines(ctx, p.nodeID); err != nil || !reported || len(list) != 1 || list[0].GetStatus() != "ready" {
		t.Fatalf("baselines must be replaced by the latest snapshot: %v %v %v", list, reported, err)
	}
	events, err := logs.Query(ctx, logstore.Filter{Category: logstore.Alert, KindPrefix: "alert.handled", Limit: 100})
	if err != nil || len(events) != 2 {
		t.Fatalf("handling history: %v %v", events, err)
	}
	rows, err := business.QueryContext(ctx, `SELECT value FROM settings UNION ALL SELECT COALESCE(CAST(info AS TEXT),'') FROM nodes`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(v, source.Occurrence) || strings.Contains(v, "investigating") {
			t.Fatal("alert history written to business DB")
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := business.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name NOT IN ('alert_node_overrides', 'alert_project_overrides', 'alert_container_overrides', 'alert_route_overrides') AND (name LIKE '%alert%' OR name GLOB 'log_*' OR name GLOB 'logs*' OR name LIKE '%audit%')`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("log tables in business DB: %d %v", count, err)
	}
}

func TestPanelAlertHandlingPersistsAndMuteDoesNotResolve(t *testing.T) {
	p := newSessionPanel(t)
	ctx := t.Context()
	logs, err := logstore.Open(ctx, filepath.Join(t.TempDir(), "logs.db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	p.r.AlertLogs = logs
	firing := &nagiv1.Alert{Key: "offline:n1", Status: "firing", Title: "Node offline"}
	if send, err := p.r.trackPanelAlert(ctx, firing); err != nil || !send {
		t.Fatal(send, err)
	}
	states, err := p.r.AlertStates(ctx, "", false)
	if err != nil || len(states) != 1 {
		t.Fatal(states, err)
	}
	a := states[0]
	_, err = p.r.HandleAlert(ctx, &nagiv1.HandleAlertRequest{Key: a.Alert.Key, Occurrence: a.Alert.Occurrence, Action: "silence", Until: timestamppb.New(time.Now().Add(time.Hour))}, "user:1")
	if err != nil {
		t.Fatal(err)
	}
	if send, err := p.r.trackPanelAlert(ctx, firing); err != nil || send {
		t.Fatalf("mute ignored: %v %v", send, err)
	}
	if _, err := p.r.HandleAlert(ctx, &nagiv1.HandleAlertRequest{Key: a.Alert.Key, Occurrence: a.Alert.Occurrence, HandlingRevision: 1, Action: "end"}, "user:1"); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("continuous detection manually hidden: %v", err)
	}
	ended := proto.CloneOf(firing)
	ended.Status = "resolved"
	if send, err := p.r.trackPanelAlert(ctx, ended); err != nil || !send {
		t.Fatalf("mute suppressed recovery: %v %v", send, err)
	}
	states, err = p.r.AlertStates(ctx, "", true)
	if err != nil || len(states) != 1 || states[0].Alert.EndReason != "recovered" || states[0].Alert.Occurrence != a.Alert.Occurrence {
		t.Fatal(states, err)
	}
	if _, err := p.r.trackPanelAlert(ctx, &nagiv1.Alert{Key: "security:event", Status: "firing", Title: "Security event"}); err != nil {
		t.Fatal(err)
	}
	states, err = p.r.AlertStates(ctx, "", false)
	if err != nil || len(states) != 1 {
		t.Fatal(states, err)
	}
	a = states[0]
	manual, err := p.r.HandleAlert(ctx, &nagiv1.HandleAlertRequest{Key: a.Alert.Key, Occurrence: a.Alert.Occurrence, Action: "end"}, "user:1")
	if err != nil || manual.Alert.Status != "ended" || manual.Alert.EndReason != "manual" {
		t.Fatalf("manual ending must not manufacture recovery: %v %v", manual, err)
	}
	states, err = p.r.AlertStates(ctx, "", false)
	if err != nil || len(states) != 0 {
		t.Fatalf("ended event still current: %v %v", states, err)
	}
}

// 一键清理：当前告警以 cleared 结束（不是恢复）并留在历史里；旧节点之后还在上报这一轮也不放回当前告警，
// 回给节点的处理状态带上 cleared_at（新节点据此结束）；节点的新一轮照常显示。按节点清理不动别的节点和面板的告警。
func TestClearAlertsEndsCurrentAndKeepsReportsFromReviving(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	p := newSessionPanel(t)
	logs, err := logstore.Open(ctx, filepath.Join(t.TempDir(), "logs.db"), 16<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	p.r.AlertLogs = logs
	s := p.connect(t)
	defer s.sess.Close()
	firing := &nagiv1.Alert{Key: "logstore_write", Rule: "logstore_write", Source: "src", Occurrence: "occ-1", Revision: 1, Status: "firing", Validity: "valid", Since: timestamppb.Now()}
	report := func(rev uint64, current ...*nagiv1.Alert) *nagiv1.ReportResponse {
		t.Helper()
		res, err := s.panel.Report(ctx, &nagiv1.ReportRequest{Alerts: &nagiv1.AlertSync{Source: "src", Revision: rev, Complete: true, Current: current}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	report(1, firing)
	if _, err := p.r.trackPanelAlert(ctx, &nagiv1.Alert{Key: "security:event", Status: "firing", Title: "panel event"}); err != nil {
		t.Fatal(err)
	}
	current := func(node string) []*nagiv1.AlertState {
		t.Helper()
		list, err := p.r.AlertStates(ctx, node, false)
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	if n, err := p.r.ClearAlerts(ctx, p.nodeID, false, "1"); err != nil || n != 1 {
		t.Fatalf("clear node: %d %v", n, err)
	}
	if len(current(p.nodeID)) != 0 || len(current("")) != 1 {
		t.Fatal("node clear must end only that node's alerts")
	}
	// v0.37.4 节点不认识 cleared_at，下一次快照还带着这一轮。
	again := proto.CloneOf(firing)
	again.Revision = 2
	res := report(2, again)
	if len(current(p.nodeID)) != 0 {
		t.Fatal("old node report revived a cleared occurrence")
	}
	if len(res.AlertHandling) != 1 || res.AlertHandling[0].ClearedAt == nil || res.AlertHandling[0].Alert.Occurrence != "occ-1" {
		t.Fatalf("node not told about the clear: %v", res.AlertHandling)
	}
	all, err := p.r.AlertStates(ctx, p.nodeID, true)
	if err != nil || len(all) != 1 || all[0].Alert.Status != "ended" || all[0].Alert.EndReason != "cleared" {
		t.Fatalf("cleared occurrence must stay in history as ended/cleared: %v %v", all, err)
	}
	next := &nagiv1.Alert{Key: "logstore_write", Rule: "logstore_write", Source: "src", Occurrence: "occ-2", Revision: 3, Status: "firing", Validity: "valid", Since: timestamppb.Now()}
	res = report(3, next)
	if list := current(p.nodeID); len(list) != 1 || list[0].Alert.Occurrence != "occ-2" || list[0].ClearedAt != nil {
		t.Fatalf("new occurrence after clear must show: %v", list)
	}
	if len(res.AlertHandling) != 1 || res.AlertHandling[0].Alert.Occurrence != "occ-2" {
		t.Fatalf("cleared entry must stop once the node no longer reports it: %v", res.AlertHandling)
	}
	if n, err := p.r.ClearAlerts(ctx, "", false, "1"); err != nil || n != 2 || len(current("")) != 0 || len(current(p.nodeID)) != 0 {
		t.Fatalf("clear all: %d %v", n, err)
	}
	events, err := logs.Query(ctx, logstore.Filter{Category: logstore.Alert, KindPrefix: "alert.cleared", Limit: 10})
	if err != nil || len(events) != 3 {
		t.Fatalf("each cleared ledger must be logged: %v %v", events, err)
	}
}

// 清理标记不随 200 条历史淘汰，也不因面板重启丢失（安全审查 A1）：旧节点（不认识 cleared_at）一直上报被清理的
// 那一轮，同时又有 200 条更新的结束记录把它挤出 History 后，这一轮仍不回到当前告警，回给节点的处理状态仍带
// cleared_at；来源在完整快照里不再上报这一轮后，标记删掉，同一轮次再出现就照常显示。
func TestClearedMarkerSurvivesHistoryEvictionAndRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	p := newSessionPanel(t)
	path := filepath.Join(t.TempDir(), "logs.db")
	logs, err := logstore.Open(ctx, path, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { logs.Close() }()
	p.r.AlertLogs = logs
	s := p.connect(t)
	defer s.sess.Close()
	report := func(rev uint64, current, history []*nagiv1.Alert) *nagiv1.ReportResponse {
		t.Helper()
		res, err := s.panel.Report(ctx, &nagiv1.ReportRequest{Alerts: &nagiv1.AlertSync{Source: "src", Revision: rev, Complete: true, Current: current, History: history}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	occ := &nagiv1.Alert{Key: "logstore_write", Rule: "logstore_write", Source: "src", Occurrence: "occ-1", Revision: 1, Status: "firing", Validity: "valid", Since: timestamppb.Now()}
	// expectCleared：这一轮不在当前告警里，回给节点的处理状态里有且只有一条它，带 cleared_at。
	expectCleared := func(step string, res *nagiv1.ReportResponse) {
		t.Helper()
		if cur, err := p.r.AlertStates(ctx, p.nodeID, false); err != nil || len(cur) != 0 {
			t.Fatalf("%s: cleared occurrence back in current: %v %v", step, cur, err)
		}
		n := 0
		for _, a := range res.AlertHandling {
			if a.Alert.Occurrence == "occ-1" {
				n++
				if a.ClearedAt == nil || a.Alert.Status == "firing" {
					t.Fatalf("%s: node not told about the clear: %v", step, a)
				}
			}
		}
		if n != 1 {
			t.Fatalf("%s: want exactly one handling entry for occ-1, got %v", step, res.AlertHandling)
		}
	}
	report(1, []*nagiv1.Alert{occ}, nil)
	if n, err := p.r.ClearAlerts(ctx, p.nodeID, false, "1"); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	expectCleared("old node re-reports", report(2, []*nagiv1.Alert{occ}, nil))
	var hist []*nagiv1.Alert
	for i := range 200 {
		hist = append(hist, &nagiv1.Alert{Key: fmt.Sprintf("kernel_oom:%d", i), Rule: "kernel_oom", Source: "src", Occurrence: fmt.Sprintf("h-%d", i), Revision: uint64(3 + i), Status: "resolved", EndReason: "recovered", Validity: "valid", Since: timestamppb.Now()})
	}
	expectCleared("200 newer history entries", report(202, []*nagiv1.Alert{occ}, hist))
	all, err := p.r.AlertStates(ctx, p.nodeID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range all {
		if a.Alert.Occurrence == "occ-1" {
			t.Fatalf("test setup: occ-1 should have been evicted from History: %v", a)
		}
	}
	expectCleared("after eviction", report(203, []*nagiv1.Alert{occ}, nil))
	if err := logs.Close(); err != nil {
		t.Fatal(err)
	}
	if logs, err = logstore.Open(ctx, path, 64<<20); err != nil {
		t.Fatal(err)
	}
	p.r.AlertLogs = logs
	expectCleared("after panel restart", report(204, []*nagiv1.Alert{occ}, nil))
	// 新节点收到 cleared_at 后自己以 cleared 结束并上报终态：不在历史里重复记一条，也不回到当前告警。
	ended := proto.CloneOf(occ)
	ended.Status, ended.EndReason, ended.Revision = "ended", "cleared", 205
	report(205, nil, []*nagiv1.Alert{ended})
	if all, err := p.r.AlertStates(ctx, p.nodeID, true); err != nil || len(all) != 200 {
		t.Fatalf("node's own cleared terminal duplicated or lost: %d %v", len(all), err)
	}
	// 来源不再上报这一轮，标记删掉（不会一直积累）；同一个键的新一轮照常显示，回给节点的不带 cleared_at。
	p.r.alerts.mu.Lock()
	l, err := p.r.loadAlertLedger(ctx, p.nodeID)
	p.r.alerts.mu.Unlock()
	if err != nil || len(l.Cleared) != 0 {
		t.Fatalf("marker must be dropped once the source stops reporting the occurrence: %v %v", l.Cleared, err)
	}
	next := proto.CloneOf(occ)
	next.Occurrence, next.Revision = "occ-2", 206
	if res := report(206, []*nagiv1.Alert{next}, nil); len(res.AlertHandling) != 1 || res.AlertHandling[0].ClearedAt != nil || res.AlertHandling[0].Alert.Occurrence != "occ-2" {
		t.Fatalf("new occurrence after the clear must show normally: %v", res.AlertHandling)
	}
}

// 22cdfe56 写的账本只在 History 里有清理记录（没有 Cleared）：升级面板后旧节点照常上报这一轮时补进 Cleared，
// 之后被 200 条更新的历史挤出 History 也不回到当前告警。
func TestClearedMarkerMigratesFromHistoryOnlyLedger(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	p := newSessionPanel(t)
	logs, err := logstore.Open(ctx, filepath.Join(t.TempDir(), "logs.db"), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	p.r.AlertLogs = logs
	s := p.connect(t)
	defer s.sess.Close()
	report := func(rev uint64, current, history []*nagiv1.Alert) {
		t.Helper()
		if _, err := s.panel.Report(ctx, &nagiv1.ReportRequest{Alerts: &nagiv1.AlertSync{Source: "src", Revision: rev, Complete: true, Current: current, History: history}}); err != nil {
			t.Fatal(err)
		}
	}
	occ := &nagiv1.Alert{Key: "logstore_write", Rule: "logstore_write", Source: "src", Occurrence: "occ-1", Revision: 1, Status: "firing", Validity: "valid", Since: timestamppb.Now()}
	report(1, []*nagiv1.Alert{occ}, nil)
	if _, err := p.r.ClearAlerts(ctx, p.nodeID, false, "1"); err != nil {
		t.Fatal(err)
	}
	p.r.alerts.mu.Lock()
	l, err := p.r.loadAlertLedger(ctx, p.nodeID)
	if err == nil {
		l.Cleared = nil // 22cdfe56 的账本
		err = p.r.saveAlertLedger(ctx, p.nodeID, l, logstore.Event{Kind: "test"})
	}
	p.r.alerts.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	report(2, []*nagiv1.Alert{occ}, nil)
	var hist []*nagiv1.Alert
	for i := range 200 {
		hist = append(hist, &nagiv1.Alert{Key: fmt.Sprintf("kernel_oom:%d", i), Rule: "kernel_oom", Source: "src", Occurrence: fmt.Sprintf("h-%d", i), Revision: uint64(3 + i), Status: "resolved", EndReason: "recovered", Validity: "valid", Since: timestamppb.Now()})
	}
	report(202, []*nagiv1.Alert{occ}, hist)
	report(203, []*nagiv1.Alert{occ}, nil)
	if cur, err := p.r.AlertStates(ctx, p.nodeID, false); err != nil || len(cur) != 0 {
		t.Fatalf("history-only clear from 22cdfe56 lost after eviction: %v %v", cur, err)
	}
}
