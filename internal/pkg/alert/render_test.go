package alert

import (
	"testing"

	"github.com/SIPC/nagi/internal/pkg/i18n"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
)

// 通知语言是英文时整条都是英文：事件类告警的标题和说明、规则告警的主语、面板自己的节点名。
func TestTextEnglish(t *testing.T) {
	one := 1.0
	for _, c := range []struct {
		a    *nagiv1.Alert
		want string
	}{
		{&nagiv1.Alert{Status: "firing", Title: "容器 db 定时快照失败", Message: "磁盘剩余空间不足（剩余 1.5 GiB，共 40.0 GiB），已跳过定时快照（连续第 2 次失败，15 分钟后重试）", Node: "hk-1"},
			"🔴 The scheduled snapshot of container db failed\nThe disk is low on space (1.5 GiB of 40.0 GiB left), so the scheduled snapshot was skipped (failed attempts in a row: 2; next try in 15 min)\nNode: hk-1"},
		{&nagiv1.Alert{Status: "firing", Title: "容器 db 同步到备份节点失败", Message: "节点 a：连接已关闭\n节点 b：dial tcp: timeout"},
			"🔴 Couldn't sync container db to the backup node\nNode a: The connection was closed\nNode b: dial tcp: timeout"},
		{&nagiv1.Alert{Status: "info", Title: "容器已切回原节点", Message: "原节点 a 已经稳定，容器 db 已交还给它"},
			"ℹ️ Container failed back to the original node\nThe original node a is stable again, and container db was handed back to it"},
		{&nagiv1.Alert{Status: "firing", Title: "Nagi 测试消息", Message: "告警渠道配置成功。", Node: "面板"},
			"🔴 Nagi test message\nThe alert channel works.\nNode: Panel"},
		{&nagiv1.Alert{Status: "firing", Rule: RuleRestart, Subject: "容器组 blog 里的容器 web", Value: &one, Threshold: &one},
			"🔴 Container web in group blog restarted 1 time (threshold 1)"},
	} {
		c.a.Language = "en"
		if got := Text(c.a); got != c.want {
			t.Errorf("得到 %q，应该是 %q", got, c.want)
		}
	}
}

// 告警记录里存的是规则告警的中文标题，英文界面按译文表反推，每条规则的标题都要对得上。
func TestStoredTitlesTranslate(t *testing.T) {
	events := map[string]bool{RuleSnapshot: true, RuleBackup: true, RuleEgress: true} // 事件，标题不由 Render 拼
	for _, d := range Defs {
		if events[d.Name] {
			continue
		}
		for _, dur := range []uint32{0, 300, 5400} {
			v, th, subject := 42.5, 30.0, "容器 web"
			if d.Name == RuleTokenExpiry {
				subject = "my deploy token"
			}
			title, _ := Render(&nagiv1.Alert{Status: "firing", Rule: d.Name, Subject: subject, Node: "hk-1", Value: &v, Threshold: &th, DurationSeconds: dur})
			if got := i18n.Text(i18n.En, title); title == "" || i18n.HasHan(got) {
				t.Errorf("规则 %s：%q → %q", d.Name, title, got)
			}
		}
	}
}
