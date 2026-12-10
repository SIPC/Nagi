package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/SIPC/nagi/internal/agent/alerts"
	"github.com/SIPC/nagi/internal/pkg/alert"
)

// 面板不可达（见 docs/monitoring.md#面板不可达）：面板所在的机器断网时，面板自己的告警（节点失联等）也发不出去。
// 面板在 MeshConfig.panel_watch 里指定少数几个节点当观察员；观察员连不上这个面板超过阈值、同时经 mesh 直连
// 还能联系到别的节点（说明不是自己断网）时，用自己保存的告警渠道直接发「面板不可达」，面板回来后发恢复。
//
// 不新开探测连接：节点本来就一直连着面板、断了每 1～10 秒重连，这里只看最近一次成功上报的时间。

// panelWatch 记着每个面板最近一次成功上报的时间和它是否让本节点观察。watch 写盘（identity/panel-watch.json）：
// 节点重启时面板正好不在，也照样观察。
type panelWatch struct {
	mu    sync.Mutex
	file  string
	ok    map[string]time.Time // 面板指纹 → 最近一次成功上报
	watch map[string]bool      // 面板指纹 → 面板让本节点观察它
	start time.Time
}

func newPanelWatch(dir string) *panelWatch {
	w := &panelWatch{file: filepath.Join(dir, "panel-watch.json"), ok: map[string]time.Time{}, watch: map[string]bool{}, start: time.Now()}
	if b, err := os.ReadFile(w.file); err == nil {
		_ = json.Unmarshal(b, &w.watch)
	}
	return w
}

// reported 记下一次成功的上报和面板这次说的要不要观察它（旧面板不发 panel_watch，就是不观察）。
func (w *panelWatch) reported(fp string, watch bool, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ok[fp] = now
	if w.watch[fp] == watch {
		return
	}
	if watch {
		w.watch[fp] = true
	} else {
		delete(w.watch, fp)
	}
	if b, err := json.Marshal(w.watch); err == nil {
		tmp := w.file + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil {
			_ = os.Rename(tmp, w.file)
		}
	}
}

// facts 是「面板不可达」的事实：本节点在观察、仍然信任（panels：指纹 → 地址）的面板多久没上报成功。
// selfOK 是本节点自己的网络正常（经 mesh 直连到至少一个别的节点）；自己也断了时没有证据，不判断（不告警也不恢复）。
// 从来没上报成功过的从节点启动时算起。恢复只看上报：面板回来以后不再让本节点观察，进行中的告警照样恢复。
func (w *panelWatch) facts(panels map[string]string, limit time.Duration, selfOK bool, now time.Time, note func(last time.Time) string) []alerts.Fact {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []alerts.Fact
	for fp, addr := range panels {
		last, seen := w.ok[fp]
		if !w.watch[fp] && !seen {
			continue
		}
		if last.IsZero() {
			last = w.start
		}
		d := now.Sub(last)
		// 值是已经连不上多久（秒），通知里写它；判断在这里做（Judged），状态机不再等一遍阈值。
		f := alerts.Fact{Key: "panel_unreachable:" + fp[:min(16, len(fp))], Rule: alert.RulePanelUnreachable, Subject: addr,
			Value: d.Seconds(), HasValue: true, Judged: true}
		switch {
		case d < reportGrace:
			f.Good = true
		case w.watch[fp] && d >= limit && selfOK:
			f.Bad = true
			f.Message = note(last)
		default:
			continue // 不到阈值或者本节点自己断网：没有证据
		}
		out = append(out, f)
	}
	return out
}

func (a *agent) panelFacts(now time.Time) []alerts.Fact {
	if a.watch == nil {
		return nil
	}
	panels := map[string]string{}
	for _, p := range a.id.Panels() {
		panels[p.Fingerprint] = p.Address
	}
	limit := time.Duration(a.alerts.NodeRule(alert.RulePanelUnreachable).GetThreshold()) * time.Second
	return a.watch.facts(panels, limit, a.meshDirectPeer(), now, func(last time.Time) string { return lastReportNote(a.alerts, last) })
}

// reportGrace：最近这么久内上报成功过就算连得上（节点每 15 秒上报一次）。
const reportGrace = 45 * time.Second

// meshDirectPeer 判断本节点经 mesh 直连（不经面板中转）联系得上至少一个别的节点。
func (a *agent) meshDirectPeer() bool {
	n := a.mesh
	if n == nil {
		return false
	}
	nodes := n.nodePeers()
	for _, s := range n.m.Status() {
		if nodes[s.Key] && (s.Path == "direct" || s.Path == "node-relay") && time.Since(s.LastHandshake) < 3*time.Minute {
			return true
		}
	}
	return false
}

func lastReportNote(e *alerts.Engine, at time.Time) string {
	if e.Language() == "en" {
		return "Last successful report: " + at.Local().Format("2006-01-02 15:04:05") + ". Sent by this node directly; the panel's own alerts (node offline etc.) can't go out while it is unreachable."
	}
	return "最近一次成功上报：" + at.Local().Format("2006-01-02 15:04:05") + "。由本节点直接发出；面板不可达期间面板自己的告警（节点失联等）发不出来。"
}
