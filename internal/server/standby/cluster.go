package standby

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/SIPC/nagi/internal/pkg/tlsutil"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/auth"
	"github.com/SIPC/nagi/internal/server/store"
)

// 任期和主面板存在 settings 表里，随同步传给备用面板（见 docs/standby.md#谁是主面板任期）。
const (
	SettingTerm    = "panel_term"
	SettingPrimary = "panel_primary"
	// SettingMembers 是这组面板里出现过的所有面板的公钥指纹（JSON 列表，只增不减）：
	// 它们写进节点缓存的配置都算本组写的，移除备用面板以后也一样（见 docs/standby.md）。
	SettingMembers = "panel_members"
	// SettingPrimaryAddress 是主面板现在的地址（host:port），随同步传给备用面板：主面板改了地址，备用面板跟着改连新地址。
	SettingPrimaryAddress = "panel_primary_address"
	// SettingRemoved 是移除过的备用面板的公钥指纹（JSON 列表，只增不减），告诉节点不再认它们。
	SettingRemoved = "panel_removed"
)

// Removed 返回移除过的备用面板。
func Removed(ctx context.Context, q *store.Queries) []string {
	var out []string
	if v, err := q.GetSetting(ctx, SettingRemoved); err == nil {
		_ = json.Unmarshal([]byte(v), &out)
	}
	return out
}

// AddRemoved 记下移除的备用面板。
func AddRemoved(ctx context.Context, q *store.Queries, fingerprint string) error {
	list := Removed(ctx, q)
	if slices.Contains(list, fingerprint) {
		return nil
	}
	b, _ := json.Marshal(append(list, fingerprint))
	return q.SetSetting(ctx, store.SetSettingParams{Key: SettingRemoved, Value: string(b)})
}

// SettingSeenTerm 是本面板向别的面板核实过的最大任期。是本面板自己的设置，同步时不覆盖。
const SettingSeenTerm = "seen_term"

// SettingUpdateState 是本面板记下的面板和节点更新状态（见 internal/server/api/upgrades.go），每个面板自己的。
const SettingUpdateState = "update_state"

// SettingUpdateChannel 是本面板的更新渠道（release.ChannelStable、ChannelPre），没有时是正式版。每个面板自己的，不同步。
const SettingUpdateChannel = "update_channel"

func seenTerm(ctx context.Context, q *store.Queries) uint64 {
	v, _ := q.GetSetting(ctx, SettingSeenTerm)
	n, _ := strconv.ParseUint(v, 10, 64)
	return n
}

// SeeTerm 记下向别的面板核实过的任期。
func SeeTerm(ctx context.Context, q *store.Queries, term uint64) error {
	if term <= seenTerm(ctx, q) {
		return nil
	}
	return q.SetSetting(ctx, store.SetSettingParams{Key: SettingSeenTerm, Value: strconv.FormatUint(term, 10)})
}

