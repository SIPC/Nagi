package agent

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/pkg/mesh"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
)

// stopNode 是一个节点（顶替设置里的 B），磁盘上记着容器由 A 持有。
func stopNode(t *testing.T) (a *agent, cfg *nagiv1.FailoverConfig, self []byte) {
	t.Helper()
	dir := t.TempDir()
	id, err := loadIdentity(filepath.Join(dir, "identity"))
	if err != nil {
		t.Fatal(err)
	}
	if self, err = id.wgPublicKey(); err != nil {
		t.Fatal(err)
	}
	key := func(b byte) []byte { k := make([]byte, 32); k[0] = b; return k }
	cfg = &nagiv1.FailoverConfig{ProjectId: "0123456789abcdef", ProjectName: "商店", Container: "db", LeaseSeconds: 9,
		A: &nagiv1.FailoverParticipant{Key: key(1)}, B: &nagiv1.FailoverParticipant{Key: self}, Witness: &nagiv1.FailoverParticipant{Key: key(3)}}
	f := newFailovers(dir)
	st := &failoverState{cfg: cfg, holder: cfg.GetA().GetKey(), epoch: 1}
	f.m[unitOf(cfg)] = st
	if err := f.save(unitOf(cfg), st); err != nil {
		t.Fatal(err)
	}
	if err := f.voter.Set(unitOf(cfg), st.holder, 1, leaseOf(cfg)); err != nil {
		t.Fatal(err)
	}
	a = &agent{cfg: Config{DataDir: dir}, id: id, log: slog.New(slog.DiscardHandler), failovers: newFailovers(dir), replicas: newReplicas(dir)}
	return a, cfg, self
}

func listenControl(t *testing.T, a *agent) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := a.serveControl(ctx); err != nil {
		t.Fatal(err)
	}
}

// 磁盘上看不出本节点是持有者时也不同意停止：顶替后记录没写成、对方刚把票转让过来、记录损坏、票丢了。
func TestHoldStopRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		setup func(t *testing.T, a *agent, cfg *nagiv1.FailoverConfig, self []byte)
		held  bool
	}{
		"记录没有落盘": {func(_ *testing.T, a *agent, cfg *nagiv1.FailoverConfig, self []byte) {
			st := a.failovers.m[unitOf(cfg)]
			st.holder, st.epoch = self, 2
		}, true},
		"票刚转让过来": {func(t *testing.T, a *agent, cfg *nagiv1.FailoverConfig, self []byte) {
			if ok, _, _ := a.failovers.voter.Handover(unitOf(cfg), participants(cfg), cfg.GetA().GetKey(), self, 2, leaseOf(cfg)); !ok {
				t.Fatal("转让应该成功")
			}
		}, true},
		"记录损坏": {func(t *testing.T, a *agent, cfg *nagiv1.FailoverConfig, _ []byte) {
			if err := os.WriteFile(a.failovers.file(unitOf(cfg)), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			a.failovers = newFailovers(a.cfg.DataDir)
		}, false},
		"票丢了": {func(_ *testing.T, a *agent, cfg *nagiv1.FailoverConfig, _ []byte) {
			a.failovers.voter.Forget(unitOf(cfg))
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			a, cfg, self := stopNode(t)
			c.setup(t, a, cfg, self)
			listenControl(t, a)
			release, held, err := HoldStop(a.cfg.DataDir)
			if release != nil {
				t.Fatal("不应该同意停止")
			}
			if c.held && (err != nil || len(held) != 1 || held[0] != "商店 / db") {
				t.Fatalf("应该列出持有的容器：%v，%v", held, err)
			}
			if !c.held && (err == nil || !strings.Contains(err.Error(), "db")) {
				t.Fatalf("应该说明哪份记录读不出来：%v", err)
			}
		})
	}
}

// 同意停止以后本节点不再成为持有者：正在要票的顶替半途放弃，也不接受转让；命令断开（例如 systemctl 失败）后恢复。
func TestHoldStopBlocksTakeover(t *testing.T) {
	a, cfg, self := stopNode(t)
	old := stopGrace
	stopGrace = 0
	t.Cleanup(func() { stopGrace = old })
	listenControl(t, a)
	id, st := unitOf(cfg), a.failovers.m[unitOf(cfg)]
	A := cfg.GetA().GetKey()
	if err := a.failovers.voter.Set(id, A, 1, -time.Second); err != nil { // 持有者失联
		t.Fatal(err)
	}
	if err := a.replicas.save(&replicaMeta{ProjectID: cfg.ProjectId, Container: cfg.Container, SourceKey: A}, &nagiv1.ContainerSpec{ProjectId: cfg.ProjectId, Name: cfg.Container}); err != nil {
		t.Fatal(err)
	}
	var release func()
	a.votes = &voteBatcher{send: func(_ context.Context, _ mesh.Key, reqs []*nagiv1.LeaseVoteRequest) ([]*nagiv1.LeaseVoteResponse, error) {
		if release == nil { // 顶替已经开始要票，这时执行 nagi stop
			var err error
			if release, _, err = HoldStop(a.cfg.DataDir); err != nil {
				t.Error(err)
			}
		}
		out := make([]*nagiv1.LeaseVoteResponse, len(reqs))
		for i := range reqs {
			out[i] = &nagiv1.LeaseVoteResponse{Granted: true}
		}
		return out, nil
	}}
	// 只有见证人联系得上：两方并行要票时 send 会同时调用。
	a.standbyTick(context.Background(), id, st, cfg, cfg.GetB(), &nagiv1.FailoverParticipant{})
	if release == nil {
		t.Fatal("没有走到要票")
	}
	if h, _, _ := a.failovers.voter.State(id, leaseOf(cfg)); !bytes.Equal(st.holder, A) || !bytes.Equal(h, A) {
		t.Fatal("同意停止以后又顶替了容器")
	}
	var caller mesh.Key
	copy(caller[:], A)
	handover := func() bool {
		return a.leaseVote(caller, &nagiv1.LeaseVoteRequest{ProjectId: cfg.ProjectId, Container: cfg.Container, Epoch: 2, HandoverTo: self}).GetGranted()
	}
	if handover() {
		t.Fatal("同意停止以后又接受了转让")
	}
	release()
	for deadline := time.Now().Add(5 * time.Second); !handover(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("命令断开以后应该恢复")
		}
	}
}
