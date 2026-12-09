package mesh

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/device"
)

type testNode struct {
	m    *Mesh
	port uint16
}

// testNoQUIC 为 true 时 newNode 建的成员不用 QUIC（测 WireGuard 里的 TCP、FEC 时用）。
// 只在不并行的测试里改（见 dropFor）。
var testNoQUIC bool

// 测试并行运行（t.Parallel），丢包规则按测试登记：任何一条规则要丢就丢，测试结束时去掉自己的规则。
// 规则只按端口匹配，各测试的成员端口不同，互不影响；丢掉所有包的规则（TestTLSRelay）和改 testNoQUIC 的测试
// 不调用 t.Parallel：Go 先跑完不并行的测试，再一起跑并行的，所以它们不会和并行的测试同时运行。
var (
	dropMu    sync.Mutex
	dropRules = map[*testing.T]func(uint16, netip.AddrPort) bool{}
	// dropNow 是 dropRules 的快照，收发包时只读它，不加锁（测速时包很多）。
	dropNow  atomic.Pointer[[]func(uint16, netip.AddrPort) bool]
	dropOnce sync.Once
)

func dropFor(t *testing.T, f func(fromPort uint16, to netip.AddrPort) bool) {
	dropOnce.Do(func() {
		setDropUDP(func(from uint16, to netip.AddrPort) bool {
			if rules := dropNow.Load(); rules != nil {
				for _, r := range *rules {
					if r(from, to) {
						return true
					}
				}
			}
			return false
		})
	})
	update := func() {
		rules := make([]func(uint16, netip.AddrPort) bool, 0, len(dropRules))
		for _, r := range dropRules {
			rules = append(rules, r)
		}
		dropNow.Store(&rules)
	}
	dropMu.Lock()
	dropRules[t] = f
	update()
	dropMu.Unlock()
	t.Cleanup(func() {
		dropMu.Lock()
		delete(dropRules, t)
		update()
		dropMu.Unlock()
	})
}

func newNode(t *testing.T, relay bool) testNode {
	t.Helper()
	return newNodeConfig(t, Config{Relay: relay, NoQUIC: testNoQUIC})
}

func newNodeConfig(t *testing.T, cfg Config) testNode {
	t.Helper()
	_, _ = rand.Read(cfg.PrivateKey[:])
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return testNode{m: m, port: m.Port()}
}

func local(port uint16) []netip.AddrPort {
	return []netip.AddrPort{netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port)}
}

// setup 建一个面板 P 和两个节点 A、B：节点都能直连面板、互相也能直连，并且各有一条到面板的控制连接。
func setup(t *testing.T) (p, a, b testNode) { return setupWith(t, nil) }

// setupWith 同 setup，before 在加成员（也就是开始探测）之前调用，用来设置 dropUDP。
func setupWith(t *testing.T, before func(p, a, b testNode)) (p, a, b testNode) {
	p, a, b = newNode(t, true), newNode(t, false), newNode(t, false)
	if before != nil {
		before(p, a, b)
	}
	pk, ak, bk := p.m.PublicKey(), a.m.PublicKey(), b.m.PublicKey()
	_ = p.m.SetPeers([]Peer{{Key: ak, Endpoints: local(a.port)}, {Key: bk, Endpoints: local(b.port)}})
	_ = a.m.SetPeers([]Peer{{Key: pk, Endpoints: local(p.port)}, {Key: bk, Endpoints: local(b.port), Relays: []Key{pk}}})
	_ = b.m.SetPeers([]Peer{{Key: pk, Endpoints: local(p.port)}, {Key: ak, Endpoints: local(a.port), Relays: []Key{pk}}})
	for _, n := range []testNode{a, b} {
		node := n
		// 节点 → 面板：面板按连接确认发送方，不信任包里写的来源。
		// payload 只在 Link 返回前有效（WireGuard 之后复用这块缓冲区），真的控制连接在返回前就发出去了；
		// 这里另起 goroutine 交给对端，要先复制。返回时清掉原缓冲区，模拟复用：晚读的拿到的是坏包。
		node.m.AttachLink(pk, func(_, dst Key, payload []byte) error {
			defer clear(payload)
			payload = bytes.Clone(payload)
			go p.m.HandleLink(node.m.PublicKey(), dst, payload)
			return nil
		})
		p.m.AttachLink(node.m.PublicKey(), func(src, dst Key, payload []byte) error {
			defer clear(payload)
			payload = bytes.Clone(payload)
			go node.m.HandleLink(src, dst, payload)
			return nil
		})
	}
	return p, a, b
}

