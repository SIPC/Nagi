package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestPanelAutoRoute measures the actual UDP paths, including the fixed return path through R.
// Only the gap between windows and the traffic floor are shortened. The direct path remains alive.
func TestPanelAutoRoute(t *testing.T) {
	if testing.Short() {
		t.Skip("uses two real 60-second observation windows")
	}
	// Not parallel: the packet hook is shared with other mesh tests.
	p, n := newNode(t, true), newNode(t, false)
	r := newNodeConfig(t, Config{NodeRelay: true})
	pk, nk, rk := p.m.PublicKey(), n.m.PublicKey(), r.m.PublicKey()
	var cutDirect atomic.Bool
	tap := func(c *net.UDPConn, pkt []byte, to netip.AddrPort) bool {
		from := uint16(c.LocalAddr().(*net.UDPAddr).Port)
		if !(from == p.port && to.Port() == n.port || from == n.port && to.Port() == p.port) {
			return false
		}
		if !cutDirect.Load() || isControl(pkt) {
			pkt = append([]byte(nil), pkt...)
			time.AfterFunc(45*time.Millisecond, func() { _, _ = c.WriteToUDPAddrPort(pkt, to) })
		}
		return true
	}
	tapUDP.Store(&tap)
	t.Cleanup(func() { tapUDP.Store(nil) })
	on := true
	relay := Peer{Key: rk, Endpoints: local(r.port), NodeRelayEnabled: &on, RelayPool: true}
	for m, peers := range map[*Mesh][]Peer{
		p.m: {relay, {Key: nk, Endpoints: local(n.port)}},
		n.m: {relay, {Key: pk, Endpoints: local(p.port), IsPanel: true}},
		r.m: {{Key: pk, Endpoints: local(p.port), IsPanel: true}, {Key: nk, Endpoints: local(n.port)}},
	} {
		if err := m.SetPeers(peers); err != nil {
			t.Fatal(err)
		}
	}
	for _, pair := range [][2]testNode{{p, n}, {n, p}, {r, p}, {p, r}, {r, n}, {n, r}} {
		waitPath(t, pair[0].m, pair[1].m.PublicKey(), "direct")
	}
	for m, caller := range map[*Mesh]Key{n.m: pk, p.m: nk} {
		done := make(chan error, 1)
		go func() { done <- Serve(t.Context(), m, &panelRouteRPC{m: m, caller: caller}) }()
		t.Cleanup(func() {
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
	checkRPC := func(stage string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		cc, err := Client(p.m, nk)
		if err != nil {
			t.Fatal(err)
		}
		defer cc.Close()
		logs := nagiv1.NewLogServiceClient(cc)
		page, err := logs.QueryLogs(ctx, &nagiv1.LogQuery{Source: "node", After: 17})
		if err != nil || page.GetNextAfter() != 19 {
			t.Fatalf("%s: history: %v %v", stage, page, err)
		}
		metrics, err := logs.QueryMetrics(ctx, &nagiv1.QueryMetricsRequest{Prefix: "disk"})
		if err != nil || len(metrics.GetSeries()) != 1 || metrics.GetSeries()[0].GetName() != "disk.read" {
			t.Fatalf("%s: metrics: %v %v", stage, metrics, err)
		}
		files := nagiv1.NewMeshServiceClient(cc)
		f, err := files.VolumeDownload(ctx, &nagiv1.VolumeFileRef{})
		if err != nil {
			t.Fatalf("%s: download: %v", stage, err)
		}
		chunk, err := f.Recv()
		if err != nil || string(chunk.GetData()) != "replica data" {
			t.Fatalf("%s: download contents: %v %v", stage, chunk, err)
		}
		if _, err := f.Recv(); err != io.EOF {
			t.Fatalf("%s: download end: %v", stage, err)
		}
		u, err := files.VolumeUpload(ctx)
		if err != nil {
			t.Fatalf("%s: upload: %v", stage, err)
		}
		if err := u.Send(&nagiv1.VolumeUploadChunk{Data: []byte("uploaded data")}); err != nil {
			t.Fatalf("%s: upload send: %v", stage, err)
		}
		if resp, err := u.CloseAndRecv(); err != nil || resp.GetSize() != 13 {
			t.Fatalf("%s: upload result: %v %v", stage, resp, err)
		}
		reverse, err := Client(n.m, pk)
		if err != nil {
			t.Fatal(err)
		}
		defer reverse.Close()
		receipt, err := nagiv1.NewLogCopyServiceClient(reverse).PushLogs(ctx, &nagiv1.LogCopyBatch{Through: 42})
		if err != nil || receipt.GetAfter() != 42 {
			t.Fatalf("%s: node-initiated log copy: %v %v", stage, receipt, err)
		}
	}
	p.m.setAutoRoute(true, &autoRoute{gap: 80 * time.Millisecond, health: autoHealth})
	// A peer without the new capability still answers over its original path (the old wire contract).
	checkRPC("legacy capability")
	p.m.mu.Lock()
	observing := p.m.observing
	p.m.mu.Unlock()
	if observing || pathTo(p.m, nk) != "direct" {
		t.Fatal("panel tried performance routing to a peer without the new capability")
	}
	n.m.setAutoRoute(true, &autoRoute{gap: 80 * time.Millisecond, health: autoHealth})
	deadline := time.Now().Add(140 * time.Second)
	for pathTo(p.m, nk) != "node-relay" || pathTo(n.m, pk) != "node-relay" {
		if time.Now().After(deadline) {
			t.Fatalf("did not route in both directions: panel=%+v node=%+v", statusOf(p.m, nk), statusOf(n.m, pk))
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, s := range []Status{statusOf(p.m, nk), statusOf(n.m, pk)} {
		if s.Via != rk || !s.PhysicalDirect.IsValid() || s.DirectRTT < 80*time.Millisecond || s.RTT >= s.DirectRTT/2 {
			t.Fatalf("expected live slow direct and faster relay: %+v", s)
		}
		t.Logf("%s via %s: direct RTT %v, relay RTT %v", s.Key.Short(), rk.Short(), s.DirectRTT, s.RTT)
	}
	// Leave discovery and health probes alone, but make the relayed copies the only way an RPC succeeds.
	cutDirect.Store(true)
	checkRPC("relay-only request and response")
	cutDirect.Store(false)
	r.m.SetNodeRelay(false)
	checkRPC("relay failed, direct copy still delivers")
	waitPath(t, p.m, nk, "direct")
	waitPath(t, n.m, pk, "direct")
	checkRPC("health checks restored direct")

	// Reinstall the already-proven route to isolate switch-off from the health check's ten-minute ban.
	r.m.SetNodeRelay(true)
	for m, peer := range map[*Mesh]Key{p.m: nk, n.m: pk} {
		m.bind.mu.Lock()
		m.bind.peers[peer].perfVia = rk
		m.bind.mu.Unlock()
		if pathTo(m, peer) != "node-relay" {
			t.Fatal("switch-off setup did not activate the relay")
		}
	}
	p.m.SetAutoRoute(false)
	if pathTo(p.m, nk) != "direct" {
		t.Fatal("disabling the panel did not restore direct immediately")
	}
	waitPath(t, n.m, pk, "direct")
	checkRPC("panel switch off")
}

type panelRouteRPC struct {
	nagiv1.UnimplementedMeshServiceServer
	nagiv1.UnimplementedLogServiceServer
	nagiv1.UnimplementedLogCopyServiceServer
	m      *Mesh
	caller Key
}

func (s *panelRouteRPC) authorize(ctx context.Context) error {
	if k, ok := Caller(ctx, s.m); !ok || k != s.caller {
		return status.Error(codes.PermissionDenied, "expected the panel, not its relay")
	}
	return nil
}

func (s *panelRouteRPC) QueryLogs(ctx context.Context, q *nagiv1.LogQuery) (*nagiv1.LogPage, error) {
	return &nagiv1.LogPage{NextAfter: q.GetAfter() + 2}, s.authorize(ctx)
}

func (s *panelRouteRPC) QueryMetrics(ctx context.Context, q *nagiv1.QueryMetricsRequest) (*nagiv1.QueryMetricsResponse, error) {
	return &nagiv1.QueryMetricsResponse{Series: []*nagiv1.MetricSeries{{Name: q.GetPrefix() + ".read"}}}, s.authorize(ctx)
}

func (s *panelRouteRPC) VolumeDownload(_ *nagiv1.VolumeFileRef, stream nagiv1.MeshService_VolumeDownloadServer) error {
	if err := s.authorize(stream.Context()); err != nil {
		return err
	}
	return stream.Send(&nagiv1.VolumeFileChunk{Data: []byte("replica data")})
}

func (s *panelRouteRPC) VolumeUpload(stream nagiv1.MeshService_VolumeUploadServer) error {
	if err := s.authorize(stream.Context()); err != nil {
		return err
	}
	if chunk, err := stream.Recv(); err != nil || string(chunk.GetData()) != "uploaded data" {
		return status.Error(codes.InvalidArgument, "unexpected upload contents")
	}
	return stream.SendAndClose(&nagiv1.VolumeUploadResponse{Size: 13})
}

func (s *panelRouteRPC) PushLogs(ctx context.Context, b *nagiv1.LogCopyBatch) (*nagiv1.LogReceipt, error) {
	return &nagiv1.LogReceipt{After: b.GetThrough()}, s.authorize(ctx)
}

func TestRouteWindowDistinguishesTimeoutsFromMissingSamples(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	peer, relay := Key{1}, Key{2}
	logRouteWindow(log, peer, Key{}, Key{}, "waiting_for_confirmation", time.Unix(200, 0), PathAdvice{
		Sufficient: true, Via: relay, Paths: []PathReport{{Via: relay,
			Small: PathStats{Measured: 40, Lost: 3, Skipped: 5, P50: 12 * time.Millisecond, P90: 33 * time.Millisecond},
			Large: PathStats{Measured: 30, Lost: 30, Skipped: 7},
		}},
	})
	var got struct {
		Event     string              `json:"route_event"`
		Peer      string              `json:"mesh_peer"`
		Current   string              `json:"current_via"`
		Suggested string              `json:"suggested_via"`
		Probes    []routeProbeHistory `json:"probes"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil || got.Event != "waiting_for_confirmation" || got.Peer != peer.hex() || got.Current != "" || got.Suggested != relay.hex() || len(got.Probes) != 2 {
		t.Fatalf("wrong observation record: %s (%v)", &buf, err)
	}
	small, large := got.Probes[0], got.Probes[1]
	if small.Bytes != 256 || small.Measured != 40 || small.Failed != 3 || small.Skipped != 5 || small.P50MS == nil || *small.P50MS != 12 || small.P90MS == nil || *small.P90MS != 33 ||
		large.Bytes != 1253 || large.Measured != 30 || large.Failed != 30 || large.Skipped != 7 || large.P50MS != nil || large.P90MS != nil {
		t.Fatalf("wrong per-size evidence: %s", &buf)
	}
}

func TestRouteTrafficDoesNotAttributeMixedRelaysToOneHop(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	p := &peerState{key: Key{1}}
	tx := &p.routeTx[routeDuplicate]
	tx.sent(Key{2}, 120, true)
	tx.sent(Key{3}, 270, true)
	tx.sent(Key{3}, 900, false)
	start := time.Unix(200, 0)
	logRouteTraffic(log, []*peerState{p}, start, start.Add(time.Minute))
	var got struct {
		TX []routeTraffic `json:"route_tx"`
	}
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil || len(got.TX) != 1 || got.TX[0] != (routeTraffic{Path: "performance_copy", Mixed: true, Bytes: 390, Errors: 1}) {
		t.Fatalf("wrong mixed relay accounting: %s (%v)", &buf, err)
	}
	buf.Reset()
	logRouteTraffic(log, []*peerState{p}, start.Add(time.Minute), start.Add(2*time.Minute))
	if buf.Len() != 0 {
		t.Fatalf("quiet window replayed old bytes: %s", &buf)
	}
}

// TestAutoRouteSwitchAndFallBack 用真实的三个节点：A、B 直连，R 在中转池里。比较结果换成可控的假建议，
// 测执行层本身：连续两个窗口才切、切换时同一条 TCP 连接不断、新连接跟着走中转而不走 QUIC、
// 已有的 QUIC 连接留在直连、R 中途断了经健康检查几秒内回到直连并暂停用它、关掉开关立即回到直连。
func TestAutoRouteSwitchAndFallBack(t *testing.T) {
	t.Parallel()
	a, b := newNodeConfig(t, Config{}), newNodeConfig(t, Config{})
	r := newNodeConfig(t, Config{NodeRelay: true, NoQUIC: true})
	ak, bk, rk := a.m.PublicKey(), b.m.PublicKey(), r.m.PublicKey()
	on := true
	_ = r.m.SetPeers([]Peer{{Key: ak, Endpoints: local(a.port)}, {Key: bk, Endpoints: local(b.port)}})
	_ = a.m.SetPeers([]Peer{{Key: rk, Endpoints: local(r.port), NodeRelayEnabled: &on, RelayPool: true}, {Key: bk, Endpoints: local(b.port)}})
	_ = b.m.SetPeers([]Peer{{Key: rk, Endpoints: local(r.port), NodeRelayEnabled: &on, RelayPool: true}, {Key: ak, Endpoints: local(a.port)}})
	for _, pair := range []struct{ from, to testNode }{{a, b}, {b, a}, {a, r}, {b, r}, {r, a}, {r, b}} {
		waitPath(t, pair.from.m, pair.to.m.PublicKey(), "direct")
	}

	// 已有的 QUIC 连接：切换前建好，切换后仍然能用、仍然是直连的那条（不迁移、不断）。
	quicConn := quicEchoConnection(t, a, b)
	// 隧道里的 TCP 连接：经 WireGuard，切换时对端公钥不变，同一条连接接着用。
	ln, err := b.m.Listen(7300)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	wg, err := a.m.dialWireGuard(ctx, bk, 7300)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wg.Close() })
	roundTrip := func(c net.Conn, what string) {
		t.Helper()
		msg := []byte("ping-" + what)
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Write(msg); err != nil {
			t.Fatalf("%s write: %v", what, err)
		}
		buf := make([]byte, len(msg))
		if _, err := io.ReadFull(c, buf); err != nil || string(buf) != string(msg) {
			t.Fatalf("%s echo: %q %v", what, buf, err)
		}
	}
	roundTrip(wg, "before")

	// 假的比较：每个窗口都建议经 R。
	var mu sync.Mutex
	advise, windows := rk, 0
	ar := &autoRoute{gap: 50 * time.Millisecond, busy: 0, health: 100 * time.Millisecond}
	ar.observe = func(_ context.Context, peer Key, relays []Key) PathAdvice {
		mu.Lock()
		defer mu.Unlock()
		if peer != bk {
			return PathAdvice{}
		}
		windows++
		return PathAdvice{Sufficient: true, Via: advise, Paths: []PathReport{{}, {Via: rk}}}
	}
	a.m.setAutoRoute(true, ar)
	waitPath(t, a.m, bk, "node-relay")
	mu.Lock()
	if windows < autoStreak {
		t.Fatalf("switched after %d windows, want at least %d", windows, autoStreak)
	}
	mu.Unlock()
	if s := statusOf(a.m, bk); s.Via != rk || !s.PhysicalDirect.IsValid() {
		t.Fatalf("relay status: %+v", s)
	}
	// 同一条连接接着用，而且真的经 R：R 的转发计数在涨。
	before, _ := r.m.RelayBytes()
	roundTrip(wg, "relayed")
	if after, _ := r.m.RelayBytes(); after == before {
		t.Fatal("traffic did not go through R")
	}
	roundTrip(quicConn, "existing-quic")
	// 新连接走 WireGuard（跟着走中转），不是 QUIC。
	fresh, err := a.m.Dial(ctx, bk, 7300)
	if err != nil {
		t.Fatal(err)
	}
	if _, isQUIC := fresh.(*quicStream); isQUIC {
		t.Fatal("new connection used QUIC while routed through R")
	}
	roundTrip(fresh, "fresh")
	_ = fresh.Close()
	// An open old QUIC connection and a new tunnel really send in parallel.
	// Reading the chosen path alone would incorrectly attribute all A's bytes to R.
	readSends := func(n testNode, peer Key) map[string]routeTraffic {
		t.Helper()
		n.m.bind.mu.Lock()
		p := n.m.bind.peers[peer]
		n.m.bind.mu.Unlock()
		var buf bytes.Buffer
		now := time.Now()
		logRouteTraffic(slog.New(slog.NewJSONHandler(&buf, nil)), []*peerState{p}, now.Add(-time.Minute), now)
		var logged struct {
			Peer string         `json:"mesh_peer"`
			TX   []routeTraffic `json:"route_tx"`
		}
		if err := json.Unmarshal(buf.Bytes(), &logged); err != nil || logged.Peer != peer.hex() {
			t.Fatalf("wrong route history: %s (%v)", &buf, err)
		}
		paths := make(map[string]routeTraffic)
		for _, tx := range logged.TX {
			paths[tx.Path] = tx
		}
		return paths
	}
	fromA, fromB := readSends(a, bk), readSends(b, ak)
	if fromA["direct"].Bytes == 0 || fromA["quic"].Bytes == 0 || fromA["performance_copy"].Bytes == 0 || fromA["performance_copy"].Via != rk.hex() {
		t.Fatalf("A should send direct QUIC and duplicate its tunnel traffic via R: %+v", fromA)
	}
	if fromB["direct"].Bytes == 0 || fromB["performance_copy"].Bytes != 0 {
		t.Fatalf("B should reply directly, without a performance copy: %+v", fromB)
	}

	// 双发：直连 A → B 断了（R 还通），同一条连接照样马上收到回显，经 R 的那份送到了。
	cutDirect := atomic.Bool{}
	dropFor(t, func(from uint16, to netip.AddrPort) bool {
		return cutDirect.Load() && from == a.port && to.Port() == b.port
	})
	cutDirect.Store(true)
	quick := func(what string) {
		t.Helper()
		start := time.Now()
		roundTrip(wg, what)
		// 健康检查每次探测最多等 800 ms、连续 3 次才回退；只发一条路时要等它回退再等 TCP 重传，远超这个时间。
		if d := time.Since(start); d > 500*time.Millisecond {
			t.Fatalf("%s took %v", what, d)
		}
	}
	quick("direct-cut")
	cutDirect.Store(false)

	// R 不再转发给 B（例如 R 和 B 之间断了）：双发的直连那份马上送到，不等回退；
	// 健康检查连续失败后回到直连，之后不再选 R。
	r.m.SetNodeRelay(false)
	start := time.Now()
	quick("relay-cut")
	if p := pathTo(a.m, bk); p != "node-relay" {
		t.Fatalf("fell back before the relay-cut echo was checked: %s", p)
	}
	waitPath(t, a.m, bk, "direct")
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("fallback took %v", d)
	}
	roundTrip(wg, "fallback")
	r.m.SetNodeRelay(true)
	time.Sleep(500 * time.Millisecond) // 好几个窗口都建议 R，但 R 暂停使用中
	if p := pathTo(a.m, bk); p != "direct" {
		t.Fatalf("banned relay reused: %s", p)
	}

	// 关掉开关：所有性能路线立即恢复直连。
	a.m.bind.mu.Lock()
	a.m.bind.peers[bk].perfVia = rk
	a.m.bind.mu.Unlock()
	if p := pathTo(a.m, bk); p != "node-relay" {
		t.Fatalf("setup: %s", p)
	}
	a.m.SetAutoRoute(false)
	if p := pathTo(a.m, bk); p != "direct" || a.m.AutoRoute() {
		t.Fatalf("switch off kept relay: %s", p)
	}
	roundTrip(wg, "off")
}

func statusOf(m *Mesh, k Key) Status {
	for _, s := range m.Status() {
		if s.Key == k {
			return s
		}
	}
	return Status{}
}

// TestAutoRouteApply 测切换规则：期望值按 docs/mesh.md#自动切路 的规则推出来。
func TestAutoRouteApply(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := newBind(Key{8}, false, 0, 0, log)
	peer, r1, r2 := PublicKey(Key{16}), PublicKey(Key{24}), PublicKey(Key{32})
	on := true
	b.setPeers([]Peer{{Key: peer}, {Key: r1, NodeRelayEnabled: &on, RelayPool: true}, {Key: r2, NodeRelayEnabled: &on, RelayPool: true}})
	m := &Mesh{bind: b, log: log}
	a := &autoRoute{m: m, state: map[Key]*routeState{}, heavy: map[Key]bool{}}
	t0 := time.Now()
	advise := func(via Key) PathAdvice { return PathAdvice{Sufficient: true, Via: via} }
	cur := func() Key { return b.peers[peer].perfVia }
	at := func(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }

	a.apply(peer, advise(r1), at(0))
	if cur() != (Key{}) {
		t.Fatal("switched after one window")
	}
	a.apply(peer, PathAdvice{}, at(4)) // 证据不足：连续计数清零，路线不动
	a.apply(peer, advise(r1), at(8))
	if cur() != (Key{}) {
		t.Fatal("insufficient window did not reset the streak")
	}
	a.apply(peer, advise(r1), at(12))
	if cur() != r1 {
		t.Fatal("two consistent windows did not switch")
	}
	// 试用期：下一个窗口建议别的（这里是 r2），马上回直连，r1 暂停使用。
	a.apply(peer, advise(r2), at(16))
	if cur() != (Key{}) {
		t.Fatal("failed trial kept the relay")
	}
	// 被暂停的 r1 再被建议也当成直连；冷却期内 r2 连续两次也不切。
	a.apply(peer, advise(r1), at(20))
	a.apply(peer, advise(r2), at(20))
	a.apply(peer, advise(r2), at(24))
	if cur() != (Key{}) {
		t.Fatal("switched during cooldown")
	}
	// 冷却（10 分钟）过了：r2 连续两次就切，再一个窗口确认后试用结束。
	a.apply(peer, advise(r2), at(28))
	a.apply(peer, advise(r2), at(32))
	if cur() != r2 {
		t.Fatalf("did not switch after cooldown: %v", cur())
	}
	a.apply(peer, advise(r2), at(36))
	// 试用结束后，一个窗口建议直连不回，连续两个才回（直连不受冷却限制）。
	a.apply(peer, advise(Key{}), at(40))
	if cur() != r2 {
		t.Fatal("one direct window flapped back")
	}
	a.apply(peer, advise(Key{}), at(41))
	if cur() != (Key{}) {
		t.Fatal("two direct windows did not switch back")
	}
	// 健康检查：两次失败不回，第三次回；中间成功一次就重新计数。
	b.peers[peer].perfVia = r2
	fail := []healthResult{{peer: peer, via: r2, failed: true}}
	a.healthDone(fail, at(50))
	a.healthDone(fail, at(50))
	a.healthDone([]healthResult{{peer: peer, via: r2}}, at(50))
	a.healthDone(fail, at(50))
	a.healthDone(fail, at(50))
	if cur() != r2 {
		t.Fatal("non-consecutive failures fell back")
	}
	a.healthDone(fail, at(50))
	if cur() != (Key{}) {
		t.Fatal("three consecutive failures did not fall back")
	}
	// 流量超过中转限速一半的节点对不切到中转。
	a.state = map[Key]*routeState{}
	a.heavy[peer] = true
	a.apply(peer, advise(r1), at(100))
	a.apply(peer, advise(r1), at(104))
	if cur() != (Key{}) {
		t.Fatal("heavy pair moved onto a rate-limited relay")
	}
	// 退出中转池：发包时立即不用它，setPeers 也清掉。
	a.heavy[peer] = false
	a.apply(peer, advise(r1), at(108))
	if cur() != r1 {
		t.Fatal("setup")
	}
	b.setPeers([]Peer{{Key: peer}, {Key: r1, NodeRelayEnabled: &on}, {Key: r2, NodeRelayEnabled: &on, RelayPool: true}})
	if cur() != (Key{}) {
		t.Fatal("leaving the pool kept the route")
	}
}
