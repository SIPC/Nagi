package agent

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SIPC/nagi/internal/agent/metrics"
	"github.com/SIPC/nagi/internal/pkg/mesh"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// meshNode 是节点的 mesh：成员列表来自每个信任的面板（面板自己和它管理的在线节点），合并后使用。
// 只和共同面板下的成员互联；跨面板合并成一个大 mesh 等有功能需要时再做。
type meshNode struct {
	m   *mesh.Mesh
	log interface {
		Warn(string, ...any)
	}

	mu         sync.Mutex
	panelPeers map[string][]*nagiv1.MeshPeer // 面板指纹 → 这个面板告诉我们的成员
	// isolated 是面板隔离的节点（面板指纹 → mesh 公钥）：立即去掉，不走保留期（见 docs/mesh.md#隔离）。
	isolated  map[string][][]byte
	panelKeys map[string]mesh.Key // 面板指纹 → 面板的 WireGuard 公钥
	panelAddr map[string]string   // 面板指纹 → 面板地址（host:port），面板的 UDP 用同一个端口
	// autoRoute 是各面板的自动切路总开关（见 docs/mesh.md#自动切路）。不写盘：节点重启后
	// 等信任的面板重新说打开才运行，不靠旧面板留下的记录打开。
	autoRoute map[string]bool
	// pskEpoch 是各面板给的预共享密钥代次（见 docs/mesh.md#预共享密钥）：节点之间的 PSK 用可信面板里代次最大的那份。
	pskEpoch map[string]uint64
	names    map[mesh.Key]string
	file     string // 成员列表写在这里，节点重启后面板不在也能联系其他成员（顶替投票要用）
	// trusted 是现在信任的面板。移除的面板告诉我们的成员先留着，直到某个信任的面板给了成员列表：
	// 移交时新面板批准本节点之前不给成员列表，这期间节点之间照常经 mesh 联系（顶替续约、项目内网）。
	trusted []string
	// removedAt 记下面板被移除的时间：新面板给了成员列表以后，旧面板的成员再留 meshGrace，
	// 新面板刚接管时给的列表可能还不全（其他节点还没上报地址）。
	removedAt      map[string]time.Time
	pruneScheduled bool
	// recent 是最近在成员列表里出现过的成员。从列表里消失的成员再留 meshGrace：节点重启、和面板断开一下，
	// 面板就不再列出它，立刻删掉的话它回来发起的握手会被丢掉，要等下一次上报（最多 15 秒）才重新加上；
	// 面板刚重启时给的列表也可能还不全。
	recent         map[mesh.Key]recentPeer
	applyScheduled bool
}

type recentPeer struct {
	peer mesh.Peer
	at   time.Time
}

const meshGrace = 2 * time.Minute

type savedPanel struct {
	Key     []byte            `json:"key"`
	Address string            `json:"address"`
	Peers   []json.RawMessage `json:"peers"`
	// Isolated 是这个面板隔离的节点的公钥，和成员列表一起写盘：节点重启以后主面板不在，
	// 只剩备用面板（可能还不知道隔离）的成员列表时，被隔离的节点也不能回到 mesh。
	Isolated [][]byte `json:"isolated,omitempty"`
	// PSKEpoch 是这份成员列表里 PSK 的代次。成员列表（含 PSK）写盘：节点重启以后面板不在，节点之间照样用 PSK 联系。
	PSKEpoch uint64 `json:"psk_epoch,omitempty"`
}

// save 把各面板告诉我们的成员列表写盘。调用方持有 n.mu。
func (n *meshNode) save() {
	out := map[string]savedPanel{}
	for fp, peers := range n.panelPeers {
		k := n.panelKeys[fp]
		sp := savedPanel{Key: k[:], Address: n.panelAddr[fp], Isolated: n.isolated[fp], PSKEpoch: n.pskEpoch[fp]}
		for _, p := range peers {
			if b, err := protojson.Marshal(p); err == nil {
				sp.Peers = append(sp.Peers, b)
			}
		}
		out[fp] = sp
	}
	b, _ := json.Marshal(out)
	tmp := n.file + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, n.file)
	}
}

