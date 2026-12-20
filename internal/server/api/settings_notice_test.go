package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/SIPC/nagi/internal/pkg/alert"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/auth"
	"github.com/SIPC/nagi/internal/server/nodes"
	"github.com/SIPC/nagi/internal/server/standby"
	"github.com/SIPC/nagi/internal/server/store"
)

// 暂停写回原地址的请求，让另一个请求有机会在读旧值和提交之间改地址。
type pausedAddressDB struct {
	store.DBTX
	paused, resume chan struct{}
}

func (d *pausedAddressDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if len(args) == 2 && args[0] == SettingPublicAddress && args[1] == "a.example" {
		close(d.paused)
		<-d.resume
	}
	return d.DBTX.ExecContext(ctx, query, args...)
}

func TestConcurrentPublicAddress(t *testing.T) {
	h := newAuditHarness(t)
	ctx := auth.WithUser(t.Context(), auth.User{ID: 1, Name: "admin", Role: auth.RoleAdmin})
	q := h.a.Q
	if err := standby.Init(ctx, q, "primary"); err != nil {
		t.Fatal(err)
	}
	if err := q.SetSettings(ctx, store.SetSettingParams{Key: SettingPublicAddress, Value: "a.example"}, store.SetSettingParams{Key: standby.SettingPrimaryAddress, Value: "a.example:443"}); err != nil {
		t.Fatal(err)
	}
	p := &standby.Primary{Q: q, Log: h.a.Log}
	p.RefreshCluster()
	h.a.Panel.Primary, h.a.Panel.Port = p, 443
	h.a.Nodes = nodes.NewRegistry(q, h.a.Log, h.a.Sealer, nil)
	d := &pausedAddressDB{h.db, make(chan struct{}), make(chan struct{})}
	h.a.Q = store.New(d)
	update := func(addr string) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := (&settingsService{h.a}).UpdateSettings(ctx, connect.NewRequest(&nagiv1.UpdateSettingsRequest{PublicAddress: addr}))
			done <- err
		}()
		return done
	}
	a := update("a.example")
	select {
	case <-d.paused:
	case err := <-a:
		t.Fatalf("未执行写入：%v", err)
	}
	b := update("b.example")
	select {
	case err := <-b:
		close(d.resume)
		t.Fatalf("另一个请求越过了尚未提交的地址更新：%v, %v，数据库 %s，快照 %s", err, <-a, h.a.Panel.PublicAddress(ctx), p.Cluster().Panels[0].Address)
	case <-time.After(100 * time.Millisecond):
		close(d.resume)
	}
	for _, done := range []<-chan error{a, b} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if addr, err := q.GetSetting(ctx, standby.SettingPrimaryAddress); err != nil || addr != "b.example:443" || h.a.Panel.PublicHostPort(ctx) != addr || p.Cluster().Panels[0].Address != addr {
		t.Fatalf("地址不一致：%s，%s，%v，%v", addr, h.a.Panel.PublicHostPort(ctx), p.Cluster(), err)
	}
}

// 改面板对外地址和域名之前，先用现在的告警渠道发一条通知并等它发完（和改告警渠道一样）：
// 拿到「管理面板」令牌的人改掉地址之前，原来的渠道已经收到了。
func TestPanelAddressNoticeBefore(t *testing.T) {
	h := newAuditHarness(t)
	alert.AllowLoopbackForTest(t) // 收告警的 httptest 服务在本机
	ctx := context.Background()
	h.a.Nodes = nodes.NewRegistry(h.a.Q, slog.Default(), h.a.Sealer, nil)
	type got struct{ title, addrAtSend, domainAtSend string }
	var mu sync.Mutex
	var received []got
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Title string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		received = append(received, got{body.Title, h.a.Panel.PublicAddress(ctx), h.a.Panel.Domain(ctx)})
		mu.Unlock()
	}))
	defer hook.Close()
	if err := h.a.Nodes.SetAlertConfig(ctx, &nagiv1.AlertConfig{Channels: []*nagiv1.AlertChannel{{Id: "c1", Name: "ops", Type: "webhook", Url: hook.URL}}}); err != nil {
		t.Fatal(err)
	}
	s := &settingsService{h.a}
	uctx := auth.WithUser(ctx, auth.User{ID: 1, Name: "admin", Role: auth.RoleAdmin, TokenID: 3})
	if _, err := s.UpdateSettings(uctx, connect.NewRequest(&nagiv1.UpdateSettingsRequest{PublicAddress: "203.0.113.9"})); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPanelDomain(uctx, connect.NewRequest(&nagiv1.SetPanelDomainApiRequest{Domain: "panel.example.com"})); err != nil {
		t.Fatal(err)
	}
	// 没有变化时不通知。
	if _, err := s.UpdateSettings(uctx, connect.NewRequest(&nagiv1.UpdateSettingsRequest{PublicAddress: "203.0.113.9"})); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 {
		t.Fatalf("应该收到两条通知：%+v", received)
	}
	if !strings.Contains(received[0].title, "203.0.113.9") || received[0].addrAtSend == "203.0.113.9" {
		t.Errorf("改地址的通知应在生效之前发出：%+v", received[0])
	}
	if !strings.Contains(received[1].title, "panel.example.com") || received[1].domainAtSend != "" {
		t.Errorf("改域名的通知应在生效之前发出：%+v", received[1])
	}
	if h.a.Panel.PublicAddress(ctx) != "203.0.113.9" || h.a.Panel.Domain(ctx) != "panel.example.com" {
		t.Error("通知以后照常生效")
	}
}
