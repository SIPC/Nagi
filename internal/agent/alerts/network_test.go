package alerts

import (
	"context"
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/agent/metrics"
	"github.com/SIPC/nagi/internal/pkg/alert"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
)

// nodeNet 是节点网卡最近 span 的样本，每 10 秒一个：入站字节/秒、收包/秒。
func nodeNet(now time.Time, span time.Duration, rx, pps float64) map[string][]metrics.Point {
	now = now.Truncate(metrics.Interval)
	out := map[string][]metrics.Point{}
	for t := now.Add(-span + metrics.Interval); !t.After(now); t = t.Add(metrics.Interval) {
		out["node:net_rx"] = append(out["node:net_rx"], metrics.Point{Time: t, Value: rx})
		out["node:net_rx_packets"] = append(out["node:net_rx_packets"], metrics.Point{Time: t, Value: pps})
	}
	return out
}

// 入站带宽突增：要 6 小时基线；倍数够了但没到 50 Mbit/s 下限不算（家用服务平时几十 KB/s，几倍的波动很常见）；
// 下限按 Mbit/s 比，不是字节/秒；超过要持续 3 分钟。包速率是另一条规则，单独判断。
func TestNodeInboundSurge(t *testing.T) {
	h := newHarness(t, nil)
	h.e.metrics = ranged{h.o}
	history := 5 * time.Hour
	rx, pps := 100e3, 300.0 // 过去：100 KB/s（0.8 Mbit/s）、300 包/秒，和 HK-001 平时的量级一样
	h.routes = func(now time.Time) map[string][]metrics.Point {
		d := nodeNet(now.Add(-alert.ErrorWindowDefault), history, 100e3, 300)
		for k, v := range nodeNet(now, alert.ErrorWindowDefault, rx, pps) {
			d[k] = append(d[k], v...)
		}
		return d
	}
	rx = 8e6 // 64 Mbit/s，是基线的 80 倍
	h.feed(nil, 10)
	h.expect(0, "基线只有 5 小时，不判断")
	if b := h.e.Baselines(); len(b) != 2 || b[0].GetStatus() != "building" || b[0].GetRequiredSeconds() != 6*3600 {
		t.Fatalf("两条网卡规则应该都在建立基线：%v", b)
	}

	history = 7 * time.Hour
	h.e.load.netBaseAt = time.Time{}
	rx = 5e6 // 40 Mbit/s：50 倍，但不到 50 Mbit/s 下限。下限误按字节/秒比（5e6 > 50）就会告警
	h.feed(nil, 10)
	h.expect(0, "倍数够了但不到 50 Mbit/s")

	rx = 8e6 // 64 Mbit/s
	h.feed(nil, 6)
	h.expect(0, "超过不满 3 分钟")
	h.feed(nil, 1)
	h.expect(1, "64 Mbit/s 是基线的 80 倍，持续 3 分钟")
	h.expectText("🔴 节点入站带宽（相对过去 24 小时平均） 80 倍，超过 10 倍", "现在入站 64 Mbit/s", "过去 24 小时平均 0.8 Mbit/s")
	if got := h.last(); got["rule"] != alert.RuleNetRxSurge || got["key"] != alert.RuleNetRxSurge {
		t.Fatalf("规则和键：%v", got)
	}

	rx = 2e5 // 回到基线 2 倍，低于恢复阈值 3 倍
	h.feed(nil, 10)
	h.expect(1, "恢复不满 5 分钟")
	h.feed(nil, 1)
	h.expect(2, "低于基线 3 倍保持 5 分钟后恢复")
	if h.last()["status"] != "resolved" {
		t.Fatalf("应该恢复：%v", h.last())
	}

	// 包速率：小包的 SYN flood 带宽不高、包很多。40000 包/秒是基线的 133 倍、超过 30000 下限；
	// 带宽只有 2.4 MB/s（19 Mbit/s），不会让带宽规则一起告警。
	rx, pps = 2.4e6, 40000
	h.feed(nil, 7)
	h.expect(3, "包速率突增单独告警")
	if got := h.last(); got["rule"] != alert.RuleNetPPSSurge {
		t.Fatalf("应该是包速率规则：%v", got)
	}
}

