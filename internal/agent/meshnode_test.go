package agent

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/SIPC/nagi/internal/pkg/mesh"
	"github.com/SIPC/nagi/internal/pkg/tlsutil"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestMeshRelayAuthorizationMerge(t *testing.T) {
	m, err := mesh.New(mesh.Config{PrivateKey: randKey(), NoQUIC: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	n := &meshNode{m: m, log: slog.Default(), panelPeers: map[string][]*nagiv1.MeshPeer{}, panelKeys: map[string]mesh.Key{},
		panelAddr: map[string]string{}, names: map[mesh.Key]string{}, file: filepath.Join(t.TempDir(), "mesh-peers.json")}
	x := mesh.PublicKey(randKey())
	panel := mesh.PublicKey(randKey())
	set := func(fp string, permission *bool) {
		n.update(fp, "127.0.0.1:2", &nagiv1.MeshConfig{PanelKey: panel[:], Peers: []*nagiv1.MeshPeer{{PublicKey: x[:], NodeRelayEnabled: permission}}})
	}
	want := func(value *bool) {
		t.Helper()
		n.mu.Lock()
		got := n.recent[x].peer.NodeRelayEnabled
		n.mu.Unlock()
		if (got == nil) != (value == nil) || (got != nil && value != nil && *got != *value) {
			t.Fatalf("permission got %v want %v", got, value)
		}
	}
	set("a", proto.Bool(true))
	set("old", nil)
	want(proto.Bool(true))
	set("b", proto.Bool(false))
	for range 12 { // map 遍历顺序不同，显式 false 总要优先。
		n.apply()
		want(proto.Bool(false))
	}
	n.retain([]string{"a", "old"})
	want(proto.Bool(true)) // 不信任的旧面板不再有撤权权威。
	n.retain([]string{"old"})
	want(nil) // 旧面板不能延长新面板的钉住许可。
	n.update("old", "127.0.0.1:2", &nagiv1.MeshConfig{PanelKey: panel[:]})
	want(proto.Bool(false)) // 仅剩不可信面板的宽限记录不能回落到旧式许可。
	// 成员宽限仍留着，但不保留授权。recent 保存原观测，真正下发不延长许可。
	if len(m.Status()) == 0 {
		t.Fatal("member grace was lost")
	}
	n.retain([]string{})
	want(proto.Bool(false))

	// 中转池：所有可信面板都开了才算；任一可信面板没开、旧面板（没有这一项）或者只剩不可信面板时都不是。
	pool := func(fp string, on bool) {
		n.update(fp, "127.0.0.1:2", &nagiv1.MeshConfig{PanelKey: panel[:], Peers: []*nagiv1.MeshPeer{{PublicKey: x[:], NodeRelayEnabled: proto.Bool(true), RelayPool: on}}})
	}
	wantPool := func(value bool) {
		t.Helper()
		n.mu.Lock()
		got := n.recent[x].peer.RelayPool
		n.mu.Unlock()
		if got != value {
			t.Fatalf("relay pool got %v want %v", got, value)
		}
	}
	n.retain([]string{"a", "b"})
	pool("a", true)
	pool("b", true)
	wantPool(true)
	pool("b", false)
	for range 12 {
		n.apply()
		wantPool(false)
	}
	n.retain([]string{"a"})
	wantPool(true) // 不再信任的面板没有否决权。
	n.retain([]string{"b"})
	wantPool(false) // 不信任的面板也不能把节点加进池。

	// 自动切路总开关：同样要所有可信面板都打开；旧面板（没有这一项）、不可信面板都不能打开它。
	route := func(fp string, on bool) {
		n.update(fp, "127.0.0.1:2", &nagiv1.MeshConfig{PanelKey: panel[:], AutoRoute: on})
	}
	n.retain([]string{"a", "b"})
	route("a", true)
	route("b", false)
	for range 12 {
		n.apply()
		if m.AutoRoute() {
			t.Fatal("one trusted panel off must keep auto routing off")
		}
	}
	route("b", true)
	if !m.AutoRoute() {
		t.Fatal("all trusted panels on")
	}
	route("old", false)
	n.retain([]string{"a", "b"})
	if !m.AutoRoute() {
		t.Fatal("untrusted panel vetoed")
	}
	n.retain([]string{"old"})
	route("old", true)
	n.retain([]string{"c"})
	if m.AutoRoute() {
		t.Fatal("no trusted panel has spoken, but auto routing is on")
	}
}

func randKey() mesh.Key {
	var k mesh.Key
	_, _ = rand.Read(k[:])
	return k
}

// 成员从面板给的列表里消失（例如节点正在重启、和面板断开了一下）时先留着，过了 meshGrace 才删。
func TestMeshKeepsRecentPeers(t *testing.T) {
	m, err := mesh.New(mesh.Config{PrivateKey: randKey(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	n := &meshNode{m: m, log: slog.New(slog.NewTextHandler(io.Discard, nil)), panelPeers: map[string][]*nagiv1.MeshPeer{},
		panelKeys: map[string]mesh.Key{}, panelAddr: map[string]string{}, names: map[mesh.Key]string{},
		file: filepath.Join(t.TempDir(), "mesh-peers.json")}
	panel := mesh.PublicKey(randKey())
	x, y := mesh.PublicKey(randKey()), mesh.PublicKey(randKey())
	cfg := func(keys ...mesh.Key) *nagiv1.MeshConfig {
		c := &nagiv1.MeshConfig{PanelKey: panel[:], Peers: []*nagiv1.MeshPeer{{PublicKey: panel[:], IsPanel: true}}}
		for _, k := range keys {
			c.Peers = append(c.Peers, &nagiv1.MeshPeer{PublicKey: k[:], Endpoints: []string{"127.0.0.1:1"}})
		}
		return c
	}
	has := func(k mesh.Key) bool {
		for _, s := range m.Status() {
			if s.Key == k {
				return true
			}
		}
		return false
	}

	n.update("fp", "127.0.0.1:2", cfg(x, y))
	if !has(x) || !has(y) {
		t.Fatal("成员没有加上")
	}
	n.update("fp", "127.0.0.1:2", cfg(x))
	if !has(y) {
		t.Fatal("刚从列表里消失的成员应该先留着")
	}
	// 过了 meshGrace 以后删掉。
	n.mu.Lock()
	r := n.recent[y]
	r.at = time.Now().Add(-meshGrace)
	n.recent[y] = r
	n.mu.Unlock()
	n.apply()
	if has(y) {
		t.Fatal("过了 meshGrace 应该删掉")
	}
}

// 两个面板给的同一个成员的地址合并时去重，最多留 mesh.MaxEndpoints 个。
func TestMeshMergesEndpoints(t *testing.T) {
	m, err := mesh.New(mesh.Config{PrivateKey: randKey(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	n := &meshNode{m: m, log: slog.New(slog.NewTextHandler(io.Discard, nil)), panelPeers: map[string][]*nagiv1.MeshPeer{},
		panelKeys: map[string]mesh.Key{}, panelAddr: map[string]string{}, names: map[mesh.Key]string{},
		file: filepath.Join(t.TempDir(), "mesh-peers.json")}
	x := mesh.PublicKey(randKey())
	cfg := func(eps ...string) *nagiv1.MeshConfig {
		panel := mesh.PublicKey(randKey())
		return &nagiv1.MeshConfig{PanelKey: panel[:], Peers: []*nagiv1.MeshPeer{{PublicKey: panel[:], IsPanel: true},
			{PublicKey: x[:], Endpoints: eps}}}
	}
	endpoints := func() []netip.AddrPort {
		n.mu.Lock()
		defer n.mu.Unlock()
		return n.recent[x].peer.Endpoints
	}

	n.update("a", "127.0.0.1:2", cfg("203.0.113.1:1", "203.0.113.2:1"))
	n.update("b", "127.0.0.1:2", cfg("203.0.113.2:1", "203.0.113.1:1", "203.0.113.3:1"))
	if got := endpoints(); len(got) != 3 {
		t.Fatalf("应去重成 3 个：%v", got)
	}
	var many []string
	for i := range 40 {
		many = append(many, fmt.Sprintf("203.0.113.%d:1", i+10))
	}
	n.update("b", "127.0.0.1:2", cfg(many...))
	if got := endpoints(); len(got) != mesh.MaxEndpoints {
		t.Fatalf("应最多 %d 个：%d", mesh.MaxEndpoints, len(got))
	}
}

func TestMeshRates(t *testing.T) {
	a, b := mesh.Key{1}, mesh.Key{2}
	st := func(k mesh.Key, rx, tx uint64) mesh.Status {
		s := mesh.Status{RxBytes: rx, TxBytes: tx}
		s.Key = k
		return s
	}
	name := func(k mesh.Key, dir string) string { return "m:" + hex.EncodeToString(k[:]) + ":" + dir }
	prev := map[mesh.Key]meshCounter{}

	if got := meshRates(prev, []mesh.Status{st(a, 100, 200)}, 10); len(got) != 0 {
		t.Fatalf("第一次见到的成员还没有速率：%v", got)
	}
	got := meshRates(prev, []mesh.Status{st(a, 200, 500), st(b, 1, 1)}, 10)
	if got[name(a, "rx")] != 10 || got[name(a, "tx")] != 30 {
		t.Fatalf("速率不对：%v", got)
	}
	if _, ok := got[name(b, "rx")]; ok {
		t.Fatalf("新成员这一轮不该有速率：%v", got)
	}
	if got := meshRates(prev, []mesh.Status{st(a, 5, 5)}, 10); len(got) != 0 {
		t.Fatalf("计数器变小的这一轮不算：%v", got)
	}
	if _, ok := prev[b]; ok {
		t.Fatal("离开的成员要清掉")
	}
	got = meshRates(prev, []mesh.Status{st(a, 15, 25)}, 10)
	if got[name(a, "rx")] != 1 || got[name(a, "tx")] != 2 {
		t.Fatalf("计数器重置后从新值算起：%v", got)
	}

	// 即使业务将来走中转，物理直连仍上报；不能把所选路径 RTT 混进直连基线。
	d := st(b, 0, 0)
	d.Path, d.RTT = "node-relay", 3*time.Millisecond
	d.PhysicalDirect = netip.MustParseAddrPort("127.0.0.1:12345")
	d.DirectRTT = 12500 * time.Microsecond
	r := st(a, 30, 30)
	r.Path, r.RTT = "udp-relay", 17*time.Millisecond
	got = meshRates(prev, []mesh.Status{d, r}, 10)
	if got[name(b, "rtt")] != 12.5 {
		t.Fatalf("直连的延迟：%v", got)
	}
	if _, ok := got[name(a, "rtt")]; ok {
		t.Fatalf("中转不该记延迟：%v", got)
	}
}

// 移除的面板的 mesh 公钥为了网络连续性还留着，但不能再调用只给面板的接口；备用面板不能修改。
func TestAuthorizePanel(t *testing.T) {
	id, err := loadIdentity(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ca, err := tlsutil.NewCA("test")
	if err != nil {
		t.Fatal(err)
	}
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Cert.Raw}))
	primary := trustedPanel{Address: "a:1", Fingerprint: "fp-a", NodeID: "n1", CertPEM: "cert", CAPEM: caPEM}
	if err := id.addPanel(primary); err != nil {
		t.Fatal(err)
	}
	ka, kb, kold := mesh.PublicKey(randKey()), mesh.PublicKey(randKey()), mesh.PublicKey(randKey())
	a := &agent{id: id, log: slog.Default(), reload: make(chan struct{}, 1),
		mesh: &meshNode{panelKeys: map[string]mesh.Key{"fp-a": ka, "fp-b": kb, "fp-old": kold}}}
	a.violations = newViolations(a)
	a.applyCluster(primary, &nagiv1.PanelCluster{Term: 1, Primary: "fp-a", Panels: []*nagiv1.ClusterPanel{
		{Address: "a:1", Fingerprint: "fp-a"}, {Address: "b:1", Fingerprint: "fp-b"}}})

	code := func(k mesh.Key, method string) codes.Code { return status.Code(a.authorizePanel(k, method)) }
	for _, m := range []string{nagiv1.MeshService_VolumeDownload_FullMethodName, nagiv1.MeshService_VolumeUpload_FullMethodName, nagiv1.MeshService_Upload_FullMethodName} {
		if c := code(ka, m); c != codes.OK {
			t.Fatalf("%s: 主面板应该通过，得到 %v", m, c)
		}
		if c := code(kb, m); c != codes.FailedPrecondition {
			t.Fatalf("%s: 备用面板不能调用，得到 %v", m, c)
		}
		if c := code(kold, m); c != codes.PermissionDenied {
			t.Fatalf("%s: 移除的面板不能调用，得到 %v", m, c)
		}
		if c := code(mesh.PublicKey(randKey()), m); c != codes.PermissionDenied {
			t.Fatalf("%s: 不是面板的公钥不能调用，得到 %v", m, c)
		}
	}
	// 节点（不是面板的公钥）调用只给面板的接口记为越权；移除的面板不算（它在保留期里本来就会出现）。
	if n := len(a.violations.pending); n != 3 {
		t.Fatalf("记下 %d 条越权，应为 3 条", n)
	}
}

// M11：主面板隔离了 X，备用面板给的旧列表里还有 X。节点重启后只加载保存的成员列表（主面板不在），
// X 也不能回到 mesh：隔离列表随成员列表一起写盘。
func TestMeshIsolationSurvivesRestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "mesh-peers.json")
	newNode := func() (*meshNode, *mesh.Mesh) {
		m, err := mesh.New(mesh.Config{PrivateKey: randKey(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		return &meshNode{m: m, log: slog.New(slog.NewTextHandler(io.Discard, nil)), panelPeers: map[string][]*nagiv1.MeshPeer{},
			panelKeys: map[string]mesh.Key{}, panelAddr: map[string]string{}, names: map[mesh.Key]string{}, file: file}, m
	}
	primary, standby := mesh.PublicKey(randKey()), mesh.PublicKey(randKey())
	x, y := mesh.PublicKey(randKey()), mesh.PublicKey(randKey())
	peer := func(k mesh.Key) *nagiv1.MeshPeer {
		return &nagiv1.MeshPeer{PublicKey: k[:], Endpoints: []string{"127.0.0.1:1"}}
	}
	has := func(m *mesh.Mesh, k mesh.Key) bool {
		for _, s := range m.Status() {
			if s.Key == k {
				return true
			}
		}
		return false
	}
	n, m := newNode()
	n.update("primary", "127.0.0.1:2", &nagiv1.MeshConfig{PanelKey: primary[:], Peers: []*nagiv1.MeshPeer{peer(y)}, Isolated: [][]byte{x[:]}})
	n.update("standby", "127.0.0.1:3", &nagiv1.MeshConfig{PanelKey: standby[:], Peers: []*nagiv1.MeshPeer{peer(x), peer(y)}})
	if has(m, x) || !has(m, y) {
		t.Fatal("被隔离的 x 不应在 mesh 里")
	}
	m.Close()
	n2, m2 := newNode()
	defer m2.Close()
	n2.load()
	if has(m2, x) {
		t.Fatal("重启以后被隔离的 x 回到了 mesh")
	}
	if !has(m2, y) {
		t.Fatal("重启以后 y 应该照常在 mesh 里")
	}
}

// 节点合并几个面板的 PSK（见 docs/mesh.md#预共享密钥）：节点之间的用可信面板里代次最大的那份（主面板轮换后
// 备用面板还没同步时不用旧的），面板自己那一项只看它自己给的；成员列表连同 PSK 写盘（0600），重启后面板不在照样用。
func TestMeshMergesPSK(t *testing.T) {
	newNode := func(file string) (*meshNode, *mesh.Mesh) {
		m, err := mesh.New(mesh.Config{PrivateKey: randKey(), NoQUIC: true, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Close)
		return &meshNode{m: m, log: slog.New(slog.NewTextHandler(io.Discard, nil)), panelPeers: map[string][]*nagiv1.MeshPeer{},
			panelKeys: map[string]mesh.Key{}, panelAddr: map[string]string{}, names: map[mesh.Key]string{}, file: file}, m
	}
	file := filepath.Join(t.TempDir(), "mesh-peers.json")
	n, m := newNode(file)
	primary, standby := mesh.PublicKey(randKey()), mesh.PublicKey(randKey())
	x := mesh.PublicKey(randKey())
	newPSK, oldPSK, pp, sp := randKey(), randKey(), randKey(), randKey()
	cfg := func(panel mesh.Key, epoch uint64, panelPSK, xPSK mesh.Key) *nagiv1.MeshConfig {
		return &nagiv1.MeshConfig{PanelKey: panel[:], PskEpoch: epoch, Peers: []*nagiv1.MeshPeer{
			{PublicKey: panel[:], IsPanel: true, Psk: panelPSK[:]}, {PublicKey: x[:], Psk: xPSK[:]}}}
	}
	wgPSK := func(m *mesh.Mesh, k mesh.Key) string {
		p, ok := m.PSKs()[k]
		if !ok {
			return ""
		}
		return hex.EncodeToString(p[:])
	}
	hexOf := func(k mesh.Key) string { return hex.EncodeToString(k[:]) }
	n.retain([]string{"p", "s"})
	n.update("p", "127.0.0.1:2", cfg(primary, 20, pp, newPSK))
	n.update("s", "127.0.0.1:3", cfg(standby, 10, sp, oldPSK)) // 备用面板还没同步到新的
	if wgPSK(m, x) != hexOf(newPSK) {
		t.Fatal("节点之间应该用代次最大的 PSK")
	}
	if wgPSK(m, primary) != hexOf(pp) || wgPSK(m, standby) != hexOf(sp) {
		t.Fatal("面板自己那一项应该用它自己给的 PSK")
	}
	// 旧面板（没有代次）不影响。
	n.update("old", "127.0.0.1:4", &nagiv1.MeshConfig{PanelKey: standby[:], Peers: []*nagiv1.MeshPeer{{PublicKey: x[:]}}})
	if wgPSK(m, x) != hexOf(newPSK) {
		t.Fatal("旧面板的成员列表不应去掉 PSK")
	}
	// 不再信任主面板：用剩下可信面板的。
	n.retain([]string{"s"})
	if wgPSK(m, x) != hexOf(oldPSK) {
		t.Fatal("不信任的面板的 PSK 不应再用")
	}
	// 重启：从文件恢复，面板不在也接着用。
	if st, err := os.Stat(file); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("成员列表文件应为 0600：%v", err)
	}
	n2, m2 := newNode(file)
	n2.retain([]string{"s"})
	n2.load()
	if wgPSK(m2, x) != hexOf(oldPSK) || wgPSK(m2, standby) != hexOf(sp) {
		t.Fatal("重启后应该从文件恢复 PSK")
	}
	if !n.info().GetPsk() {
		t.Fatal("节点应该上报支持 PSK")
	}
}
