package alerts

import (
	"context"
	"math"
	"time"

	"github.com/SIPC/nagi/internal/agent/metrics"
	"github.com/SIPC/nagi/internal/pkg/alert"
)

// 节点网络的规则（见 docs/monitoring.md#网络和面板）：直接打 IP 的流量（没映射的端口、SYN flood、随机端口 UDP）
// 不经过 Caddy，按映射的统计看不到，只能看整台节点。每条规则只看一个信号：
//   - net_rx_surge、net_pps_surge：物理网卡入站带宽、包速率的 1 分钟平均和过去 24 小时平均比，同时要超过绝对下限；
//   - syn_cookies、listen_drops、udp_errors：内核计数器每秒的增量（采样间隔里的平均）。

// NetBaselineRequired：网卡突增要至少这么多小时的样本才判断（和 L4 新连接突增一样）。
const NetBaselineRequired = 6 * time.Hour

// netSeries 是网卡突增规则看的序列：带宽（字节/秒，按 Mbit/s 比下限）、包速率（包/秒）。
var netSeries = map[string]string{alert.RuleNetRxSurge: "node:net_rx", alert.RuleNetPPSSurge: "node:net_rx_packets"}

// counterSeries 是按每秒增量判断的规则用的累计计数器（来自 metrics.NodeDetails），UDP 把几种收包错误加起来。
var counterSeries = map[string][]string{
	alert.RuleSYNCookies:  {"node:transport:syn_cookies_sent"},
	alert.RuleListenDrops: {"node:transport:listen_drops"},
	alert.RuleUDPErrors:   {"node:transport:udp_input_errors", "node:transport:udp_receive_buffer_errors"},
}

// counterSample 是累计计数器上一次的值。
type counterSample struct {
	at    time.Time
	value float64
}

// computeNetBaselines 算网卡的 24 小时基线（不含最近 5 分钟，和映射的基线一样）。
func (e *Engine) computeNetBaselines(ctx context.Context, now time.Time) map[string]routeBaseline {
	data, err := e.metrics.Query(ctx, "node:net_rx", now.Add(-baselineWindow), now.Add(-alert.ErrorWindowDefault))
	if err != nil {
		return nil
	}
	out := map[string]routeBaseline{}
	for rule, series := range netSeries {
		points := data[series]
		if len(points) == 0 {
			continue
		}
		var sum float64
		for _, p := range points {
			sum += p.Value
		}
		b := routeBaseline{rate: sum / float64(len(points)), collected: time.Duration(len(points)) * metrics.Interval, last: points[len(points)-1].Time}
		b.ready = b.rate > 0 && b.collected >= NetBaselineRequired
		out[rule] = b
	}
	return out
}

// netWindow 是 [now-span, now] 里一条序列的平均值；样本断档或不新鲜时 ok 为 false（缺数据）。
func netWindow(points []metrics.Point, now time.Time, span time.Duration) (float64, bool) {
	previous := now.Add(-span)
	var sum float64
	n := 0
	for _, p := range points {
		if p.Time.Before(previous) || p.Time.After(now) || p.Time.Sub(previous) > 3*metrics.Interval || p.Value < 0 || math.IsNaN(p.Value) || math.IsInf(p.Value, 0) {
			return 0, false
		}
		sum += p.Value
		n++
		previous = p.Time
	}
	if n == 0 || now.Sub(previous) > 3*metrics.Interval {
		return 0, false
	}
	return sum / float64(n), true
}

