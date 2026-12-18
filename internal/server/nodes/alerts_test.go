package nodes

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/audit"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRelayAlertRequiresAlert(t *testing.T) {
	panel := newSessionPanel(t)
	p := &panelService{conn: &Conn{NodeID: panel.nodeID}, r: panel.r}
	_, err := p.RelayAlert(context.Background(), &nagiv1.RelayAlertRequest{})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty alert: %v", err)
	}
}

// 渠道一直发不出去时，正常节点每 30 秒补发一次，会超过代发上限：超限只拒绝，不能记成越权、告警「疑似被攻破」。
func TestRelayAlertLimitIsNotViolation(t *testing.T) {
	ctx := context.Background()
	panel := newSessionPanel(t)
	log, err := audit.Open(ctx, filepath.Join(t.TempDir(), "audit.db"), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	panel.r.Audit = log
	p := &panelService{conn: &Conn{NodeID: panel.nodeID}, r: panel.r}
	req := &nagiv1.RelayAlertRequest{Alert: &nagiv1.Alert{Key: "disk", Status: "firing", Title: "磁盘"}}
	for i := range relayLimit {
		if _, err := p.RelayAlert(ctx, req); err != nil {
			t.Fatalf("第 %d 条应代发：%v", i+1, err)
		}
	}
	if _, err := p.RelayAlert(ctx, req); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("超限应拒绝：%v", err)
	}
	rows, err := log.List(ctx, audit.Filter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rows {
		if e.Category == audit.Security || e.Category == audit.Alert {
			t.Errorf("代发超限不应记安全事件或告警：%s %s %s", e.Category, e.Action, e.Params)
		}
	}
}

func TestAlertContainer(t *testing.T) {
	for key, want := range map[string][2]string{
		"health:p1/web/nginx": {"p1", "web"},
		"lease:p1-web":        {"p1", "web"},
		"disk":                {"", ""},
		"cert:example.com":    {"", ""},
		"errors:p1/web":       {"p1", "web"},
	} {
		p, c := alertContainer(key)
		if p != want[0] || c != want[1] {
			t.Errorf("%s = %s/%s，应为 %v", key, p, c, want)
		}
	}
}
