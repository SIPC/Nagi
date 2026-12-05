package nodes

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/pkg/logstore"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// 日志库被长时间占住（例如后台清理）时，带告警快照的上报照样很快回复，不让节点等到 20 秒超时断开；
// 日志库放开以后快照照常保存，之后的上报带回处理状态。
func TestReportDoesNotWaitForBusyAlertLog(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	p := newSessionPanel(t)
	logs, err := logstore.Open(ctx, filepath.Join(t.TempDir(), "logs.db"), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	p.r.AlertLogs = logs
	s := p.connect(t)
	defer s.sess.Close()

	// 占住日志库：WriteArchive 在回调期间一直持有写锁。
	held, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = logs.WriteArchive(context.Background(), 4, 0, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()

	occ := &nagiv1.Alert{Key: "disk", Source: "src", Occurrence: "occ-1", Revision: 1, Status: "firing", Validity: "valid", Since: timestamppb.Now()}
	report := func(rev uint64) (*nagiv1.ReportResponse, time.Duration) {
		t.Helper()
		start := time.Now()
		rctx, rcancel := context.WithTimeout(ctx, 20*time.Second) // 和节点的上报超时一样
		defer rcancel()
		res, err := s.panel.Report(rctx, &nagiv1.ReportRequest{Alerts: &nagiv1.AlertSync{Source: "src", Revision: rev, Complete: true, Current: []*nagiv1.Alert{occ}}})
		if err != nil {
			t.Fatalf("report %d while the log store is busy: %v", rev, err)
		}
		return res, time.Since(start)
	}
	for rev := uint64(1); rev <= 3; rev++ {
		if _, took := report(rev); took > alertReportWait+3*time.Second {
			t.Fatalf("report %d waited %v for the busy log store", rev, took)
		}
	}

	close(release)
	released = true
	deadline := time.Now().Add(15 * time.Second)
	for {
		res, _ := report(4)
		if len(res.AlertHandling) == 1 && res.AlertHandling[0].Alert.GetKey() == "disk" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("snapshot never saved after the log store was released: %v", res.AlertHandling)
		}
		time.Sleep(100 * time.Millisecond)
	}
	cur, err := p.r.AlertStates(ctx, p.nodeID, false)
	if err != nil || len(cur) != 1 || cur[0].Alert.GetRevision() != 1 {
		t.Fatalf("saved state: %v %v", cur, err)
	}
}

// pausedEnrollment 让后台保存核对完节点还在以后停住（读到真实结果，经独立的连接返回，不占 panel.db），
// 模拟核对和写入之间节点被移除或隔离。
type pausedEnrollment struct {
	store.DBTX
	armed        atomic.Bool
	read, resume chan struct{}
	snapshot     *sql.DB
}

func (d *pausedEnrollment) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	row := d.DBTX.QueryRowContext(ctx, query, args...)
	if !strings.HasPrefix(query, "-- name: GetNode :one") || !d.armed.CompareAndSwap(true, false) {
		return row
	}
	var n store.Node
	if err := row.Scan(&n.ID, &n.Name, &n.CreatedAt, &n.LastSeen, &n.Info, &n.Revoked, &n.MeshKey, &n.Pending, &n.AlertRules); err != nil {
		panic(err)
	}
	out := d.snapshot.QueryRowContext(ctx, "SELECT ?,?,?,?,?,?,?,?,?", n.ID, n.Name, n.CreatedAt, n.LastSeen, n.Info, n.Revoked, n.MeshKey, n.Pending, n.AlertRules)
	close(d.read)
	<-d.resume
	return out
}

// 排队的告警快照在节点被移除（撤销、断开、Forget）或隔离以后才开始写时，不能再写进它的告警状态。
func TestQueuedAlertSaveStopsAfterRemovalOrIsolation(t *testing.T) {
	for name, cut := range map[string]func(context.Context, *sessionPanel) error{
		"removed": func(ctx context.Context, p *sessionPanel) error {
			if err := p.q.RevokeNode(ctx, p.nodeID); err != nil {
				return err
			}
			p.r.Disconnect(p.nodeID)
			p.r.Forget(p.nodeID)
			return nil
		},
		"isolated": func(ctx context.Context, p *sessionPanel) error {
			return p.r.SetIsolated(ctx, p.nodeID, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			snapshot, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer snapshot.Close()
			d := &pausedEnrollment{read: make(chan struct{}), resume: make(chan struct{}), snapshot: snapshot}
			p := newSessionPanelDB(t, func(db store.DBTX) store.DBTX { d.DBTX = db; return d }, false)
			logs, err := logstore.Open(ctx, filepath.Join(t.TempDir(), "logs.db"), 64<<20)
			if err != nil {
				t.Fatal(err)
			}
			defer logs.Close()
			p.r.AlertLogs = logs
			d.armed.Store(true)
			finished := make(chan struct{})
			st := p.r.state(p.nodeID)
			go func() {
				p.r.reportAlerts(p.nodeID, &nagiv1.AlertSync{Source: "src", Revision: 1, Complete: true,
					Current: []*nagiv1.Alert{{Key: "disk", Source: "src", Revision: 1, Occurrence: "occ-1", Status: "firing", Validity: "valid"}}})
				close(finished)
			}()
			select {
			case <-d.read:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if err := cut(ctx, p); err != nil {
				t.Fatal(err)
			}
			close(d.resume)
			<-finished
			// 等后台保存结束（reportAlerts 最多等 alertReportWait 就返回）。
			for {
				st.mu.Lock()
				running := st.alerts.running
				st.mu.Unlock()
				if !running {
					break
				}
				if ctx.Err() != nil {
					t.Fatal("alert save never finished")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if b, err := logs.Checkpoint(ctx, alertStateKey(p.nodeID)); err != nil || len(b) != 0 {
				t.Fatalf("alert state written after the node was %s: %s %v", name, b, err)
			}
		})
	}
}