// Members 返回这组面板里出现过的所有面板：记下的成员、当前主面板和登记的备用面板。
func Members(ctx context.Context, q *store.Queries) []string {
	var out []string
	if v, err := q.GetSetting(ctx, SettingMembers); err == nil {
		_ = json.Unmarshal([]byte(v), &out)
	}
	if v, err := q.GetSetting(ctx, SettingPrimary); err == nil && v != "" {
		out = append(out, v)
	}
	if rows, err := q.ListStandbyPanels(ctx); err == nil {
		for _, r := range rows {
			out = append(out, r.ServerFp)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// AddMember 把面板记进成员列表。
func AddMember(ctx context.Context, q *store.Queries, fingerprint string) error {
	var list []string
	if v, err := q.GetSetting(ctx, SettingMembers); err == nil {
		_ = json.Unmarshal([]byte(v), &list)
	}
	if slices.Contains(list, fingerprint) {
		return nil
	}
	b, _ := json.Marshal(append(list, fingerprint))
	return q.SetSetting(ctx, store.SetSettingParams{Key: SettingMembers, Value: string(b)})
}

// Term 返回当前的任期和主面板的公钥指纹。
func Term(ctx context.Context, q *store.Queries) (uint64, string) {
	v, _ := q.GetSetting(ctx, SettingTerm)
	term, _ := strconv.ParseUint(v, 10, 64)
	primary, _ := q.GetSetting(ctx, SettingPrimary)
	return max(term, 1), primary
}

// Init 在主面板启动时记下自己是主面板（第一次启动时任期为 1）。
func Init(ctx context.Context, q *store.Queries, fingerprint string) error {
	if err := AddMember(ctx, q, fingerprint); err != nil {
		return err
	}
	if v, err := q.GetSetting(ctx, SettingPrimary); err == nil && v != "" {
		return nil
	}
	if err := q.SetSetting(ctx, store.SetSettingParams{Key: SettingTerm, Value: "1"}); err != nil {
		return err
	}
	return q.SetSetting(ctx, store.SetSettingParams{Key: SettingPrimary, Value: fingerprint})
}

// Cluster 返回只读快照。刷新失败时不下发过期的成员列表，下一次上报在后台重试。
func (p *Primary) Cluster() *nagiv1.PanelCluster {
	c := p.cluster.Load()
	if c == nil && p.clusterMu.TryLock() {
		go func() {
			defer p.clusterMu.Unlock()
			if p.cluster.Load() == nil {
				p.loadCluster()
			}
		}()
	}
	return c
}

// RefreshCluster 在主面板启动、任期、地址或成员改变时调用。串行加载，防止旧查询覆盖新配置。
func (p *Primary) RefreshCluster() {
	p.clusterMu.Lock()
	defer p.clusterMu.Unlock()
	p.cluster.Store(nil)
	p.loadCluster()
}

func (p *Primary) loadCluster() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := readCluster(ctx, p.Q)
	if err != nil {
		p.Log.Warn("刷新主备面板信息失败", "err", err)
		return
	}
	p.cluster.Store(c)
}

// LoadTerm 只读取已提交的任期，不能把读取失败当作第一任期。
func LoadTerm(ctx context.Context, q *store.Queries) (uint64, error) {
	v, err := q.GetSetting(ctx, SettingTerm)
	if err != nil {
		return 0, err
	}
	term, err := strconv.ParseUint(v, 10, 64)
	if err != nil || term == 0 {
		return 0, fmt.Errorf("无效的面板任期：%q", v)
	}
	return term, nil
}

func readCluster(ctx context.Context, q *store.Queries) (*nagiv1.PanelCluster, error) {
	addr, err := q.GetSetting(ctx, SettingPrimaryAddress)
	if err != nil {
		return nil, err
	}
	primary, err := q.GetSetting(ctx, SettingPrimary)
	if err != nil {
		return nil, err
	}
	term, err := LoadTerm(ctx, q)
	if err != nil {
		return nil, err
	}
	c := &nagiv1.PanelCluster{Term: term, Primary: primary,
		Panels: []*nagiv1.ClusterPanel{{Address: addr, Fingerprint: primary}}}
	if v, err := q.GetSetting(ctx, SettingRemoved); err == nil {
		if err := json.Unmarshal([]byte(v), &c.Removed); err != nil {
			return nil, err
		}
	} else if err != sql.ErrNoRows {
		return nil, err
	}
	rows, err := q.ListStandbyPanels(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		c.Panels = append(c.Panels, &nagiv1.ClusterPanel{Address: r.Address, Fingerprint: r.ServerFp})
	}
	return c, nil
}

// Promote 把备用面板提升为主面板（见 docs/standby.md#提升）：任期加一（也比核实过的别的面板的任期大）、
// 记下自己是主面板；把原主面板登记为备用面板（它回来后核实本面板是主面板，自动降为备用、从本面板同步）；删掉 standby.json。
// 数据库的改动在一个事务里。调用前要先停止同步，免得之后再收到的快照把这些改动覆盖掉。
func Promote(ctx context.Context, d *sql.DB, q *store.Queries, dataDir, self string, info *Info) (uint64, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	qt := q.WithTx(tx)
	term, _ := Term(ctx, qt)
	term = max(term, seenTerm(ctx, qt)) + 1
	if err := qt.SetSetting(ctx, store.SetSettingParams{Key: SettingTerm, Value: strconv.FormatUint(term, 10)}); err != nil {
		return 0, err
	}
	if err := qt.SetSetting(ctx, store.SetSettingParams{Key: SettingPrimary, Value: self}); err != nil {
		return 0, err
	}
	if err := AddMember(ctx, qt, self); err != nil {
		return 0, err
	}
	if err := qt.DeleteStandbyPanelByServerFP(ctx, self); err != nil {
		return 0, err
	}
	if info.PrimaryFingerprint != "" {
		if _, err := qt.GetStandbyPanelByServerFP(ctx, info.PrimaryFingerprint); err != nil {
			id, err := auth.RandomToken()
			if err != nil {
				return 0, err
			}
			if err := qt.InsertStandbyPanel(ctx, store.InsertStandbyPanelParams{
				ID: strings.ToLower(id[:12]), Name: "原主面板", Address: info.PrimaryAddress, ServerFp: info.PrimaryFingerprint, CreatedAt: time.Now().Unix(),
			}); err != nil {
				return 0, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if err := os.Remove(infoPath(dataDir)); err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	return term, nil
}

// PanelStatus 是 GET /api/standby/status 的回复：面板的任期、主面板和自己是不是主面板。公开信息，不需要登录。
type PanelStatus struct {
	Term      uint64 `json:"term"`
	Primary   string `json:"primary"`
	IsPrimary bool   `json:"is_primary"`
}

// StatusALPN 是询问面板状态时声明的 ALPN：面板据此索要客户端证书，只回答出示了同一组面板 CA 签发的证书的调用方
// （见 docs/standby.md#发现新的主面板）。同时声明 http/1.1，旧版本的面板照常回答。
const StatusALPN = "nagi-status/1"

// FetchStatus 向 address 上的面板要它的状态，钉住 fingerprint：回复确实来自那个面板。cert 是本面板的证书，
// 对方据此认出是同一组的面板。
func FetchStatus(ctx context.Context, address, fingerprint string, cert *tls.Certificate) (PanelStatus, error) {
	cfg := tlsutil.PinnedConfig(fingerprint)
	cfg.NextProtos = []string{StatusALPN, "http/1.1"}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+address+"/api/standby/status", nil)
	if err != nil {
		return PanelStatus{}, err
	}
	res, err := client.Do(req)
	if err != nil {
		return PanelStatus{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return PanelStatus{}, fmt.Errorf("面板返回 %s", res.Status)
	}
	var st PanelStatus
	err = json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&st)
	return st, err
}