// echo 在 B 上监听，从 A 经 mesh 连过去，确认能收发。
func echo(t *testing.T, a, b testNode) {
	t.Helper()
	ln, err := b.m.Listen(7000)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(c, c)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := a.m.Dial(ctx, b.m.PublicKey(), 7000)
	if err != nil {
		t.Fatalf("经 mesh 连接失败：%v", err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("回显不对：%q %v", buf, err)
	}
	if k, ok := b.m.KeyOf(c.LocalAddr()); ok {
		_ = k
	}
}

func pathTo(m *Mesh, k Key) string {
	for _, s := range m.Status() {
		if s.Key == k {
			return s.Path
		}
	}
	return "missing"
}

func waitPath(t *testing.T, m *Mesh, k Key, want string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if pathTo(m, k) == want {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("路径应该是 %s，实际 %s", want, pathTo(m, k))
}

func TestDirect(t *testing.T) {
	t.Parallel()
	_, a, b := setup(t)
	waitPath(t, a.m, b.m.PublicKey(), "direct")
	echo(t, a, b)
}

func TestCloseDuringTraffic(t *testing.T) {
	_, a, b := setupWith(t, func(_, a, b testNode) {
		a.m.SetQUIC(false)
		b.m.SetQUIC(false)
	})
	waitPath(t, a.m, b.m.PublicKey(), "direct")
	ln, err := b.m.Listen(7000)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	received, reader := make(chan struct{}), make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			reader <- err
			return
		}
		defer c.Close()
		var first [1]byte
		if _, err := io.ReadFull(c, first[:]); err != nil {
			reader <- err
			return
		}
		close(received)
		_, err = io.Copy(io.Discard, c)
		reader <- err
	}()
	c, err := a.m.Dial(ctx, b.m.PublicKey(), 7000)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	writer := make(chan struct{})
	go func() {
		defer close(writer)
		buf := make([]byte, 64<<10)
		for {
			if _, err := c.Write(buf); err != nil {
				return
			}
		}
	}()
	select {
	case <-received:
	case err := <-reader:
		t.Fatalf("traffic did not start: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	a.m.Close()
	b.m.Close()
	select {
	case <-writer:
	case <-ctx.Done():
		t.Fatal("writer blocked after mesh closed")
	}
	select {
	case <-reader:
	case <-ctx.Done():
		t.Fatal("reader blocked after mesh closed")
	}
}

func TestUDPRelay(t *testing.T) {
	t.Parallel()
	_, a, b := setupWith(t, func(_, a, b testNode) {
		dropFor(t, func(from uint16, to netip.AddrPort) bool {
			return (from == a.port && to.Port() == b.port) || (from == b.port && to.Port() == a.port)
		})
	})
	waitPath(t, a.m, b.m.PublicKey(), "udp-relay")
	echo(t, a, b)
}

func TestTLSRelay(t *testing.T) {
	_, a, b := setupWith(t, func(_, _, _ testNode) {
		dropFor(t, func(uint16, netip.AddrPort) bool { return true })
	})
	waitPath(t, a.m, b.m.PublicKey(), "tls-relay")
	echo(t, a, b)
}

// TestUDP 经 mesh 收发 UDP：B 从随机端口连 A 开的端口。超过 MTU 的数据报靠 IPv6 分片。
func TestUDP(t *testing.T) {
	t.Parallel()
	_, a, b := setup(t)
	waitPath(t, a.m, b.m.PublicKey(), "direct")
	pc, err := a.m.ListenUDP(0)
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 65536)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if k, ok := a.m.KeyOf(from); !ok || k != b.m.PublicKey() {
				continue
			}
			_, _ = pc.WriteTo(buf[:n], from)
		}
	}()
	port := uint16(pc.LocalAddr().(*net.UDPAddr).Port)
	c, err := b.m.DialUDP(a.m.PublicKey(), port)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for _, size := range []int{5, MTU, 16 << 10} {
		msg := make([]byte, size)
		_, _ = rand.Read(msg)
		got := make([]byte, size+1)
		ok := false
		// UDP 可能丢包（例如 WireGuard 还在握手），多试几次。
		for try := 0; try < 10 && !ok; try++ {
			if _, err := c.Write(msg); err != nil {
				t.Fatal(err)
			}
			_ = c.SetReadDeadline(time.Now().Add(time.Second))
			n, err := c.Read(got)
			ok = err == nil && n == size && string(got[:n]) == string(msg)
		}
		if !ok {
			t.Fatalf("%d 字节的数据报没有原样回来", size)
		}
	}
}

