package mesh

import (
	"context"
	"io"
	"testing"
	"time"
)

// 已有的 QUIC 连接开不了新流时，Dial 不能把调用方的时间全耗在 QUIC 上：几秒后回退到 WireGuard 里的 TCP，
// 在调用方 10 秒的期限内连上（跨节点入口的 tryRemote 就是 10 秒，耗尽时 Caddy 回 502）。
func TestDialFallsBackWhenQUICStreamsStall(t *testing.T) {
	t.Parallel()
	_, a, b := setup(t)
	bk := b.m.PublicKey()
	waitPath(t, a.m, bk, "direct")
	ln, err := b.m.Listen(7300)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); c.Close() }()
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = a.m.quic.open(ctx, bk, 7199)
	waitQUIC(t, a.m, bk)

	// 用完 B 允许 A 开的流：直接在 QUIC 连接上开流、不发端口头，B 一直等头，流不释放，之后开流就一直等。
	a.m.quic.mu.Lock()
	qc := a.m.quic.conns[bk]
	a.m.quic.mu.Unlock()
	for i := 0; ; i++ {
		octx, ocancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, err := qc.OpenStreamSync(octx)
		ocancel()
		if err != nil {
			if i == 0 {
				t.Fatalf("could not open any stream: %v", err)
			}
			break
		}
		if i > 10000 {
			t.Fatal("stream limit never reached")
		}
	}

	c, err := a.m.Dial(ctx, bk, 7300)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, ok := c.(*quicStream); ok {
		t.Fatal("stalled QUIC connection must not be used")
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo over fallback: %q %v", buf, err)
	}
}