// load 读取上次保存的成员列表并应用。
func (n *meshNode) load() {
	b, err := os.ReadFile(n.file)
	if err != nil {
		return
	}
	saved := map[string]savedPanel{}
	if json.Unmarshal(b, &saved) != nil {
		return
	}
	n.mu.Lock()
	for fp, sp := range saved {
		k, err := mesh.ParseKey(sp.Key)
		if err != nil {
			continue
		}
		var peers []*nagiv1.MeshPeer
		for _, raw := range sp.Peers {
			p := &nagiv1.MeshPeer{}
			if protojson.Unmarshal(raw, p) == nil {
				peers = append(peers, p)
			}
		}
		n.panelPeers[fp], n.panelKeys[fp], n.panelAddr[fp] = peers, k, sp.Address
		if n.pskEpoch == nil {
			n.pskEpoch = map[string]uint64{}
		}
		n.pskEpoch[fp] = sp.PSKEpoch
		if len(sp.Isolated) > 0 {
			if n.isolated == nil {
				n.isolated = map[string][][]byte{}
			}
			n.isolated[fp] = sp.Isolated
		}
	}
	n.mu.Unlock()
	n.apply()
}

// meshPortFile 记住第一次随机选的 UDP 端口，以后重启不变。
func meshPortFile(dataDir string) string { return filepath.Join(dataDir, "identity", "mesh-port") }

// meshRelayOffFile 存在时不替别的节点中转（网络设置，见 docs/mesh.md#经节点中转）。
func meshRelayOffFile(dataDir string) string {
	return filepath.Join(dataDir, "identity", "mesh-relay-off")
}

// meshQUICOffFile 存在时关闭 QUIC 快速通道（组网设置，见 docs/mesh.md#quic-快速通道）。
func meshQUICOffFile(dataDir string) string {
	return filepath.Join(dataDir, "identity", "mesh-quic-off")
}

// startMesh 启动 mesh。port 为 0 时用上次记住的端口，第一次随机选；记住的端口被占用时重新随机选。
func (a *agent) startMesh(ctx context.Context, port uint16) error {
	file := meshPortFile(a.cfg.DataDir)
	if port == 0 {
		if b, err := os.ReadFile(file); err == nil {
			n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
			port = uint16(n)
		}
	}
	var priv mesh.Key
	copy(priv[:], a.id.wgKey)
	log := a.log.With("component", "mesh")
	_, relayOff := os.Stat(meshRelayOffFile(a.cfg.DataDir))
	cfg := mesh.Config{PrivateKey: priv, Port: port, ExtraPorts: mesh.DefaultExtraPorts, NodeRelay: relayOff != nil, Logger: log}
	m, err := mesh.New(cfg)
	if err != nil && port != 0 && a.cfg.MeshPort == 0 {
		log.Warn("记住的 mesh 端口不可用，重新随机选择", "port", port, "err", err)
		cfg.Port = 0
		m, err = mesh.New(cfg)
	}
	if err != nil {
		return err
	}
	_ = os.WriteFile(file, []byte(strconv.Itoa(int(m.Port()))), 0o600)
	a.mesh = &meshNode{
		m: m, log: log, panelPeers: map[string][]*nagiv1.MeshPeer{}, panelKeys: map[string]mesh.Key{},
		panelAddr: map[string]string{}, names: map[mesh.Key]string{},
	}
	a.mesh.file = filepath.Join(a.cfg.DataDir, "identity", "mesh-peers.json")
	a.mesh.load()
	if _, err := os.Stat(meshQUICOffFile(a.cfg.DataDir)); err == nil {
		m.SetQUIC(false)
	}
	log.Info("mesh 已启动", "address", m.Addr(), "udp_port", m.Port(), "quic", m.QUIC())
	go func() {
		<-ctx.Done()
		m.Close()
	}()
	go func() {
		if err := mesh.Serve(ctx, m, &meshService{Service: mesh.Service{M: m}, a: a}); err != nil && ctx.Err() == nil {
			log.Warn("mesh 服务停止", "err", err)
		}
	}()
	return nil
}

