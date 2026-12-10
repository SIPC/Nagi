package agent

import (
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/agent/alerts"
	"github.com/SIPC/nagi/internal/pkg/alert"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
)

// 面板不可达：只有面板指定了本节点观察、到了阈值、并且本节点自己经 mesh 还联系得上别的节点才告警；
// 本节点自己断网时没有证据（不告警也不恢复）；面板回来以后即使不再让本节点观察也照样恢复；
// 观察设置写盘，节点重启时面板不在也照样观察。
func TestPanelWatchFacts(t *testing.T) {
	dir := t.TempDir()
	w := newPanelWatch(dir)
	t0 := time.Now()
	panels := map[string]string{"aaaaaaaaaaaaaaaaaaaa": "panel.example:7443", "bbbb": "standby.example:7443"}
	w.reported("aaaaaaaaaaaaaaaaaaaa", true, t0)
	w.reported("bbbb", false, t0) // 备用面板不让本节点观察
	note := func(last time.Time) string { return "last " + last.Format(time.RFC3339) }
	facts := func(at time.Time, selfOK bool) map[string]alerts.Fact {
		out := map[string]alerts.Fact{}
		for _, f := range w.facts(panels, 60*time.Second, selfOK, at, note) {
			out[f.Subject] = f
		}
		return out
	}

	if got := facts(t0.Add(50*time.Second), true); len(got) != 0 {
		t.Fatalf("50 秒没上报：过了 45 秒的宽限、没到 60 秒阈值，没有证据：%v", got)
	}
	if got := facts(t0.Add(75*time.Second), false); len(got) != 0 {
		t.Fatalf("本节点自己也联系不上别的节点：可能是自己断网，没有证据：%v", got)
	}
	got := facts(t0.Add(75*time.Second), true)
	f, ok := got["panel.example:7443"]
	if len(got) != 1 || !ok || !f.Bad || f.Good || f.Value != 75 || f.Key != "panel_unreachable:aaaaaaaaaaaaaaaa" || f.Message != note(t0) {
		t.Fatalf("观察的面板 75 秒连不上应该是 Bad，没观察的备用面板不判断：%v", got)
	}

	// 节点重启：观察设置从盘上读回来，从启动时算起。
	w = newPanelWatch(dir)
	if got := facts(w.start.Add(61*time.Second), true); !got["panel.example:7443"].Bad || len(got) != 1 {
		t.Fatalf("重启以后照样观察：%v", got)
	}

	// 面板回来，这次不再让本节点观察（换了观察员）：进行中的告警照样恢复，之后不再告警。
	back := w.start.Add(90 * time.Second)
	w.reported("aaaaaaaaaaaaaaaaaaaa", false, back)
	if got := facts(back.Add(10*time.Second), true); !got["panel.example:7443"].Good {
		t.Fatalf("上报成功就是恢复的证据：%v", got)
	}
	if got := facts(back.Add(10*time.Minute), true); len(got) != 0 {
		t.Fatalf("不再观察以后连不上也不告警：%v", got)
	}
	if got := newPanelWatch(dir); got.watch["aaaaaaaaaaaaaaaaaaaa"] {
		t.Fatal("不再观察应该写盘")
	}
}

// 经面板代发新增规则的告警：v0.37.x 的面板按 rule 重新拼文字会丢掉主语和单位（「🔴  11，超过 10」），
// 所以带上拼好的标题、去掉 rule；面板用它照原文发。旧规则不变（新面板照常按 rule 拼，支持语言切换）。
func TestRelayTextForOldPanels(t *testing.T) {
	v, th := 11.0, 10.0
	a := &nagiv1.Alert{Status: "firing", Rule: alert.RuleSYNCookies, Key: alert.RuleSYNCookies, Value: &v, Threshold: &th, DurationSeconds: 60, Title: "x"}
	got := forOldPanel(a)
	if got.GetRule() != "" || got.Value != nil || got.GetTitle() != "SYN cookie 发送（SYN 队列已满，可能是 SYN flood） 每秒 11 次，超过 每秒 10 次 已 1 分钟" {
		t.Fatalf("新增规则应该带拼好的标题、不带 rule：%v", got)
	}
	if a.GetRule() != alert.RuleSYNCookies || a.GetTitle() != "x" {
		t.Fatal("不能改原来的告警（本地记录和直接发送用它）")
	}
	if text := alert.Text(got); text != "🔴 SYN cookie 发送（SYN 队列已满，可能是 SYN flood） 每秒 11 次，超过 每秒 10 次 已 1 分钟" {
		t.Fatalf("不认识 rule 的面板发出的文字：%q", text)
	}
	old := &nagiv1.Alert{Status: "firing", Rule: alert.RuleMem, Value: &v, Threshold: &th}
	if forOldPanel(old) != old {
		t.Fatal("旧规则照原样代发")
	}
}