// 内核计数器按每秒增量判断：累计值本身再大也不告警（LA-001 的 ListenDrops 累计 37123）；
// 计数器回退（节点重启）的那一轮不算；UDP 两种错误加起来。
func TestKernelCounterRates(t *testing.T) {
	h := newHarness(t, nil)
	cookies, drops, udpIn, udpBuf := 0.0, 37123.0, 276.0, 32.0
	latest := func() map[string]float64 {
		return map[string]float64{"node:transport:syn_cookies_sent": cookies, "node:transport:listen_drops": drops,
			"node:transport:udp_input_errors": udpIn, "node:transport:udp_receive_buffer_errors": udpBuf}
	}
	step := func(n int, dCookies, dDrops, dUDP float64) {
		for range n {
			cookies, drops, udpIn = cookies+dCookies*30, drops+dDrops*30, udpIn+dUDP*30
			h.feed(latest(), 1)
		}
	}
	step(10, 0, 0, 0)
	h.expect(0, "累计值很大但不再增长")

	step(2, 9, 19, 199) // 每秒都差一点没到阈值（10、20、200）
	h.expect(0, "都在阈值以下")

	step(2, 11, 0, 0) // 每秒 11 个 SYN cookie：第一轮开始计时，第二轮 30 秒
	h.expect(0, "SYN cookie 超过不满 1 分钟")
	step(1, 11, 0, 0)
	h.expect(1, "SYN cookie 每秒 11 个持续 1 分钟")
	h.expectText("🔴 SYN cookie 发送（SYN 队列已满，可能是 SYN flood） 每秒 11 次，超过 每秒 10 次")

	cookies = 0 // 节点重启，计数器从 0 开始：这一轮不算，不会当成负数或巨大的增量
	h.feed(latest(), 1)
	step(10, 0, 0, 0)
	h.expect(1, "计数器回退以后不再增长，还在恢复计时")
	step(1, 0, 0, 0)
	h.expect(2, "不再增长 5 分钟后恢复")

	// UDP：输入错误每秒 150 + 缓冲区错误每秒 60 = 210，单看哪一种都不到 200。
	for range 3 {
		udpIn, udpBuf = udpIn+150*30, udpBuf+60*30
		h.feed(latest(), 1)
	}
	h.expect(3, "两种 UDP 错误加起来超过 200")
	if got := h.last(); got["rule"] != alert.RuleUDPErrors || got["value"] != 210.0 {
		t.Fatalf("UDP 错误：%v", got)
	}
}

// 网卡错误默认打开；新规则都能关掉，关掉时进行中的告警以 rule_disabled 结束、不发恢复。
func TestNetworkRulesDefaultsAndSwitches(t *testing.T) {
	b := alert.Builtin()
	for _, r := range []string{alert.RuleNIC, alert.RuleNetRxSurge, alert.RuleNetPPSSurge, alert.RuleSYNCookies, alert.RuleListenDrops, alert.RuleUDPErrors, alert.RulePanelUnreachable, alert.RuleOfflineBurst} {
		if !b[r].GetEnabled() {
			t.Errorf("%s 应该默认打开", r)
		}
	}
	h := newHarness(t, nil)
	drops := 0.0
	for range 4 {
		drops += 100 * 30
		h.feed(map[string]float64{"node:transport:listen_drops": drops}, 1)
	}
	h.expect(1, "监听队列溢出每秒 100 个")
	h.policy(&nagiv1.AlertPolicy{Rules: map[string]*nagiv1.AlertRule{alert.RuleListenDrops: {Enabled: on(false)}}})
	drops += 100 * 30
	h.feed(map[string]float64{"node:transport:listen_drops": drops}, 1)
	h.expect(1, "关掉规则不发通知")
	if s := h.e.Snapshot(); len(s.GetCurrent()) != 0 || len(s.GetHistory()) != 1 || s.GetHistory()[0].GetEndReason() != "rule_disabled" {
		t.Fatalf("关掉以后应该以 rule_disabled 结束：%v", s)
	}
}

// 面板不可达的事实带着已经连不上多久：到了阈值（Bad）就告警，不再按状态机另等一遍阈值；通知写真实的时长。
func TestPanelUnreachableFact(t *testing.T) {
	h := newHarness(t, nil)
	var down float64
	bad := false
	h.e.Probes = func(context.Context, time.Time) []Fact {
		f := Fact{Key: "panel_unreachable:abc", Rule: alert.RulePanelUnreachable, Subject: "panel.example:7443", Value: down, HasValue: true, Judged: true}
		f.Bad, f.Good = bad, !bad && down < 45
		return []Fact{f}
	}
	down, bad = 75, true
	h.feed(nil, 1)
	h.expect(1, "面板连不上 75 秒，超过 60 秒阈值，立即告警")
	h.expectText("🔴 节点连不上面板 panel.example:7443 已 1 分钟 15 秒（节点之间的网络正常）", "节点：node1")
	down, bad = 10, false
	h.feed(nil, 1)
	h.expect(1, "连上不满 60 秒")
	h.feed(nil, 2)
	h.expect(2, "连上并保持 60 秒后恢复")
	h.expectText("✅ 已恢复：节点已重新连上面板 panel.example:7443")
}