// TestPeerRestart：对端重启（同一私钥、同一端口，会话全丢）后，新连接很快能建立，旧连接很快报错。
// 重启的一方加上成员时就发起握手，这时直连还没确认；要是这个握手包被丢掉，对方会一直用旧会话发包，
// 等 WireGuard 自己重新握手要十几秒。
func TestPeerRestart(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var privB Key
	_, _ = rand.Read(privB[:])
	a := newNode(t, false)
	b, err := New(Config{PrivateKey: privB, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	ka, kb := a.m.PublicKey(), b.PublicKey()
	portB := b.Port()
	_ = a.m.SetPeers([]Peer{{Key: kb, Endpoints: local(portB)}})
	_ = b.SetPeers([]Peer{{Key: ka, Endpoints: local(a.port)}})
	serve := func(m *Mesh) {
		ln, err := m.Listen(7000)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() { _, _ = io.Copy(io.Discard, c) }()
			}
		}()
	}
	serve(b)
	waitPath(t, a.m, kb, "direct")
	old, err := a.m.Dial(context.Background(), kb, 7000)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()

	b.Close()
	time.Sleep(time.Second)
	b, err = New(Config{PrivateKey: privB, Port: portB, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	_ = b.SetPeers([]Peer{{Key: ka, Endpoints: local(a.port)}})
	serve(b)
	start := time.Now()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := a.m.Dial(ctx, kb, 7000)
	if err != nil {
		t.Fatalf("对端重启后 5 秒内没能建立新连接：%v", err)
	}
	c.Close()
	t.Logf("对端重启后 %s 建立新连接", time.Since(start).Round(time.Millisecond))

	// 旧连接：对端已经没有这条连接了，写一下就会收到 RST。
	deadline := time.Now().Add(5 * time.Second)
	for {
		_ = old.SetDeadline(time.Now().Add(200 * time.Millisecond))
		_, werr := old.Write([]byte("x"))
		_, rerr := old.Read(make([]byte, 1))
		var ne net.Error
		if werr != nil || (rerr != nil && !(errors.As(rerr, &ne) && ne.Timeout())) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("对端重启后旧连接 5 秒内没有报错")
		}
	}
}

func TestAddress(t *testing.T) {
	var k Key
	_, _ = rand.Read(k[:])
	a := Address(k)
	if !Prefix.Contains(a) || a != Address(k) {
		t.Fatalf("地址不对：%s", a)
	}
}

func TestUsableEndpoint(t *testing.T) {
	var k Key
	_, _ = rand.Read(k[:])
	for s, want := range map[string]bool{
		"203.0.113.5:51820":                   true,
		"192.168.1.10:51820":                  true, // 内网地址要留着
		"10.0.0.2:51820":                      true,
		"[fd00::1]:51820":                     true,
		"[2001:db8::1]:51820":                 true,
		"[::ffff:203.0.113.5]:51820":          true,
		"203.0.113.5:0":                       false,
		"0.0.0.0:51820":                       false,
		"[::]:51820":                          false,
		"127.0.0.1:51820":                     false,
		"[::1]:51820":                         false,
		"[::ffff:127.0.0.1]:51820":            false,
		"169.254.1.1:51820":                   false,
		"[fe80::1]:51820":                     false,
		"224.0.0.1:51820":                     false,
		"239.1.2.3:51820":                     false,
		"[ff01::1]:51820":                     false,
		"[ff02::1]:51820":                     false,
		"255.255.255.255:51820":               false,
		"[" + Address(k).String() + "]:51820": false,
	} {
		if got := UsableEndpoint(netip.MustParseAddrPort(s)); got != want {
			t.Errorf("%s：得到 %v，应为 %v", s, got, want)
		}
	}
	if UsableEndpoint(netip.AddrPort{}) {
		t.Error("零值不应能用")
	}
}

// 按别人看到的地址判断 NAT：看到的就是本机的公网地址和端口时不在 NAT 后面；
// 同一个出口地址上看到不同的端口时，NAT 按目的地换端口。
func TestNATKind(t *testing.T) {
	pub := netip.MustParseAddr("203.0.113.5")
	lan := netip.MustParseAddr("192.168.1.10")
	ap := func(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }
	cases := []struct {
		local    []netip.Addr
		observed []netip.AddrPort
		want     string
	}{
		{[]netip.Addr{pub}, nil, ""},
		{[]netip.Addr{pub}, []netip.AddrPort{ap("203.0.113.5:51820")}, "none"},
		{[]netip.Addr{lan}, []netip.AddrPort{ap("198.51.100.7:51820")}, "nat"},
		{[]netip.Addr{lan}, []netip.AddrPort{ap("198.51.100.7:40001")}, "nat"},
		{[]netip.Addr{lan}, []netip.AddrPort{ap("198.51.100.7:40001"), ap("198.51.100.7:40002")}, "symmetric"},
		{[]netip.Addr{pub}, []netip.AddrPort{ap("203.0.113.5:40001")}, "nat"},
	}
	for i, c := range cases {
		obs := map[int][]netip.AddrPort{}
		if len(c.observed) > 0 {
			obs[0] = c.observed
		}
		if got := natKind(c.local, 51820, obs); got != c.want {
			t.Errorf("%d: natKind = %q, want %q", i, got, c.want)
		}
	}
	// 备用端口映射成别的端口不算按目的地换端口。
	if got := natKind([]netip.Addr{lan}, 51820, map[int][]netip.AddrPort{0: {ap("198.51.100.7:40001")}, 1: {ap("198.51.100.7:40002")}}); got != "nat" {
		t.Errorf("两个本地端口各一个映射：natKind = %q, want nat", got)
	}
}

// 线路按源端口负载均衡、其中一条链路坏了：A 的主端口发往 B 的包全丢（反方向正常）。
// A 有备用端口时，换一个能通的源端口直连 B；没有备用端口时只能走中转。
func TestExtraPortsAvoidBrokenFlow(t *testing.T) {
	t.Parallel()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	mk := func(extra int, relay bool) testNode {
		var priv Key
		_, _ = rand.Read(priv[:])
		m, err := New(Config{PrivateKey: priv, Relay: relay, ExtraPorts: extra, Logger: quiet})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)
		return testNode{m: m, port: m.Port()}
	}
	p, a, b := mk(0, true), mk(4, false), mk(0, false)
	dropFor(t, func(from uint16, to netip.AddrPort) bool { return from == a.port && to.Port() == b.port })
	pk, ak, bk := p.m.PublicKey(), a.m.PublicKey(), b.m.PublicKey()
	_ = p.m.SetPeers([]Peer{{Key: ak, Endpoints: local(a.port)}, {Key: bk, Endpoints: local(b.port)}})
	_ = a.m.SetPeers([]Peer{{Key: pk, Endpoints: local(p.port)}, {Key: bk, Endpoints: local(b.port), Relays: []Key{pk}}})
	_ = b.m.SetPeers([]Peer{{Key: pk, Endpoints: local(p.port)}, {Key: ak, Endpoints: local(a.port), Relays: []Key{pk}}})
	waitPath(t, a.m, bk, "direct")
	for _, s := range a.m.Status() {
		if s.Key == bk && (s.LocalPort == a.port || s.LocalPort == 0) {
			t.Fatalf("A 到 B 应该用备用端口，实际本地端口 %d（主端口 %d）", s.LocalPort, a.port)
		}
	}
	echo(t, a, b)
	echo(t, b, a)
}

