package nodes

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/SIPC/nagi/internal/pkg/alert"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// 面板这边的网络问题（见 docs/monitoring.md#网络和面板）：
//   - 多个节点同时断开（offline_burst）：节点各自 60 秒的失联阈值之前，短时间内断开的节点数达到阈值就告警，
//     说明多半是面板所在机器的网络。2026-12-10 LA-001 断网时 4 个节点 2 秒内断开、17～66 秒后回来，没有任何告警。
//   - 面板观察员（MeshConfig.panel_watch）：面板自己断网时它的告警也发不出去，由几个节点替它看。

// burstWindow：这么短时间内断开的节点算「同时」断开。
const burstWindow = 30 * time.Second

// outages 记着最近断开的节点，判断多个节点同时断开。
type outages struct {
	mu      sync.Mutex
	dropped map[string]time.Time // 节点 ID → 断开时间（重新连上就删掉）
	firing  bool
	since   time.Time
	peak    float64
	names   []string
	back    time.Time // 全部重新连上的时间
	sent    time.Time
}

// nodeDropped 在节点的当前控制连接断开时调用（被同一节点的新连接顶替的不算）。
func (r *Registry) nodeDropped(nodeID string, at time.Time) {
	o := &r.outages
	o.mu.Lock()
	if o.dropped == nil {
		o.dropped = map[string]time.Time{}
	}
	o.dropped[nodeID] = at
	o.mu.Unlock()
}

// nodeBack 在节点连上时调用。
func (r *Registry) nodeBack(nodeID string) {
	o := &r.outages
	o.mu.Lock()
	delete(o.dropped, nodeID)
	o.mu.Unlock()
}

// CheckOfflineBurst 判断一轮多个节点同时断开（RunOfflineAlerts 每 15 秒调用一次，主面板才判断）。
// 断开的时间落在任意 30 秒窗口里的节点数（取最多的那个窗口）达到阈值时告警；这些节点都重新连上并保持
// recover_seconds 后恢复。节点被移除时从计数里去掉。
func (r *Registry) CheckOfflineBurst(ctx context.Context, now time.Time, exists map[string]string) {
	policy, err := r.AlertPolicy(ctx)
	if err != nil {
		return
	}
	rule := alert.Merge(policy.GetRules())[alert.RuleOfflineBurst]
	lang := alert.Language(policy.GetLanguage())
	o := &r.outages
	o.mu.Lock()
	var times []time.Time
	var ids []string
	for id, t := range o.dropped {
		if _, ok := exists[id]; !ok {
			delete(o.dropped, id)
			continue
		}
		times = append(times, t)
		ids = append(ids, id)
	}
	n, first := burstCount(times)
	var send *nagiv1.Alert
	base := func(status string) *nagiv1.Alert {
		th := rule.GetThreshold()
		return &nagiv1.Alert{Key: "offline_burst", Status: status, Rule: alert.RuleOfflineBurst, Language: lang, Time: timestamppb.New(now), Threshold: &th}
	}
	switch {
	case !alert.On(rule):
		if o.firing {
			send = base("ended")
			send.EndReason = "rule_disabled"
		}
		o.firing = false
	case !o.firing && n > 0 && float64(n) >= rule.GetThreshold():
		names := make([]string, 0, len(ids))
		for _, id := range ids {
			names = append(names, exists[id])
		}
		sort.Strings(names)
		o.firing, o.since, o.peak, o.names, o.back, o.sent = true, first, float64(n), names, time.Time{}, now
		v := float64(n)
		send = base("firing")
		send.Value = &v
		send.DurationSeconds = uint32(now.Sub(first) / time.Second)
		send.Message = burstNote(lang, names, first)
	case o.firing:
		o.peak = max(o.peak, float64(n))
		if len(times) > 0 {
			o.back = time.Time{}
			if every := time.Duration(rule.GetRepeatMinutes()) * time.Minute; every > 0 && now.Sub(o.sent) >= every {
				o.sent = now
				v := float64(len(times))
				send = base("firing")
				send.Value, send.Reminder = &v, true
				send.DurationSeconds = uint32(now.Sub(o.since) / time.Second)
				send.Message = burstNote(lang, o.names, o.since)
			}
			break
		}
		if o.back.IsZero() {
			o.back = now
		}
		if now.Sub(o.back) >= time.Duration(rule.GetRecoverSeconds())*time.Second {
			o.firing = false
			v, pk := 0.0, o.peak
			send = base("resolved")
			send.Value, send.Peak = &v, &pk
			send.DurationSeconds, send.RecoverSeconds = uint32(o.back.Sub(o.since)/time.Second), uint32(now.Sub(o.back)/time.Second)
		}
	}
	o.mu.Unlock()
	if send == nil {
		return
	}
	send.Title, _ = alert.Render(withLang(send, "zh-CN"))
	if send.Status == "ended" {
		if _, err := r.trackPanelAlert(ctx, send); err != nil {
			r.log.Warn("保存告警快照失败", "err", err)
		}
		return
	}
	r.sendLogged(ctx, send)
}

