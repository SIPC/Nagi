package nodes

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/pkg/alert"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
)

type hook struct {
	mu  sync.Mutex
	got []map[string]any
}

func (h *hook) ServeHTTP(_ http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	m := map[string]any{}
	_ = json.Unmarshal(body, &m)
	h.mu.Lock()
	h.got = append(h.got, m)
	h.mu.Unlock()
}

func (h *hook) sent() []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]map[string]any(nil), h.got...)
}

// 2026-12-10 的情况：LA-001 断网，SG、HK、JP、雨云 2 秒内断开，17～66 秒后回来。各节点的失联阈值都没到，
// 多个节点同时断开要单独告警；2 个同时断开、或 3 个分散在 1 分钟里不算；全部回来并保持 60 秒后恢复。
func TestOfflineBurst(t *testing.T) {
	ctx := context.Background()
	alert.AllowLoopbackForTest(t)
	r, _ := newTestRegistry(t)
	h := &hook{}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	if err := r.SetAlertConfig(ctx, &nagiv1.AlertConfig{Channels: []*nagiv1.AlertChannel{{Id: "c", Type: "webhook", Url: srv.URL}}}); err != nil {
		t.Fatal(err)
	}
	names := map[string]string{"sg": "SG-001", "hk": "HK-001", "jp": "JP-001", "ryun": "雨云", "la": "LA-001"}
	t0 := time.Date(2026, 12, 10, 4, 30, 0, 0, time.UTC)
	check := func(at time.Time, want int, why string) {
		t.Helper()
		r.CheckOfflineBurst(ctx, at, names)
		if got := h.sent(); len(got) != want {
			t.Fatalf("%s：应该一共发了 %d 条，实际 %d 条：%v", why, want, len(got), got)
		}
	}

	// 3 个节点断开，但分散在 1 分钟里（每次相隔 25 秒，首尾 50 秒）：任何 30 秒里最多 2 个。
	r.nodeDropped("sg", t0)
	r.nodeDropped("hk", t0.Add(25*time.Second))
	r.nodeDropped("jp", t0.Add(50*time.Second))
	check(t0.Add(55*time.Second), 0, "3 个节点分散在 50 秒里，不算同时断开")
	for _, id := range []string{"sg", "hk", "jp"} {
		r.nodeBack(id)
	}

	t1 := t0.Add(10 * time.Minute)
	r.nodeDropped("sg", t1)
	r.nodeDropped("hk", t1.Add(time.Second))
	check(t1.Add(5*time.Second), 0, "2 个节点同时断开，不到 3 个")
	r.nodeDropped("jp", t1.Add(2*time.Second))
	r.nodeDropped("ryun", t1.Add(30*time.Second)) // 正好在 30 秒窗口的边上：算在里面
	check(t1.Add(31*time.Second), 1, "4 个节点 30 秒内断开")
	got := h.sent()[0]
	if got["rule"] != alert.RuleOfflineBurst || got["value"] != 4.0 || got["status"] != "firing" {
		t.Fatalf("告警内容：%v", got)
	}
	text, _ := got["text"].(string)
	if !strings.Contains(text, "4 个节点在 30 秒内同时和面板断开") || !strings.Contains(text, "HK-001、JP-001、SG-001、雨云") || strings.Contains(text, "LA-001") {
		t.Fatalf("文字应该写节点数和断开的节点：%q", text)
	}

	check(t1.Add(45*time.Second), 1, "还在告警，不重复发")
	r.nodeBack("sg")
	r.nodeBack("hk")
	r.nodeBack("jp")
	check(t1.Add(60*time.Second), 1, "雨云还没回来")
	r.nodeBack("ryun")
	check(t1.Add(96*time.Second), 1, "全部回来开始计时")
	check(t1.Add(150*time.Second), 1, "回来不满 60 秒")
	check(t1.Add(156*time.Second), 2, "全部回来 60 秒后恢复")
	if got := h.sent()[1]; got["status"] != "resolved" || got["key"] != "offline_burst" {
		t.Fatalf("应该恢复：%v", got)
	}

	// 关掉规则：再同时断开也不告警。
	p, _ := r.AlertPolicy(ctx)
	if _, err := r.SetAlertPolicy(ctx, &nagiv1.AlertPolicy{Rules: map[string]*nagiv1.AlertRule{alert.RuleOfflineBurst: {Enabled: new(false)}}}, p.GetRevision()); err != nil {
		t.Fatal(err)
	}
	t2 := t1.Add(time.Hour)
	for _, id := range []string{"sg", "hk", "jp"} {
		r.nodeDropped(id, t2)
	}
	check(t2.Add(time.Second), 2, "规则关掉以后不告警")
}

// 面板观察员：最多 2 个，跳过待批准、没认本面板、面板自带的（从本机连来）、旧版本（不认识 panel_watch）的节点，
// 同一个 /24 只挑一个。
func TestPanelWatchers(t *testing.T) {
	r, _ := newTestRegistry(t)
	add := func(id, ip string, pending, accepted bool) {
		r.conns[id] = &Conn{NodeID: id, remote: netip.MustParseAddr(ip), pending: pending, accepted: accepted,
			report: &nagiv1.ReportRequest{Node: &nagiv1.NodeInfo{PanelWatch: true}}}
	}
	r.conns["0-old"] = &Conn{NodeID: "0-old", remote: netip.MustParseAddr("198.51.100.1"), accepted: true,
		report: &nagiv1.ReportRequest{Node: &nagiv1.NodeInfo{}}} // v0.37.x：排在最前面、地址独立，但不认识 panel_watch
	add("a-local", "127.0.0.1", false, true)      // 面板自带的节点：和面板一起断
	add("b-pending", "198.51.100.9", true, false) // 待批准
	add("c-standby", "198.51.100.10", false, false)
	add("d-la", "203.0.113.5", false, true)
	add("e-la2", "203.0.113.200", false, true) // 和 d 同一个 /24（同一个机房出口）
	add("f-sg", "192.0.2.7", false, true)
	add("g-hk", "2001:db8::1", false, true)
	got := r.watchers()
	if len(got) != 2 || !got["d-la"] || !got["f-sg"] {
		t.Fatalf("应该挑 d-la 和 f-sg（不同 /24、跳过同一出口的 e-la2）：%v", got)
	}
	delete(r.conns, "d-la")
	if got := r.watchers(); len(got) != 2 || !got["e-la2"] || !got["f-sg"] {
		t.Fatalf("d-la 离线以后由 e-la2 接替：%v", got)
	}
}