// info 是上报给面板的 mesh 信息。
func (n *meshNode) info() *nagiv1.MeshInfo {
	if n == nil {
		return nil
	}
	k := n.m.PublicKey()
	out := &nagiv1.MeshInfo{PublicKey: k[:], Port: uint32(n.m.Port()), Relay: n.m.NodeRelay(), Psk: true}
	for _, e := range n.m.Endpoints() {
		out.Endpoints = append(out.Endpoints, e.String())
	}
	for _, d := range n.m.Directs() {
		out.Directs = append(out.Directs, &nagiv1.MeshDirect{PublicKey: d.Key[:], RttMs: float64(d.RTT.Microseconds()) / 1000})
	}
	return out
}

// update 记录某个面板告诉我们的成员列表，返回面板的公钥。
func (n *meshNode) update(fingerprint, address string, cfg *nagiv1.MeshConfig) (mesh.Key, bool) {
	if n == nil || cfg == nil {
		return mesh.Key{}, false
	}
	pk, err := mesh.ParseKey(cfg.GetPanelKey())
	if err != nil {
		return mesh.Key{}, false
	}
	n.mu.Lock()
	if n.isolated == nil {
		n.isolated = map[string][][]byte{}
	}
	n.isolated[fingerprint] = cfg.GetIsolated()
	if n.autoRoute == nil {
		n.autoRoute = map[string]bool{}
	}
	n.autoRoute[fingerprint] = cfg.GetAutoRoute()
	if n.pskEpoch == nil {
		n.pskEpoch = map[string]uint64{}
	}
	n.pskEpoch[fingerprint] = cfg.GetPskEpoch()
	n.panelPeers[fingerprint] = cfg.GetPeers()
	n.panelKeys[fingerprint] = pk
	n.panelAddr[fingerprint] = address
	if n.trusted != nil {
		n.prune()
	}
	n.save()
	n.mu.Unlock()
	n.apply()
	return pk, true
}

// prune 删除已经不信任的面板告诉我们的成员（移除超过 meshGrace 的）。调用方持有 n.mu。
func (n *meshNode) prune() bool {
	if n.removedAt == nil {
		n.removedAt = map[string]time.Time{}
	}
	changed, later := false, false
	for fp := range n.panelPeers {
		if !slices.Contains(n.trusted, fp) {
			at, ok := n.removedAt[fp]
			if !ok {
				n.removedAt[fp], at = time.Now(), time.Now()
			}
			if time.Since(at) < meshGrace {
				later = true
				continue
			}
			delete(n.removedAt, fp)
			delete(n.panelPeers, fp)
			delete(n.panelKeys, fp)
			delete(n.panelAddr, fp)
			delete(n.pskEpoch, fp)
			changed = true
		}
	}
	if later && !n.pruneScheduled {
		n.pruneScheduled = true
		time.AfterFunc(meshGrace, func() {
			n.mu.Lock()
			n.pruneScheduled = false
			ch := n.prune()
			if ch {
				n.save()
			}
			n.mu.Unlock()
			if ch {
				n.apply()
			}
		})
	}
	return changed
}

// retain 删除已经不信任的面板告诉我们的成员。
func (n *meshNode) retain(fingerprints []string) {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.trusted = slices.Clone(fingerprints)
	// 还没有哪个信任的面板给过成员列表（例如刚移交、新面板还没批准本节点）：先留着旧的。
	have := false
	for _, fp := range fingerprints {
		if _, ok := n.panelPeers[fp]; ok {
			have = true
		}
	}
	changed := false
	if have {
		changed = n.prune()
	}
	if changed {
		n.save()
	}
	n.mu.Unlock()
	n.apply() // 信任变更立即撤销旧面板的钉住许可，不等成员宽限结束。
}

