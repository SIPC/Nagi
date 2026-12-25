package api

import (
	"strings"
	"testing"

	"github.com/SIPC/nagi/internal/pkg/i18n"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/audit"
	"google.golang.org/protobuf/proto"
)

// 节点写的文字（部署输出、保存的失败原因、状态里的错误、告警标题）发给英文界面时翻译，别人写的内容原样显示。
func TestLocalizeReply(t *testing.T) {
	output := func(s string) string {
		m := &nagiv1.DeployEvent{Event: &nagiv1.DeployEvent_Output{Output: s}}
		localizeReply(i18n.En, m)
		return m.GetOutput()
	}
	for in, want := range map[string]string{
		"部署容器 web 的版本 3":         "Deploying container web, version 3",
		"文件已更新，重建容器：web、worker":  "Files were updated. Recreating containers: web, worker",
		"  已从快照恢复":               "  已从快照恢复", // 容器日志
		" Container web Started": " Container web Started",
	} {
		if got := output(in); got != want {
			t.Errorf("输出 %q → %q，应该是 %q", in, got, want)
		}
	}

	// 部署失败的原因：改写过的说明套着步骤和 docker compose 的原文。
	msg := "镜像没有这个标签（版本）。检查镜像名冒号后面的标签（原始错误：拉取镜像: docker compose 失败：manifest unknown）"
	list := &nagiv1.ListDeploymentsResponse{Deployments: []*nagiv1.Deployment{{Error: msg}}}
	localizeReply(i18n.En, list)
	if got, want := list.GetDeployments()[0].GetError(), "The image doesn't have this tag (version). Check the tag after the colon in the image name (original error: Couldn't pull the image: docker compose failed: manifest unknown)"; got != want {
		t.Errorf("失败原因 = %q", got)
	}

	// 回复里挂着的节点状态是共用的缓存，不能改到它。
	info := &nagiv1.NodeInfo{EgressError: "节点版本过低，升级后才能使用此功能"}
	nodes := &nagiv1.ListNodesResponse{Nodes: []*nagiv1.Node{{Info: info}}}
	localizeReply(i18n.En, nodes)
	if i18n.HasHan(nodes.GetNodes()[0].GetInfo().GetEgressError()) || !i18n.HasHan(info.GetEgressError()) {
		t.Errorf("回复 = %q，缓存 = %q", nodes.GetNodes()[0].GetInfo().GetEgressError(), info.GetEgressError())
	}

	// 审计里的告警标题翻译，操作的参数是用户填的内容，不动。
	ev := &nagiv1.AuditEvent{Category: audit.Alert, Params: `{"title":"内存使用 92%，超过 90% 已 5 分钟","key":"mem"}`}
	localizeReply(i18n.En, ev)
	if !strings.Contains(ev.GetParams(), "Memory usage 92%, above 90% for 5 min") {
		t.Errorf("告警标题 = %s", ev.GetParams())
	}
	op := &nagiv1.AuditEvent{Category: audit.Operation, Params: `{"title":"已从快照恢复"}`}
	want := proto.CloneOf(op)
	if localizeReply(i18n.En, op); !proto.Equal(op, want) {
		t.Errorf("操作的参数不该翻译：%s", op.GetParams())
	}

	// 移交清单导出后要逐字核对，不翻译。
	manifest := &nagiv1.HandoverManifest{Items: []*nagiv1.HandoverItem{{Kind: "alert_policy", Label: "告警策略"}}}
	if localizable(manifest.ProtoReflect(), nil) {
		t.Error("移交清单不该翻译")
	}
	batch := &nagiv1.HandoverBatch{Items: []*nagiv1.HandoverItem{
		{Kind: "alert_policy", Label: "告警策略", Reason: "等待容器恢复", Source: &nagiv1.HandoverValue{Summary: "原面板"}},
		{Kind: "project", Label: "已从快照恢复"},
	}}
	localizeReply(i18n.En, batch)
	if i := batch.GetItems()[0]; i.GetLabel() != "Alert policy" || i.GetReason() != "Waiting for the container to be restored" || i.GetSource().GetSummary() != "Original panel" {
		t.Errorf("移交项 = %v", i)
	}
	if got := batch.GetItems()[1].GetLabel(); got != "已从快照恢复" {
		t.Errorf("项目名不该翻译：%q", got)
	}
}
