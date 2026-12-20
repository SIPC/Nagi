package standby

import (
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/server/store"
)

func TestClusterRefreshAndRetry(t *testing.T) {
	ctx := t.Context()
	q := store.New(openTestDB(t, filepath.Join(t.TempDir(), "panel.db")))
	p := &Primary{Q: q, Log: slog.Default()}
	if err := Init(ctx, q, "primary"); err != nil {
		t.Fatal(err)
	}
	if err := q.SetSetting(ctx, store.SetSettingParams{Key: SettingPrimaryAddress, Value: "old:123"}); err != nil {
		t.Fatal(err)
	}
	if err := q.InsertStandbyPanel(ctx, store.InsertStandbyPanelParams{ID: "s", Address: "other:123", ServerFp: "other"}); err != nil {
		t.Fatal(err)
	}
	p.RefreshCluster()
	old := p.Cluster()
	if old.GetTerm() != 1 || len(old.Panels) != 2 || old.Panels[1].Fingerprint != "other" {
		t.Fatalf("初始快照：%v", old)
	}
	if err := AddRemoved(ctx, q, "other"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.DeleteStandbyPanel(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	if err := q.SetSettings(ctx, store.SetSettingParams{Key: SettingTerm, Value: "2"}, store.SetSettingParams{Key: SettingPrimaryAddress, Value: "new:123"}); err != nil {
		t.Fatal(err)
	}
	p.RefreshCluster()
	c := p.Cluster()
	if c.GetTerm() != 2 || len(c.Panels) != 1 || c.Panels[0].Address != "new:123" || len(c.Removed) != 1 || c.Removed[0] != "other" {
		t.Fatalf("移除并更新任期和地址：%v", c)
	}
	if old.Term != 1 || old.Panels[0].Address != "old:123" || len(old.Panels) != 2 {
		t.Fatal("刷新修改了还在回复中的旧快照")
	}
	if err := q.DeleteSetting(ctx, SettingPrimaryAddress); err != nil {
		t.Fatal(err)
	}
	p.RefreshCluster()
	if err := q.SetSetting(ctx, store.SetSettingParams{Key: SettingPrimaryAddress, Value: "restored:123"}); err != nil {
		t.Fatal(err)
	}
	if p.Cluster() != nil {
		t.Fatal("刷新失败不应继续下发旧快照")
	}
	for deadline := time.Now().Add(2 * time.Second); ; {
		if c := p.Cluster(); c != nil && c.Panels[0].Address == "restored:123" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("后台没有恢复快照")
		}
		time.Sleep(time.Millisecond)
	}
}
