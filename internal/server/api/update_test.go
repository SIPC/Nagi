package api

import (
	"context"
	"runtime"
	"testing"

	"connectrpc.com/connect"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/proto/nagi/v1/nagiv1connect"
	"github.com/SIPC/nagi/internal/server/standby"
	"github.com/SIPC/nagi/internal/server/store"
)

// 备用面板只读，但要能查新版本、更新自己：两边数据库版本不同时同步会暂停，只能在备用面板上解决。
func TestStandbyCanUpdateItself(t *testing.T) {
	for _, p := range []string{
		nagiv1connect.SettingsServiceCheckPanelUpdateProcedure,
		nagiv1connect.SettingsServiceUpdatePanelProcedure,
		nagiv1connect.SettingsServiceGetPanelReleaseNotesProcedure,
	} {
		if !readOnlyProcedure(p) {
			t.Errorf("%s 在备用面板上应该放行", p)
		}
	}
}

func TestUpdateUnsupported(t *testing.T) {
	if err := (&PanelInfo{Version: "dev"}).updateUnsupported(); err == nil {
		t.Error("本地编译的版本不能更新")
	}
}

func TestPanelUpdateDoesNotInterruptNodeBatch(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("panel updates require Linux")
	}
	h := newAuditHarness(t)
	ctx := context.Background()
	h.a.Panel.Version = "v1.0.0"
	// Even with no visible upgrade records, an admitted worker can still be
	// finishing a cancellation. The panel must not begin its version check.
	h.a.withUpdates(ctx, func(*updateRecords) { h.a.updates.nodeBatch = true })
	old := latestFunc
	t.Cleanup(func() { latestFunc = old })
	latestFunc = func(context.Context, string, string) (string, string, error) {
		t.Fatal("panel update started while the node batch held admission")
		return "", "", nil
	}
	s := &settingsService{h.a}
	if _, err := s.UpdatePanel(ctx, connect.NewRequest(&nagiv1.UpdatePanelRequest{})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("panel update error = %v, want aborted", err)
	}
}

func TestNodeUpgradeRequiresHealthyPanelRole(t *testing.T) {
	h := newAuditHarness(t)
	ctx := context.Background()
	h.a.Panel.Primary = &standby.Primary{}
	h.a.Panel.Fingerprint = "primary"
	if h.a.nodeUpgradePanelReady(ctx) {
		t.Fatal("unknown primary must pause admissions")
	}
	if err := standby.Init(ctx, h.a.Q, "primary"); err != nil {
		t.Fatal(err)
	}
	if !h.a.nodeUpgradePanelReady(ctx) {
		t.Fatal("a standalone primary can start a rollout")
	}
	if err := h.a.Q.InsertStandbyPanel(ctx, store.InsertStandbyPanelParams{ID: "spare", ServerFp: "spare"}); err != nil {
		t.Fatal(err)
	}
	if h.a.nodeUpgradePanelReady(ctx) {
		t.Fatal("configured standby with no live sync must pause admissions")
	}
}

// 经加速代理查到的最新版本记下是哪个代理，缓存期内也带着，界面据此写明「查询自 <代理>」；
// 之后直接从 GitHub 查到时清掉。
func TestLatestCheckedVia(t *testing.T) {
	old := latestFunc
	t.Cleanup(func() { latestFunc = old })
	via := "ghfast.top"
	latestFunc = func(context.Context, string, string) (string, string, error) { return "v0.99.0", via, nil }
	var u panelUpdates
	c, err := u.getChecked(context.Background(), false, "stable", "")
	if err != nil || c.version != "v0.99.0" || c.via != "ghfast.top" {
		t.Fatalf("得到 %+v、%v", c, err)
	}
	via = ""
	if c, _ := u.getChecked(context.Background(), false, "stable", ""); c.via != "ghfast.top" {
		t.Fatalf("缓存的结果应带着查询的代理：%+v", c)
	}
	if c, _ := u.getChecked(context.Background(), true, "stable", ""); c.via != "" {
		t.Fatalf("直接从 GitHub 查到时应清掉：%+v", c)
	}
}