// A、B 之间直连不通、都和 R 直连：经 R 中转（node-relay），不绕到面板。
// R 关掉中转以后，A 发过去的包被丢，过一会儿 A 不再用 R，改走面板。
func TestNodeRelay(t *testing.T) {
	t.Parallel()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	mk := func(relay, nodeRelay bool) testNode {
		var priv Key
		_, _ = rand.Read(priv[:])
		m, err := New(Config{PrivateKey: priv, Relay: relay, NodeRelay: nodeRelay, Logger: quiet})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)
		return testNode{m: m, port: m.Port()}
	}
	p, a, b, r := mk(true, false), mk(false, true), mk(false, true), mk(false, true)
	dropFor(t, func(from uint16, to netip.AddrPort) bool {
		return (from == a.port && to.Port() == b.port) || (from == b.port && to.Port() == a.port)
	})
	pk, ak, bk, rk := p.m.PublicKey(), a.m.PublicKey(), b.m.PublicKey(), r.m.PublicKey()
	_ = p.m.SetPeers([]Peer{{Key: ak, Endpoints: local(a.port)}, {Key: bk, Endpoints: local(b.port)}, {Key: rk, Endpoints: local(r.port)}})
	_ = r.m.SetPeers([]Peer{{Key: pk, Endpoints: local(p.port)}, {Key: ak, Endpoints: local(a.port), Relays: []Key{pk}}, {Key: bk, Endpoints: local(b.port), Relays: []Key{pk}}})
	on := true
	peers := func(other Key, relays []Key) []Peer {
		return []Peer{{Key: pk, Endpoints: local(p.port)}, {Key: rk, Endpoints: local(r.port), Relays: []Key{pk}, NodeRelayEnabled: &on},
			{Key: other, Endpoints: local(map[Key]uint16{ak: a.port, bk: b.port}[other]), Relays: []Key{pk}, NodeRelays: relays}}
	}
	_ = a.m.SetPeers(peers(bk, nil))
	_ = b.m.SetPeers(peers(ak, nil))
	// 和面板一样：R 和两端都直连了才把它当中转节点。
	for _, w := range []struct {
		n testNode
		k Key
	}{{a, rk}, {b, rk}, {r, ak}, {r, bk}} {
		waitPath(t, w.n.m, w.k, "direct")
	}
	_ = a.m.SetPeers(peers(bk, []Key{rk}))
	_ = b.m.SetPeers(peers(ak, []Key{rk}))
	waitPath(t, a.m, bk, "node-relay")
	echo(t, a, b)
	if r.m.bind.relayRx.Load() == 0 {
		for _, x := range []testNode{a, b, r} {
			for _, st := range x.m.Status() {
				t.Logf("%s -> %s: %s via %s", x.m.PublicKey().Short(), st.Key.Short(), st.Path, st.Via.Short())
			}
		}
		t.Logf("panel relay rx %d", p.m.bind.relayRx.Load())
		t.Fatal("R 没有替 A、B 中转")
	}
	// 当前排名移除 R 后仍保留实际在用项，但失败以后不能再凭保留项自行重试。
	_ = a.m.SetPeers(peers(bk, nil))
	waitPath(t, a.m, bk, "node-relay")

	// R 关掉中转：A 经 R 发的包没有回音，relayProbe 以后改走面板。
	r.m.SetNodeRelay(false)
	deadline := time.Now().Add(3 * relayProbe)
	for time.Now().Before(deadline) && pathTo(a.m, bk) != "udp-relay" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		if c, err := a.m.Dial(ctx, bk, 7001); err == nil {
			c.Close()
		}
		cancel()
		time.Sleep(500 * time.Millisecond)
	}
	if got := pathTo(a.m, bk); got != "udp-relay" {
		t.Fatalf("R 不中转以后 A 到 B 应该改走面板，实际 %s", got)
	}
	if s := a.m.ProbePath(context.Background(), bk, rk, 256); !errors.Is(s.Err, ErrProbePath) {
		t.Fatalf("failed pin survived candidate removal: %+v", s)
	}
	echo(t, b, a)
}