// observeNetwork 判断节点网络的规则。调用方不持有 e.mu。
func (e *Engine) observeNetwork(ctx context.Context, now time.Time, latest map[string]float64, out map[string]*obs) {
	e.mu.Lock()
	node := e.nodeRules()
	refresh := now.Sub(e.load.netBaseAt) >= baselineRefresh
	e.mu.Unlock()
	var base map[string]routeBaseline
	if refresh {
		base = e.computeNetBaselines(ctx, now)
	}
	e.mu.Lock()
	if refresh && base != nil {
		e.load.netBase, e.load.netBaseAt = base, now
	}
	base = e.load.netBase
	e.observeCounters(now, latest, node, out)
	e.mu.Unlock()

	cache := map[time.Duration]map[string][]metrics.Point{}
	for rule, series := range netSeries {
		r := node.get(rule)
		o := &obs{rule: rule, set: node}
		b, ok := base[rule]
		if !ok || !b.ready {
			// 基线不足：不判断（当缺数据）；规则关掉时照样结束。
			if !alert.On(r) {
				o.disabled = true
				out[rule] = o
			}
			continue
		}
		span := time.Duration(max(1, r.GetWindowMinutes())) * time.Minute
		data, ok := cache[span]
		if !ok {
			data, _ = e.metrics.Query(ctx, "node:net_rx", now.Add(-span), now)
			cache[span] = data
		}
		rate, ok := netWindow(data[series], now, span)
		if !ok {
			continue
		}
		threshold(o, rate/b.rate)
		floor := r.GetMinRequests()
		if rule == alert.RuleNetRxSurge {
			floor *= 1e6 / 8 // 下限按 Mbit/s 填
		}
		if rate <= floor { // 没到下限不算突增；回到下限以下也算恢复
			o.bad, o.good = false, true
		}
		o.message = netRateNote(node.lang, rule, rate, b.rate)
		out[rule] = o
	}
}

// observeCounters 把累计计数器换成每秒增量判断。计数器回退（节点重启、网卡重置）或断档的那一轮不算。调用方持有 e.mu。
func (e *Engine) observeCounters(now time.Time, latest map[string]float64, node ruleSet, out map[string]*obs) {
	if e.load.counters == nil {
		e.load.counters = map[string]counterSample{}
	}
	for rule, series := range counterSeries {
		var total float64
		have := false
		for _, s := range series {
			if v, ok := latest[s]; ok {
				total += v
				have = true
			}
		}
		if !have {
			delete(e.load.counters, rule)
			if !node.on(rule) {
				out[rule] = &obs{rule: rule, set: node, disabled: true}
			}
			continue
		}
		prev, ok := e.load.counters[rule]
		e.load.counters[rule] = counterSample{at: now, value: total}
		elapsed := now.Sub(prev.at).Seconds()
		if !ok || total < prev.value || elapsed <= 0 || elapsed > 90 {
			continue
		}
		out[rule] = threshold(&obs{rule: rule, set: node}, (total-prev.value)/elapsed)
	}
}

func netRateNote(lang, rule string, rate, base float64) string {
	if rule == alert.RuleNetRxSurge {
		if lang == "en" {
			return "Now " + alert.Num(rate*8/1e6) + " Mbit/s inbound, 24 h average " + alert.Num(base*8/1e6) + " Mbit/s"
		}
		return "现在入站 " + alert.Num(rate*8/1e6) + " Mbit/s，过去 24 小时平均 " + alert.Num(base*8/1e6) + " Mbit/s"
	}
	if lang == "en" {
		return "Now " + alert.Num(rate) + " packets/s inbound, 24 h average " + alert.Num(base) + "/s"
	}
	return "现在每秒收 " + alert.Num(rate) + " 个包，过去 24 小时平均每秒 " + alert.Num(base) + " 个"
}

// netBaselines 是网卡突增的基线进度（随告警快照上报，和映射的基线一起显示）。调用方持有 e.mu。
func (e *Engine) netBaselines(add func(rule, project, subject string, required, collected time.Duration, last time.Time, ready bool, rate float64)) {
	node := e.nodeRules()
	for rule, b := range e.load.netBase {
		if node.on(rule) {
			add(rule, "", "", NetBaselineRequired, b.collected, b.last, b.ready, b.rate)
		}
	}
}
