package mesh

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

func quicTo(m *Mesh, k Key) bool {
	for _, s := range m.Status() {
		if s.Key == k {
			return s.QUIC
		}
	}
	return false
}

func waitQUIC(t *testing.T, m *Mesh, k Key) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !quicTo(m, k) {
		if time.Now().After(deadline) {
			t.Fatal("15 秒内没有建好 QUIC 连接")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestQUIC：两端都支持、直连时，mesh 上的 TCP 连接走 QUIC；对方照常按 mesh 地址认出调用方，
// 半关闭（CloseWrite）以后还能收到回复。
func TestQUIC(t *testing.T) {
	t.Parallel()
	_, a, b := setup(t)
	waitPath(t, a.m, b.m.PublicKey(), "direct")
	ln, err := b.m.Listen(7100)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	caller := make(chan Key, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		k, _ := b.m.KeyOf(c.RemoteAddr())
		caller <- k
		got, _ := io.ReadAll(c) // 读到对方 CloseWrite
		_, _ = c.Write(append([]byte("got "), got...))
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// 第一次 Dial 可能赶在 QUIC 建好之前，先等它建好。
	_, _ = a.m.quic.open(ctx, b.m.PublicKey(), 7199)
	waitQUIC(t, a.m, b.m.PublicKey())
	c, err := a.m.Dial(ctx, b.m.PublicKey(), 7100)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, ok := c.(*quicStream); !ok {
		t.Fatalf("应该走 QUIC，实际是 %T", c)
	}
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := c.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	reply, err := io.ReadAll(c)
	if err != nil || string(reply) != "got hello" {
		t.Fatalf("半关闭以后的回复不对：%q %v", reply, err)
	}
	if k := <-caller; k != a.m.PublicKey() {
		t.Fatal("对方没有认出调用方")
	}
}

// TestQUICOldPeer：对端不支持 QUIC（旧版本）时走 WireGuard 里的 TCP。
func TestQUICOldPeer(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var pa, pb Key
	_, _ = rand.Read(pa[:])
	_, _ = rand.Read(pb[:])
	ma, err := New(Config{PrivateKey: pa, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	defer ma.Close()
	mb, err := New(Config{PrivateKey: pb, NoQUIC: true, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	defer mb.Close()
	_ = ma.SetPeers([]Peer{{Key: mb.PublicKey(), Endpoints: local(mb.Port())}})
	_ = mb.SetPeers([]Peer{{Key: ma.PublicKey(), Endpoints: local(ma.Port())}})
	waitPath(t, ma, mb.PublicKey(), "direct")
	time.Sleep(3 * time.Second) // 等能力包
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ln, err := mb.Listen(7100)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			_, _ = io.Copy(c, c)
		}
	}()
	c, err := ma.Dial(ctx, mb.PublicKey(), 7100)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, ok := c.(*quicStream); ok || quicTo(ma, mb.PublicKey()) {
		t.Fatal("对端不支持 QUIC，不应该用")
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = c.Write([]byte("hi"))
	buf := make([]byte, 2)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hi" {
		t.Fatalf("回显不对：%q %v", buf, err)
	}
}

// TestQUICBadProof：拿不出和对方的共享密钥（冒充别人）时，QUIC 连接建不起来。
func TestQUICBadProof(t *testing.T) {
	t.Parallel()
	for name, routed := range map[string]bool{"legacy": false, "routed": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newNodeConfig(t, Config{ExperimentalQUICRouting: routed})
			b := newNodeConfig(t, Config{ExperimentalQUICRouting: routed})
			_ = a.m.SetPeers([]Peer{{Key: b.m.PublicKey(), Endpoints: local(b.port)}})
			_ = b.m.SetPeers([]Peer{{Key: a.m.PublicKey(), Endpoints: local(a.port)}})
			waitPath(t, a.m, b.m.PublicKey(), "direct")
			addr, _, ok := a.m.quic.peerFor(b.m.PublicKey())
			for i := 0; !ok && i < 50; i++ {
				time.Sleep(100 * time.Millisecond)
				addr, _, ok = a.m.quic.peerFor(b.m.PublicKey())
			}
			if !ok || (addr == quicLogicalAddr(b.m.PublicKey())) != routed {
				t.Fatalf("wrong QUIC address for %s: %v, available=%v", name, addr, ok)
			}
			var wrong [32]byte
			_, _ = rand.Read(wrong[:])
			if _, err := a.m.quic.dial(context.Background(), b.m.PublicKey(), addr, wrong); err == nil {
				t.Fatal("身份证明不对也连上了")
			}
		})
	}
}

// 首个能力包丢失时，握手可能先于重发的能力包到达；合法成员仍须在原有期限内建立 QUIC 并传输数据。
func TestQUICFirstCapabilitiesLost(t *testing.T) {
	for _, dropFirst := range []bool{false, true} {
		name := "delivered"
		if dropFirst {
			name = "lost"
		}
		t.Run(name, func(t *testing.T) {
			a, b := newNode(t, false), newNode(t, false)
			ak, bk := a.m.PublicKey(), b.m.PublicKey()
			if bytes.Compare(ak[:], bk[:]) > 0 {
				a, b = b, a
				ak, bk = bk, ak
			}
			var seen, dropped atomic.Int64
			tap := func(c *net.UDPConn, pkt []byte, to netip.AddrPort) bool {
				if uint16(c.LocalAddr().(*net.UDPAddr).Port) != a.port || to.Port() != b.port {
					return false
				}
				m, ok := parse(pkt)
				if !ok || m.typ != typeCaps {
					return false
				}
				if seen.Add(1) == 1 && dropFirst {
					dropped.Add(1)
					return true
				}
				return false
			}
			tapUDP.Store(&tap)
			t.Cleanup(func() {
				tapUDP.Store(nil)
				t.Logf("能力通告：发送 %d，丢弃 %d", seen.Load(), dropped.Load())
			})
			// 公钥小的一方先加对端，固定已经复现的能力包与握手乱序；不并行，避免和别的 tapUDP 测试互换钩子。
			if err := a.m.SetPeers([]Peer{{Key: bk, Endpoints: local(b.port)}}); err != nil {
				t.Fatal(err)
			}
			if err := b.m.SetPeers([]Peer{{Key: ak, Endpoints: local(a.port)}}); err != nil {
				t.Fatal(err)
			}
			waitPath(t, a.m, bk, "direct")
			waitQUIC(t, a.m, bk)
			waitQUIC(t, b.m, ak)
			c := quicEchoConnection(t, a, b)
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			msg := []byte("QUIC before capability retransmission")
			if _, err := c.Write(msg); err != nil {
				t.Fatal(err)
			}
			got := make([]byte, len(msg))
			if _, err := io.ReadFull(c, got); err != nil || !bytes.Equal(got, msg) {
				t.Fatalf("QUIC 回显不对：%q %v", got, err)
			}
			want := int64(0)
			if dropFirst {
				want = 1
			}
			if seen.Load() == 0 || dropped.Load() != want {
				t.Fatalf("能力通告注入未生效：发送 %d，丢弃 %d，预期丢弃 %d", seen.Load(), dropped.Load(), want)
			}
		})
	}
}

func TestQUICCapabilitiesBeforeDirectPath(t *testing.T) {
	a, b := newNode(t, false), newNode(t, false)
	ak, bk := a.m.PublicKey(), b.m.PublicKey()
	if bytes.Compare(ak[:], bk[:]) > 0 {
		a, b = b, a
		ak, bk = bk, ak
	}
	if err := a.m.SetPeers([]Peer{{Key: bk}}); err != nil {
		t.Fatal(err)
	}
	if err := b.m.SetPeers([]Peer{{Key: ak}}); err != nil {
		t.Fatal(err)
	}
	// 先送达已认证的能力包，再让双方发现直连，复现合法的 UDP 控制包乱序。
	bb := b.m.bind
	bb.mu.Lock()
	caps := bb.capsPacket(bb.peers[ak])
	sock := bb.sock(0)
	bb.mu.Unlock()
	if _, err := sock.WriteToUDPAddrPort(caps, local(a.port)[0]); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		a.m.bind.mu.Lock()
		known := a.m.bind.peers[bk].has(capQUIC, time.Now())
		a.m.bind.mu.Unlock()
		if known {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("未收到能力包")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if err := a.m.SetPeers([]Peer{{Key: bk, Endpoints: local(b.port)}}); err != nil {
		t.Fatal(err)
	}
	if err := b.m.SetPeers([]Peer{{Key: ak, Endpoints: local(a.port)}}); err != nil {
		t.Fatal(err)
	}
	waitPath(t, a.m, bk, "direct")
	waitPath(t, b.m, ak, "direct")
	waitQUIC(t, a.m, bk)
}

var _ net.Conn = (*quicStream)(nil)