// apply 合并所有面板的成员列表并应用到 mesh。
func (n *meshNode) apply() {
	self := n.m.PublicKey()
	n.mu.Lock()
	merged := map[mesh.Key]*mesh.Peer{}
	trustedMembers := map[mesh.Key]bool{}
	poolVotes := map[mesh.Key]int{} // 1：可信面板都列进了中转池；-1：有可信面板没列；0：还没有可信面板说过
	seen := map[mesh.Key]map[netip.AddrPort]bool{}
	var order []mesh.Key
	// 节点之间的 PSK 用可信面板里代次最大的那份成员列表（主面板刚轮换、备用面板还没同步时不用旧的）。
	// 面板自己那一项的 PSK 只看这个面板给的，和面板的 mesh 用的是同一把。
	// 还没有可信面板给过 PSK 时（刚移交、新面板还没批准本节点）沿用旧面板的：只关乎加密，不授予任何权限，
	// 两端各自先后收到移除面板的通知，一端先不用 PSK 的话这一对就握手不上。
	var pskEpoch, anyEpoch uint64
	for fp := range n.panelPeers {
		anyEpoch = max(anyEpoch, n.pskEpoch[fp])
		if n.trusted == nil || slices.Contains(n.trusted, fp) {
			pskEpoch = max(pskEpoch, n.pskEpoch[fp])
		}
	}
	pskAny := pskEpoch == 0
	if pskAny {
		pskEpoch = anyEpoch
	}
	// addEp 加一个直连地址，去重，每个成员最多 mesh.MaxEndpoints 个（多的 mesh 也不用）。
	addEp := func(k mesh.Key, ap netip.AddrPort) {
		p := merged[k]
		if seen[k][ap] || len(p.Endpoints) >= mesh.MaxEndpoints {
			return
		}
		seen[k][ap] = true
		p.Endpoints = append(p.Endpoints, ap)
	}
	for fp, peers := range n.panelPeers {
		pk := n.panelKeys[fp]
		for _, mp := range peers {
			k, err := mesh.ParseKey(mp.GetPublicKey())
			if err != nil || k == self {
				continue
			}
			p := merged[k]
			if p == nil {
				p = &mesh.Peer{Key: k}
				merged[k] = p
				seen[k] = map[netip.AddrPort]bool{}
				order = append(order, k)
				poolVotes[k] = 0
			}
			trusted := n.trusted == nil || slices.Contains(n.trusted, fp)
			if trusted {
				trustedMembers[k] = true
			}
			// 多面板冲突时显式撤权优先；旧面板不覆盖新面板的许可。
			if trusted && mp.NodeRelayEnabled != nil &&
				(p.NodeRelayEnabled == nil || !mp.GetNodeRelayEnabled()) {
				p.NodeRelayEnabled = proto.Bool(mp.GetNodeRelayEnabled())
			}
			// 中转池：每个可信面板都把它列进池里才算（任一面板没开就不是），旧面板没有这一项，等于没开。
			if trusted {
				if mp.GetRelayPool() && poolVotes[k] >= 0 {
					poolVotes[k] = 1
				} else {
					poolVotes[k] = -1
				}
			}
			for _, e := range mp.GetEndpoints() {
				if ap, err := netip.ParseAddrPort(e); err == nil {
					addEp(k, ap)
				}
			}
			if psk, err := mesh.ParseKey(mp.GetPsk()); err == nil && (mp.GetIsPanel() && k == pk ||
				(trusted || pskAny) && pskEpoch != 0 && n.pskEpoch[fp] == pskEpoch) {
				p.PSK = psk
			}
			if k == pk {
				p.IsPanel, p.NoAutoRoute = true, !trusted
			}
			if mp.GetIsPanel() && k == pk {
				// 面板的 UDP 和控制连接用同一个地址和端口。
				if ap, ok := resolve(n.panelAddr[fp]); ok {
					addEp(k, ap)
				}
			} else if !slices.Contains(p.Relays, pk) {
				p.Relays = append(p.Relays, pk)
			}
			// 面板挑的中转节点（见 docs/mesh.md#经节点中转），几个面板给的合在一起，按给出的顺序。
			for _, raw := range mp.GetRelays() {
				if r, err := mesh.ParseKey(raw); err == nil && r != self && r != k && !slices.Contains(p.NodeRelays, r) {
					p.NodeRelays = append(p.NodeRelays, r)
				}
			}
			if mp.GetName() != "" {
				n.names[k] = mp.GetName()
			}
		}
	}
	now := time.Now()
	if n.recent == nil {
		n.recent = map[mesh.Key]recentPeer{}
	}
	// 被隔离的节点：从这次的成员和保留期里一起去掉。
	for _, list := range n.isolated {
		for _, raw := range list {
			if k, err := mesh.ParseKey(raw); err == nil {
				delete(n.recent, k)
				if merged[k] != nil {
					delete(merged, k)
					order = slices.DeleteFunc(order, func(x mesh.Key) bool { return x == k })
				}
			}
		}
	}
	// 自动切路：至少一个可信面板给过成员列表，而且给过的可信面板都打开了才运行（和中转池一样，任一面板没开就不开）。
	auto := false
	for fp := range n.panelPeers {
		if n.trusted == nil || slices.Contains(n.trusted, fp) {
			if !n.autoRoute[fp] {
				auto = false
				break
			}
			auto = true
		}
	}
	for k, p := range merged {
		p.RelayPool = poolVotes[k] == 1
		if !trustedMembers[k] {
			// 旧面板宽限可保连通，但不能降成 nil 后借旧候选继续提供中转许可。
			p.NodeRelayEnabled = proto.Bool(false)
			p.NodeRelays = nil
		}
		n.recent[k] = recentPeer{peer: *p, at: now}
	}
	later := false
	for k, r := range n.recent {
		if merged[k] != nil {
			continue
		}
		if now.Sub(r.at) >= meshGrace {
			delete(n.recent, k)
			continue
		}
		p := r.peer
		// 成员宽限只保留连通性，不延长中转授权、中转池或在用路径的钉住。
		p.NodeRelayEnabled, p.RelayPool = proto.Bool(false), false
		if p.IsPanel {
			p.NoAutoRoute = true
		}
		merged[k] = &p
		order = append(order, k)
		later = true
	}
	if later && !n.applyScheduled {
		n.applyScheduled = true
		time.AfterFunc(meshGrace, func() {
			n.mu.Lock()
			n.applyScheduled = false
			n.mu.Unlock()
			n.apply()
		})
	}
	n.mu.Unlock()
	peers := make([]mesh.Peer, 0, len(order))
	for _, k := range order {
		peers = append(peers, *merged[k])
	}
	if err := n.m.SetPeers(peers); err != nil {
		n.log.Warn("更新 mesh 成员失败", "err", err)
	}
	n.m.SetAutoRoute(auto)
}