// 预共享密钥（见 docs/mesh.md#预共享密钥）：两端一致时隧道照常通、状态显示启用；只有一端设了时握手不上，
// 说明密钥确实参与了握手；运行中换密钥，已有的 TCP 连接不断，WireGuard 里配置的就是新密钥。
func TestPresharedKey(t *testing.T) {
	cfg := Config{NoQUIC: true, NoFEC: true}
	pair := func(t *testing.T, pa, pb Key) (testNode, testNode) {
		a, b := newNodeConfig(t, cfg), newNodeConfig(t, cfg)
		_ = a.m.SetPeers([]Peer{{Key: b.m.PublicKey(), Endpoints: local(b.port), PSK: pa}})
		_ = b.m.SetPeers([]Peer{{Key: a.m.PublicKey(), Endpoints: local(a.port), PSK: pb}})
		return a, b
	}
	var psk, other Key
	_, _ = rand.Read(psk[:])
	_, _ = rand.Read(other[:])
	status := func(m *Mesh, k Key) Status {
		for _, s := range m.Status() {
			if s.Key == k {
				return s
			}
		}
		return Status{}
	}

	t.Run("mismatch", func(t *testing.T) {
		t.Parallel()
		a, b := pair(t, psk, Key{})
		waitPath(t, a.m, b.m.PublicKey(), "direct")
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if c, err := a.m.Dial(ctx, b.m.PublicKey(), 7000); err == nil {
			c.Close()
			t.Fatal("只有一端设了 PSK 时不应该连得上")
		}
		if s := status(a.m, b.m.PublicKey()); s.PSK || !s.LastHandshake.IsZero() {
			t.Fatalf("握手不应该成功：%+v", s)
		}
	})

	t.Run("match and rotate", func(t *testing.T) {
		t.Parallel()
		a, b := pair(t, psk, psk)
		echo(t, a, b)
		if !status(a.m, b.m.PublicKey()).PSK || !status(b.m, a.m.PublicKey()).PSK {
			t.Fatal("两端一致、握手成功后应该显示启用了 PSK")
		}
		ln, err := b.m.Listen(7001)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			if c, err := ln.Accept(); err == nil {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := a.m.Dial(ctx, b.m.PublicKey(), 7001)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		roundtrip := func() {
			t.Helper()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			buf := make([]byte, 4)
			if _, err := c.Write([]byte("ping")); err != nil {
				t.Fatal(err)
			}
			if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ping" {
				t.Fatalf("轮换后已有的连接断了：%q %v", buf, err)
			}
		}
		roundtrip()
		// 轮换：两端先后换成新密钥，会话保留到下一次握手。
		_ = a.m.SetPeers([]Peer{{Key: b.m.PublicKey(), Endpoints: local(b.port), PSK: other}})
		roundtrip()
		_ = b.m.SetPeers([]Peer{{Key: a.m.PublicKey(), Endpoints: local(a.port), PSK: other}})
		roundtrip()
		for _, m := range []*Mesh{a.m, b.m} {
			cfg, _ := m.dev.IpcGet()
			if !strings.Contains(cfg, "preshared_key="+other.hex()) || strings.Contains(cfg, psk.hex()) {
				t.Fatal("WireGuard 里应该换成新密钥")
			}
		}
		if !status(a.m, b.m.PublicKey()).PSK {
			t.Fatal("轮换后、下一次握手之前仍算启用")
		}
		// 不等 2 分钟：作废两端的会话逼它马上重新握手，同一条连接接着能用，说明新握手用的是新密钥。
		before := status(a.m, b.m.PublicKey()).LastHandshake
		for _, x := range []struct {
			m *Mesh
			k Key
		}{{a.m, b.m.PublicKey()}, {b.m, a.m.PublicKey()}} {
			x.m.dev.LookupPeer(device.NoisePublicKey(x.k)).ExpireCurrentKeypairs()
		}
		time.Sleep(1100 * time.Millisecond) // 握手时间按秒记
		roundtrip()
		if s := status(a.m, b.m.PublicKey()); !s.LastHandshake.After(before) || !s.PSK {
			t.Fatalf("应该用新密钥重新握手：%v → %v", before, s.LastHandshake)
		}
		// 去掉 PSK（对方降级到旧版本）：配置里清零。
		_ = a.m.SetPeers([]Peer{{Key: b.m.PublicKey(), Endpoints: local(b.port)}})
		if cfg, _ := a.m.dev.IpcGet(); strings.Contains(cfg, other.hex()) || status(a.m, b.m.PublicKey()).PSK {
			t.Fatal("去掉 PSK 以后不应再用")
		}
	})
}
