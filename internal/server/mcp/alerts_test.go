package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/SIPC/nagi/internal/pkg/alert"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/proto/nagi/v1/nagiv1connect"
	"github.com/SIPC/nagi/internal/server/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type fakeAlertRules struct {
	nagiv1connect.UnimplementedAlertServiceHandler
	policy *nagiv1.AlertPolicy
}

func (f *fakeAlertRules) GetAlertRules(context.Context, *connect.Request[nagiv1.GetAlertRulesRequest]) (*connect.Response[nagiv1.GetAlertRulesResponse], error) {
	out := &nagiv1.GetAlertRulesResponse{Policy: f.policy}
	for _, d := range alert.Defs {
		out.Defs = append(out.Defs, &nagiv1.AlertRuleDef{Name: d.Name, Node: d.Node, Route: d.Route, Panel: d.Panel, Unit: d.Unit, Fields: d.Fields})
	}
	return connect.NewResponse(out), nil
}

// get_alert_rules：MCP 能看到 设置 → 告警 里的所有规则，包括新加的网络和面板规则；值是内置默认值盖上全局设置。
func TestGetAlertRules(t *testing.T) {
	th := 50.0
	f := &fakeAlertRules{policy: &nagiv1.AlertPolicy{Rules: map[string]*nagiv1.AlertRule{
		alert.RuleSYNCookies: {Threshold: &th}, alert.RuleUDPErrors: {Enabled: new(false)}}}}
	mux := http.NewServeMux()
	mux.Handle(nagiv1connect.NewAlertServiceHandler(f))
	h := &handler{clients: clients{alerts: nagiv1connect.NewAlertServiceClient(&http.Client{Transport: inProcess{mux}}, "http://nagi.internal")}}
	c := &call{ctx: context.Background(), u: auth.User{ID: 1, Role: auth.RoleAdmin, TokenID: 1}, h: h, req: &mcp.CallToolRequest{}}
	res, err := toolGetAlertRules(c, empty{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res)
	var got struct {
		Rules []struct {
			Name           string   `json:"name"`
			Scope          string   `json:"scope"`
			Enabled        bool     `json:"enabled"`
			Unit           string   `json:"unit"`
			Threshold      *float64 `json:"threshold"`
			ForSeconds     *uint32  `json:"for_seconds"`
			MinRequests    *float64 `json:"min_requests"`
			RecoverSeconds *uint32  `json:"recover_seconds"`
		} `json:"rules"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	byName := map[string]int{}
	for i, r := range got.Rules {
		byName[r.Name] = i
	}
	if len(got.Rules) != len(alert.Defs) {
		t.Fatalf("应该列出所有 %d 条规则，实际 %d 条", len(alert.Defs), len(got.Rules))
	}
	rule := func(name string) int {
		i, ok := byName[name]
		if !ok {
			t.Fatalf("没有规则 %s", name)
		}
		return i
	}
	if r := got.Rules[rule(alert.RuleSYNCookies)]; r.Scope != "node" || !r.Enabled || r.Unit != "per_second" || *r.Threshold != 50 || *r.ForSeconds != 60 {
		t.Errorf("syn_cookies：全局把阈值改成 50，持续时间沿用默认 60 秒：%+v", r)
	}
	if r := got.Rules[rule(alert.RuleUDPErrors)]; r.Enabled {
		t.Errorf("udp_errors 全局关掉了：%+v", r)
	}
	if r := got.Rules[rule(alert.RuleNetRxSurge)]; *r.Threshold != 10 || *r.MinRequests != 50 || *r.ForSeconds != 180 {
		t.Errorf("net_rx_surge 默认 10 倍、50 Mbit/s 下限、持续 3 分钟：%+v", r)
	}
	if r := got.Rules[rule(alert.RuleOfflineBurst)]; r.Scope != "panel" || *r.Threshold != 3 || r.ForSeconds != nil {
		t.Errorf("offline_burst 是面板规则，3 个节点，没有持续时间字段：%+v", r)
	}
	if r := got.Rules[rule(alert.RulePanelUnreachable)]; r.Scope != "node" || *r.Threshold != 60 || *r.RecoverSeconds != 60 {
		t.Errorf("panel_unreachable 默认 60 秒：%+v", r)
	}
	if r := got.Rules[rule(alert.RuleNIC)]; !r.Enabled {
		t.Errorf("网卡错误默认打开：%+v", r)
	}
}