func resolve(hostport string) (netip.AddrPort, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return netip.AddrPort{}, false
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		return netip.AddrPort{}, false
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ips[0].Unmap(), uint16(p)), true
}

func (n *meshNode) name(k mesh.Key) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if s, ok := n.names[k]; ok {
		return s
	}
	return k.Short()
}

// relayLoop 维持经某个面板控制连接的 TLS 中转通道，直到连接断开。
func (n *meshNode) relayLoop(ctx context.Context, panel nagiv1.PanelServiceClient, panelKey mesh.Key) {
	if n == nil {
		return
	}
	stream, err := panel.MeshRelay(ctx)
	if err != nil {
		return
	}
	var mu sync.Mutex
	detach := n.m.AttachLink(panelKey, func(src, dst mesh.Key, payload []byte) error {
		mu.Lock()
		defer mu.Unlock()
		return stream.Send(&nagiv1.MeshPacket{Src: src[:], Dst: dst[:], Payload: payload})
	})
	defer detach()
	for {
		pkt, err := stream.Recv()
		if err != nil {
			return
		}
		src, err1 := mesh.ParseKey(pkt.GetSrc())
		dst, err2 := mesh.ParseKey(pkt.GetDst())
		if err1 == nil && err2 == nil {
			n.m.HandleLink(src, dst, pkt.GetPayload())
		}
	}
}

// ---- AgentService ----

func (s *agentService) GetMeshStatus(context.Context, *nagiv1.MeshStatusRequest) (*nagiv1.MeshStatus, error) {
	n := s.node.mesh
	if n == nil {
		return nil, status.Error(codes.Unavailable, "节点网络没有启动")
	}
	st := mesh.StatusProto(n.m, n.name)
	st.DirectDownloadOff = s.node.direct.off()
	st.DirectHttpPort = uint32(s.node.direct.httpPort())
	return st, nil
}

