package nodes

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SIPC/nagi/internal/pkg/db"
	"github.com/SIPC/nagi/internal/pkg/mesh"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/sealer"
	"github.com/SIPC/nagi/internal/server/store"
)

// 面板下发 PSK（见 docs/mesh.md#预共享密钥）：两端都上报支持才给这一对发；每对不同、两端拿到的一样；
// 根密钥加密存进数据库，备用面板同步后算出同样的；轮换后每一对都换掉；隔离的节点拿不到新的。
func TestMeshPSKDistribution(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.OpenMigrated(ctx, filepath.Join(dir, "panel.db"), store.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	key, _ := sealer.Load(filepath.Join(dir, "master.key"))
	q := store.New(d)
	r := NewRegistry(q, slog.New(slog.DiscardHandler), key, nil)
	pm, err := mesh.New(mesh.Config{PrivateKey: randKey(), NoQUIC: true, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	defer pm.Close()
	r.SetMesh(pm, "panel")
	panel := pm.PublicKey()

	conn := func(id string, psk bool) (*Conn, mesh.Key) {
		k := mesh.PublicKey(randKey())
		if err := q.CreateNode(ctx, store.CreateNodeParams{ID: id, Name: id, MeshKey: k[:]}); err != nil {
			t.Fatal(err)
		}
		c := &Conn{NodeID: id, name: id, meshKey: k[:], mesh: &nagiv1.MeshInfo{PublicKey: k[:], Port: 1, Psk: psk}}
		r.conns[id] = c
		return c, k
	}
	a, ak := conn("a", true)
	b, bk := conn("b", true)
	o, ok := conn("old", false)
	// pskOf 返回发给 to 的成员列表里 peer 的 PSK 和代次。
	pskOf := func(to *Conn, peer mesh.Key) ([]byte, uint64) {
		cfg := r.meshConfig(to)
		for _, mp := range cfg.GetPeers() {
			if bytes.Equal(mp.GetPublicKey(), peer[:]) {
				return mp.GetPsk(), cfg.GetPskEpoch()
			}
		}
		t.Fatalf("成员列表里没有 %s", peer.Short())
		return nil, 0
	}

	// 还没有根密钥（面板刚升级、RunMeshPSK 还没跑）：谁也不发。
	if p, e := pskOf(a, bk); p != nil || e != 0 {
		t.Fatal("没有根密钥时不应发 PSK")
	}
	if err := r.RotateMeshPSK(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	ab, epoch := pskOf(a, bk)
	ba, _ := pskOf(b, ak)
	ap, _ := pskOf(a, panel)
	bp, _ := pskOf(b, panel)
	if len(ab) != 32 || !bytes.Equal(ab, ba) || epoch == 0 {
		t.Fatalf("A、B 两端应拿到同一把 32 字节的 PSK：%d %v", len(ab), bytes.Equal(ab, ba))
	}
	if len(ap) != 32 || bytes.Equal(ap, bp) || bytes.Equal(ap, ab) {
		t.Fatal("每一对的 PSK 应该各不相同")
	}
	// 面板自己用的和发给节点的是同一把。
	if got := r.meshPSKState().pskFor(panel, ak); !bytes.Equal(got[:], ap) {
		t.Fatal("面板和节点之间的 PSK 两边不一致")
	}
	// 旧节点：它和别人、别人和它都不用 PSK，它的成员列表里也没有代次。
	if p, _ := pskOf(a, ok); p != nil {
		t.Fatal("对方是旧节点时不应给这一对发 PSK")
	}
	if p, e := pskOf(o, ak); p != nil || e != 0 {
		t.Fatal("旧节点不应收到 PSK")
	}
	if p, _ := pskOf(o, panel); p != nil {
		t.Fatal("旧节点和面板之间不应有 PSK")
	}
	// 密钥不进成员列表以外的地方：数据库里是加密的。
	v, _ := q.GetSetting(ctx, SettingMeshPSK)
	if v == "" || strings.Contains(v, string(ab)) {
		t.Fatal("根密钥应该加密保存")
	}

	// 备用面板：同一个数据库和主密钥，同步后算出同样的 PSK，代次也一样。
	sb := NewRegistry(q, slog.New(slog.DiscardHandler), key, nil)
	sb.ReadOnly = true
	sb.ReloadIsolation(ctx)
	if got := sb.meshPSKState(); got.epoch != epoch || got.pskFor(ak, bk) != mesh.Key(ab) {
		t.Fatal("备用面板同步后应该算出同样的 PSK")
	}
	if err := sb.RotateMeshPSK(ctx, "test"); err != nil || sb.meshPSKState().epoch != epoch {
		t.Fatal("备用面板不应自己轮换")
	}

	// 轮换：每一对都换掉，代次变大。
	if err := r.RotateMeshPSK(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	ab2, epoch2 := pskOf(a, bk)
	ap2, _ := pskOf(a, panel)
	if bytes.Equal(ab2, ab) || bytes.Equal(ap2, ap) || epoch2 <= epoch {
		t.Fatal("轮换后旧的 PSK 应该全部失效")
	}

	// 隔离 B：轮换，B 不在别人的列表里，也拿不到新的。
	if err := r.SetIsolated(ctx, "b", true); err != nil {
		t.Fatal(err)
	}
	if p, e := pskOf(b, panel); p != nil || e != 0 {
		t.Fatal("被隔离的节点不应拿到新的 PSK")
	}
	if p, _ := pskOf(a, panel); bytes.Equal(p, ap2) {
		t.Fatal("隔离节点时应该轮换")
	}

}
