package nodes

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/SIPC/nagi/internal/pkg/mesh"
	"github.com/SIPC/nagi/internal/server/store"
)

// WireGuard 预共享密钥（见 docs/mesh.md#预共享密钥）。
//
// 面板只保存一把随机的根密钥，每对成员的 PSK 由它和两端的公钥算出（HMAC-SHA256），所以每对各不相同，
// 一个节点拿到的 PSK 推不出别的成员之间的。根密钥用面板主密钥加密存在 settings 表里，随备用面板同步、进面板备份；
// 只有主面板轮换：每 meshPSKMaxAge 一次，移除或隔离节点时立即一次。

// SettingMeshPSK 是根密钥在 settings 表里的键。值是主密钥加密的 meshPSKRoot（JSON），再 base64。
const SettingMeshPSK = "mesh_psk"

// meshPSKMaxAge 是根密钥最长用多久。从旧备份恢复的面板启动时根密钥已经过期，马上换掉。
const meshPSKMaxAge = 24 * time.Hour

var meshPSKContext = []byte(SettingMeshPSK)

type meshPSKRoot struct {
	Key []byte `json:"key"`
	// Epoch 是轮换时间（Unix 毫秒），每次比上一次大。节点合并几个面板的成员列表时，节点之间的 PSK 用代次最大的那份。
	Epoch uint64 `json:"epoch"`
}

// meshPSK 是内存里的根密钥，r.pskMu 保护。epoch 为 0 表示没有（旧主面板、读不出来），不给任何一对发 PSK。
type meshPSK struct {
	root  [32]byte
	epoch uint64
	// supported 是上报过支持 PSK 的节点：第一次看到时立即推一次成员列表，对端不用等下一次上报才启用。
	supported map[string]bool
}

// pskFor 返回 a、b 之间的 PSK。两端算出来一样（公钥按字节序排好）。
func (p meshPSK) pskFor(a, b mesh.Key) mesh.Key {
	if p.epoch == 0 || a == b {
		return mesh.Key{}
	}
	if bytes.Compare(a[:], b[:]) > 0 {
		a, b = b, a
	}
	h := hmac.New(sha256.New, p.root[:])
	h.Write([]byte("nagi-mesh-psk\x00"))
	h.Write(a[:])
	h.Write(b[:])
	var k mesh.Key
	copy(k[:], h.Sum(nil))
	return k
}

// meshPSKState 返回根密钥的快照。
func (r *Registry) meshPSKState() meshPSK {
	r.pskMu.Lock()
	defer r.pskMu.Unlock()
	return meshPSK{root: r.psk.root, epoch: r.psk.epoch}
}

// readMeshPSK 从数据库读根密钥。没有或读不出来时 epoch 为 0。
func (r *Registry) readMeshPSK(ctx context.Context) (meshPSKRoot, bool) {
	var out meshPSKRoot
	if r.q == nil || r.sealer == nil {
		return out, false
	}
	v, err := r.q.GetSetting(ctx, SettingMeshPSK)
	if err != nil || v == "" {
		return out, false
	}
	sealed, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return out, false
	}
	plain, err := r.sealer.Open(sealed, meshPSKContext)
	if err != nil || json.Unmarshal(plain, &out) != nil || len(out.Key) != 32 || out.Epoch == 0 {
		r.log.Warn("mesh 预共享密钥无法读取，暂不下发")
		return meshPSKRoot{}, false
	}
	return out, true
}

// reloadMeshPSK 从数据库重新加载根密钥（备用面板每次同步以后），变了返回 true。
func (r *Registry) reloadMeshPSK(ctx context.Context) bool {
	root, ok := r.readMeshPSK(ctx)
	r.pskMu.Lock()
	defer r.pskMu.Unlock()
	if !ok {
		// 读不出来时保留原来的：一次查询失败不能让所有隧道换回不带 PSK。
		return false
	}
	if root.Epoch == r.psk.epoch {
		return false
	}
	copy(r.psk.root[:], root.Key)
	r.psk.epoch = root.Epoch
	return true
}

// RotateMeshPSK 换一把新的根密钥并立即推给所有在线节点（主面板）。旧的 PSK 随之失效：
// 已有的隧道用到下一次握手（WireGuard 每 2 分钟一次），两端都换好以后用新的握手，不会断开。
func (r *Registry) RotateMeshPSK(ctx context.Context, reason string) error {
	if r.ReadOnly || r.q == nil || r.sealer == nil {
		return nil
	}
	var root meshPSKRoot
	root.Key = make([]byte, 32)
	if _, err := rand.Read(root.Key); err != nil {
		return err
	}
	r.pskMu.Lock()
	root.Epoch = max(uint64(time.Now().UnixMilli()), r.psk.epoch+1)
	r.pskMu.Unlock()
	plain, _ := json.Marshal(root)
	sealed, err := r.sealer.Seal(plain, meshPSKContext)
	if err != nil {
		return err
	}
	if err := r.q.SetSetting(ctx, store.SetSettingParams{Key: SettingMeshPSK, Value: base64.StdEncoding.EncodeToString(sealed)}); err != nil {
		return err
	}
	r.pskMu.Lock()
	copy(r.psk.root[:], root.Key)
	r.psk.epoch = root.Epoch
	r.pskMu.Unlock()
	r.log.Info("已轮换 mesh 预共享密钥", "reason", reason, "epoch", root.Epoch)
	r.updateMesh()
	r.pushMesh(context.WithoutCancel(ctx))
	return nil
}

// RunMeshPSK 在主面板上维护根密钥：没有或过期时换一把新的，之后每小时检查一次。
func (r *Registry) RunMeshPSK(ctx context.Context) {
	check := func() {
		root, ok := r.readMeshPSK(ctx)
		if ok {
			r.pskMu.Lock()
			copy(r.psk.root[:], root.Key)
			r.psk.epoch = root.Epoch
			r.pskMu.Unlock()
			if time.Since(time.UnixMilli(int64(root.Epoch))) < meshPSKMaxAge {
				return
			}
		}
		if err := r.RotateMeshPSK(ctx, "periodic"); err != nil && ctx.Err() == nil {
			r.log.Warn("轮换 mesh 预共享密钥失败", "err", err)
		}
	}
	check()
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			check()
		}
	}
}

// notePSKSupport 记下节点支持 PSK。第一次看到时返回 true：调用方推一次成员列表，让它的对端马上用上。
func (r *Registry) notePSKSupport(nodeID string, on bool) bool {
	r.pskMu.Lock()
	defer r.pskMu.Unlock()
	if !on || r.psk.epoch == 0 || r.psk.supported[nodeID] {
		return false
	}
	if r.psk.supported == nil {
		r.psk.supported = map[string]bool{}
	}
	r.psk.supported[nodeID] = true
	return true
}