func (s *agentService) MeshPing(ctx context.Context, req *nagiv1.MeshPingRequest) (*nagiv1.MeshPingResponse, error) {
	n := s.node.mesh
	if n == nil {
		return nil, status.Error(codes.Unavailable, "节点网络没有启动")
	}
	k, err := mesh.ParseKey(req.GetPublicKey())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rtt, err := mesh.Ping(ctx, n.m, k)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, status.Error(codes.DeadlineExceeded, "经节点网络连接超时")
		}
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return &nagiv1.MeshPingResponse{RttMs: float64(rtt.Microseconds()) / 1000}, nil
}

func (s *agentService) MeshSpeedTest(ctx context.Context, req *nagiv1.MeshPingRequest) (*nagiv1.MeshSpeedResponse, error) {
	n := s.node.mesh
	if n == nil {
		return nil, status.Error(codes.Unavailable, "节点网络没有启动")
	}
	k, err := mesh.ParseKey(req.GetPublicKey())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var r mesh.SpeedResult
	switch req.GetSpeedVia() {
	case "":
		r, err = mesh.SpeedTest(ctx, n.m, k, meshSpeedDuration)
	case "path", "wireguard":
		r, err = mesh.SpeedTestVia(ctx, n.m, k, meshSpeedDuration, req.GetSpeedVia() == "wireguard")
	default:
		return nil, status.Error(codes.InvalidArgument, "speed_via 只能是 path 或 wireguard")
	}
	switch {
	case errors.Is(err, mesh.ErrSpeedBusy):
		return nil, status.Error(codes.Unavailable, "对方正在测速，请稍后重试")
	case errors.Is(err, mesh.ErrSpeedLimited):
		return nil, status.Error(codes.ResourceExhausted, "测速太频繁，请稍后重试")
	case errors.Is(err, mesh.ErrSpeedUnsupported):
		return nil, status.Error(codes.FailedPrecondition, "对方节点版本过低，升级后才能测速")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, status.Error(codes.DeadlineExceeded, "测速超时，请稍后重试")
	case err != nil:
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	out := &nagiv1.MeshSpeedResponse{Upload: r.Upload, Download: r.Download, Quic: r.QUIC, QuicOffHere: r.QUICOffHere, QuicOffPeer: r.QUICOffPeer}
	if wg := r.WireGuard; wg != nil {
		out.WireguardTested, out.WireguardUpload, out.WireguardDownload = true, wg.Upload, wg.Download
	}
	return out, nil
}

// meshSpeedDuration：测速时每个方向传这么久。
const meshSpeedDuration = 5 * time.Second

func (s *agentService) SetMeshOptions(_ context.Context, req *nagiv1.MeshOptions) (*nagiv1.MeshOptions, error) {
	n := s.node.mesh
	if n == nil {
		return nil, status.Error(codes.Unavailable, "节点网络没有启动")
	}
	if req.GetSetDirectHttp() && req.GetDirectHttpPort() != 0 {
		if err := validHTTPPort(int(req.GetDirectHttpPort())); err != nil {
			return nil, err
		}
	}
	// 开关都存成文件：存在表示关闭。
	set := func(file string, off bool) error {
		if off {
			return os.WriteFile(file, nil, 0o600)
		}
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := set(meshQUICOffFile(s.node.cfg.DataDir), req.GetQuicOff()); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if err := set(meshRelayOffFile(s.node.cfg.DataDir), req.GetRelayOff()); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	// 直连下载的开关只在请求带了它（set_direct_download）时改：v0.32.0 以前的面板不知道这一项，
	// 它改 QUIC、中转时请求里没有 direct_download_off，不能当作「打开」，把管理员关掉的公网入口重新打开。
	if req.GetSetDirectDownload() {
		if err := set(directOffFile(s.node.cfg.DataDir), req.GetDirectDownloadOff()); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		s.node.changed() // 直连下载开关：重新生成 Caddy 配置
	}
	// 加密 HTTP 下载的端口同样只在请求带了它（set_direct_http）时改，0 表示默认的 80。
	if req.GetSetDirectHttp() {
		if err := s.node.direct.setHTTPPort(int(req.GetDirectHttpPort())); err != nil {
			return nil, err
		}
		s.node.changed()
	}
	n.m.SetQUIC(!req.GetQuicOff())
	n.m.SetNodeRelay(!req.GetRelayOff())
	s.node.log.Info("组网设置已修改", "quic", n.m.QUIC(), "relay", n.m.NodeRelay())
	return &nagiv1.MeshOptions{QuicOff: !n.m.QUIC(), RelayOff: !n.m.NodeRelay(), DirectDownloadOff: s.node.direct.off(),
		DirectHttpPort: uint32(s.node.direct.httpPort())}, nil
}

// meshMetrics 是节点之间流量的指标来源：把每个 mesh 成员的累计字节换算成速率，存成 m:<成员公钥>:rx、:tx。
// 成员包括面板。历史和其他监控一样存在节点上，刷新页面、面板重启都不丢。
// 面板自带的节点另外记面板替节点中转的速率 m:relay:rx、:tx。
func (a *agent) meshMetrics() metrics.Source {
	prev := map[mesh.Key]meshCounter{}
	var relay *meshCounter
	return func(elapsed float64) map[string]float64 {
		if a.mesh == nil {
			return nil
		}
		out := meshRates(prev, a.mesh.m.Status(), elapsed)
		if f := a.cfg.PanelRelay; f != nil {
			rx, tx := f()
			if relay != nil && rx >= relay.rx && tx >= relay.tx {
				out["m:relay:rx"] = float64(rx-relay.rx) / elapsed
				out["m:relay:tx"] = float64(tx-relay.tx) / elapsed
			}
			relay = &meshCounter{rx, tx}
		}
		return out
	}
}

type meshCounter struct{ rx, tx uint64 }

// meshRates 算出这一轮的速率并更新 prev。第一次见到的成员还没有差值，计数器变小（对端重启、重新握手）的这一轮不算。
// 有物理直连的成员同时记下直连延迟（毫秒，来自保活 ping），不拿中转估算冒充实测。
func meshRates(prev map[mesh.Key]meshCounter, peers []mesh.Status, elapsed float64) map[string]float64 {
	out := map[string]float64{}
	seen := make(map[mesh.Key]bool, len(peers))
	for _, s := range peers {
		seen[s.Key] = true
		name := "m:" + hex.EncodeToString(s.Key[:]) + ":"
		if s.PhysicalDirect.IsValid() && s.DirectRTT > 0 {
			out[name+"rtt"] = float64(s.DirectRTT.Microseconds()) / 1000
		}
		p, ok := prev[s.Key]
		prev[s.Key] = meshCounter{s.RxBytes, s.TxBytes}
		if !ok || s.RxBytes < p.rx || s.TxBytes < p.tx {
			continue
		}
		out[name+"rx"] = float64(s.RxBytes-p.rx) / elapsed
		out[name+"tx"] = float64(s.TxBytes-p.tx) / elapsed
	}
	for k := range prev {
		if !seen[k] {
			delete(prev, k)
		}
	}
	return out
}

// SetMesh 立即更新面板告诉我们的成员列表（面板隔离节点时推过来，见 docs/mesh.md#隔离）。
func (s *agentService) SetMesh(_ context.Context, req *nagiv1.MeshConfig) (*nagiv1.SetMeshResponse, error) {
	n := s.node.mesh
	if n == nil {
		return &nagiv1.SetMeshResponse{}, nil
	}
	n.mu.Lock()
	addr := n.panelAddr[s.panel]
	n.mu.Unlock()
	n.update(s.panel, addr, req)
	return &nagiv1.SetMeshResponse{}, nil
}

// nodePeers 返回信任的面板现在列出的节点成员（面板只列在线的节点，见 docs/mesh.md）。mesh 成员断开告警只看这些。
func (n *meshNode) nodePeers() map[mesh.Key]bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := map[mesh.Key]bool{}
	for fp, peers := range n.panelPeers {
		if n.trusted != nil && !slices.Contains(n.trusted, fp) {
			continue
		}
		for _, mp := range peers {
			if k, err := mesh.ParseKey(mp.GetPublicKey()); err == nil && !mp.GetIsPanel() {
				out[k] = true
			}
		}
	}
	return out
}