// burstCount 返回落在同一个 burstWindow 里的断开时间最多有几个，以及那个窗口里最早的时间。
func burstCount(times []time.Time) (int, time.Time) {
	slices.SortFunc(times, func(a, b time.Time) int { return a.Compare(b) })
	best, first := 0, time.Time{}
	j := 0
	for i := range times {
		for times[i].Sub(times[j]) > burstWindow {
			j++
		}
		if n := i - j + 1; n > best {
			best, first = n, times[j]
		}
	}
	return best, first
}

func burstNote(lang string, names []string, at time.Time) string {
	list := strings.Join(names, "、")
	if lang == "en" {
		list = strings.Join(names, ", ")
		return fmt.Sprintf("Disconnected: %s. First at %s. Check the network of the machine running the panel; each node's own offline alert still waits for its threshold.", list, at.Local().Format("15:04:05"))
	}
	return fmt.Sprintf("断开的节点：%s。最早 %s 断开。请检查面板所在机器的网络；各节点自己的失联告警仍按各自的阈值判断。", list, at.Local().Format("15:04:05"))
}

// ---- 面板观察员 ----

// maxWatchers：面板最多让这么多个节点观察它（各自都会发，同一次断网最多收到这么多条）。
const maxWatchers = 2

// watchers 挑出观察面板的节点：在线、已批准、不是面板自带的（和面板在同一台机器上，一起断）、
// 节点上报了 NodeInfo.panel_watch（旧版本的节点不认识 MeshConfig.panel_watch，挑了也不观察）；来源地址不同的 /24（IPv6 /48）各挑一个，
// 避免挑到和面板在同一个机房出口后面的两台。按节点 ID 排序，结果稳定（节点不会来回换）。
func (r *Registry) watchers() map[string]bool {
	r.mu.RLock()
	conns := make([]*Conn, 0, len(r.conns))
	for _, c := range r.conns {
		conns = append(conns, c)
	}
	r.mu.RUnlock()
	sort.Slice(conns, func(i, j int) bool { return conns[i].NodeID < conns[j].NodeID })
	out := map[string]bool{}
	seen := map[netip.Prefix]bool{}
	for _, c := range conns {
		if len(out) >= maxWatchers {
			break
		}
		ip, ok := c.Source()
		if !ok || c.Pending() || !c.trusted() || c.OwnEmbedded() || !c.LastReport().GetNode().GetPanelWatch() {
			continue
		}
		bits := 24
		if ip.Is6() && !ip.Is4In6() {
			bits = 48
		}
		p, err := ip.Unmap().Prefix(bits)
		if err != nil || seen[p] {
			continue
		}
		seen[p] = true
		out[c.NodeID] = true
	}
	return out
}
