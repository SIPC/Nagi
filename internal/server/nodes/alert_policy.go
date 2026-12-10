package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"

	"github.com/SIPC/nagi/internal/pkg/alert"
	"github.com/SIPC/nagi/internal/pkg/i18n"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// 告警规则的全局默认值和覆盖（见 docs/monitoring.md#告警）。规则不含密钥，存成明文：全局的在 settings 的 alert_policy，
// 节点、项目、容器的在 alert_*_overrides 表。主备照常随 panel.db 同步。

const (
	settingAlertPolicy = "alert_policy"
	// settingAlertPolicyMigrated：旧版本的节点、项目、容器规则已经换成覆盖（只做一次）。
	settingAlertPolicyMigrated = "alert_policy_migrated"
	// settingAlertPolicy038、settingNodeOverrides038：v0.38.0 新增规则（alert.Since038）的全局设置和节点覆盖。
	// 单独存是为了回退：v0.37.x 的面板读 alert_policy 和覆盖表，保存时整层检查规则名，见到不认识的就拒绝，
	// 回退以后全局设置和节点的覆盖都改不了。旧版本不读这两项，回退后新规则的设置留着，再升级时照旧生效。
	// 新增规则只能设在全局和节点上（都是节点或面板规则），不会出现在项目、容器、映射的覆盖里。
	settingAlertPolicy038   = "alert_policy_v038"
	settingNodeOverrides038 = "alert_node_overrides_v038"
)

// alertRules038 读一项新增规则的设置（键 → 规则）。
func (r *Registry) alertRules038(ctx context.Context, key string) (map[string]map[string]*nagiv1.AlertRule, error) {
	out := map[string]map[string]*nagiv1.AlertRule{}
	v, err := r.q.GetSetting(ctx, key)
	if err != nil || v == "" {
		return out, nil
	}
	raw := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(v), &raw); err != nil {
		return nil, err
	}
	for k, b := range raw {
		o := &nagiv1.AlertOverride{}
		if err := protojson.Unmarshal(b, o); err != nil {
			return nil, err
		}
		out[k] = o.GetRules()
	}
	return out, nil
}

// setAlertRules038 写一项新增规则的设置里的一个键，rules 为空时去掉这个键。
func (r *Registry) setAlertRules038(ctx context.Context, key, id string, rules map[string]*nagiv1.AlertRule) error {
	all, err := r.alertRules038(ctx, key)
	if err != nil {
		return err
	}
	if len(rules) == 0 {
		delete(all, id)
	} else {
		all[id] = rules
	}
	raw := map[string]json.RawMessage{}
	for k, v := range all {
		b, err := protojson.Marshal(&nagiv1.AlertOverride{Rules: v})
		if err != nil {
			return err
		}
		raw[k] = b
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return r.q.SetSetting(ctx, store.SetSettingParams{Key: key, Value: string(b)})
}

// withRules038 把新增规则的设置合并进一层（存的时候分开，用的时候合在一起）。
func withRules038(layer, added map[string]*nagiv1.AlertRule) map[string]*nagiv1.AlertRule {
	if len(added) == 0 {
		return layer
	}
	out := maps.Clone(layer)
	if out == nil {
		out = map[string]*nagiv1.AlertRule{}
	}
	maps.Copy(out, added)
	return out
}

// ErrAlertConflict 是规则被别人改过时的错误。
var ErrAlertConflict = i18n.New("告警规则已被修改，请刷新后重试")

// AlertPolicy 读取全局设置，没有时为空（全用内置默认值）。
func (r *Registry) AlertPolicy(ctx context.Context) (*nagiv1.AlertPolicy, error) {
	p := &nagiv1.AlertPolicy{}
	if v, err := r.q.GetSetting(ctx, settingAlertPolicy); err == nil && v != "" {
		if err := protojson.Unmarshal([]byte(v), p); err != nil {
			return nil, err
		}
	}
	added, err := r.alertRules038(ctx, settingAlertPolicy038)
	if err != nil {
		return nil, err
	}
	p.Rules = withRules038(p.Rules, added[""])
	return p, nil
}

// SetAlertPolicy 保存全局设置并下发给所有节点；base 是读到的修订号。项目和容器的生效规则由 onChange 重新下发。
func (r *Registry) SetAlertPolicy(ctx context.Context, p *nagiv1.AlertPolicy, base int64) (*nagiv1.AlertPolicy, error) {
	if err := alert.CheckLayer(p.GetRules(), ""); err != nil {
		return nil, err
	}
	if n := p.GetFlapCount(); n != 0 && (n < 2 || n > 20) {
		return nil, i18n.New("抖动保护的次数须在 2–20 之间")
	}
	if n := p.GetFlapWindowMinutes(); n != 0 && (n < 10 || n > 1440) {
		return nil, i18n.New("抖动保护的时间窗口须在 10–1440 分钟之间")
	}
	if l := p.GetLanguage(); l != "" && l != "zh-CN" && l != "en" {
		return nil, i18n.New("通知语言只能是中文或英文")
	}
	r.policyMu.Lock()
	defer r.policyMu.Unlock()
	cur, err := r.AlertPolicy(ctx)
	if err != nil {
		return nil, err
	}
	if cur.GetRevision() != base {
		return nil, ErrAlertConflict
	}
	next := &nagiv1.AlertPolicy{Rules: alert.Clean(p.GetRules()), Language: p.GetLanguage(), FlapWindowMinutes: p.GetFlapWindowMinutes(),
		FlapCount: p.GetFlapCount(), Revision: cur.GetRevision() + 1, Notifications: cur.GetNotifications()} // 通知开关只由 SetAlertNotification 改
	if err := r.savePolicy(ctx, next); err != nil {
		return nil, err
	}
	r.pushAllAlertConfigs()
	return next, nil
}

// NoticeOn 判断告警键对应的事件通知开着没有（见 alert.Notices）。读不到设置时照常发送。
func (r *Registry) NoticeOn(ctx context.Context, key string) bool {
	p, err := r.AlertPolicy(ctx)
	return err != nil || alert.NoticeOn(p.GetNotifications(), key)
}

// SetAlertNotification 打开或关掉一项事件通知；before 在保存之前调用，失败时不保存（关掉时用来先发通知到当前渠道）。
func (r *Registry) SetAlertNotification(ctx context.Context, key string, enabled bool, base int64, before func() error) (*nagiv1.AlertPolicy, error) {
	if _, ok := alert.NoticeByKey(key); !ok {
		return nil, i18n.Errorf("没有事件通知 %s", key)
	}
	r.policyMu.Lock()
	defer r.policyMu.Unlock()
	cur, err := r.AlertPolicy(ctx)
	if err != nil {
		return nil, err
	}
	if cur.GetRevision() != base {
		return nil, ErrAlertConflict
	}
	next := proto.CloneOf(cur)
	next.Revision++
	if enabled {
		delete(next.Notifications, key)
	} else {
		if next.Notifications == nil {
			next.Notifications = map[string]bool{}
		}
		next.Notifications[key] = false
	}
	if before != nil {
		if err := before(); err != nil {
			return nil, err
		}
	}
	if err := r.savePolicy(ctx, next); err != nil {
		return nil, err
	}
	r.pushAllAlertConfigs()
	return next, nil
}

// savePolicy 保存全局设置：新增规则存进 alert_policy_v038，alert_policy 里只有旧版本认识的规则。
func (r *Registry) savePolicy(ctx context.Context, p *nagiv1.AlertPolicy) error {
	old, added := alert.SplitSince038(p.GetRules())
	stored := proto.CloneOf(p)
	stored.Rules = old
	b, err := protojson.Marshal(stored)
	if err != nil {
		return err
	}
	if err := r.setAlertRules038(ctx, settingAlertPolicy038, "", added); err != nil {
		return err
	}
	return r.q.SetSetting(ctx, store.SetSettingParams{Key: settingAlertPolicy, Value: string(b)})
}

// AlertOverrides 返回全部覆盖。
func (r *Registry) AlertOverrides(ctx context.Context) ([]*nagiv1.AlertOverride, error) {
	rows, err := r.q.ListAlertOverrides(ctx)
	if err != nil {
		return nil, err
	}
	added, err := r.alertRules038(ctx, settingNodeOverrides038)
	if err != nil {
		return nil, err
	}
	out := make([]*nagiv1.AlertOverride, 0, len(rows))
	for _, row := range rows {
		o := overrideProto(row)
		if o.GetScope() == "node" {
			o.Rules = withRules038(o.Rules, added[o.GetNodeId()])
			delete(added, o.GetNodeId())
		}
		out = append(out, o)
	}
	// 只改了新增规则的节点在覆盖表里没有行。
	for _, id := range slices.Sorted(maps.Keys(added)) {
		out = append(out, &nagiv1.AlertOverride{Scope: "node", NodeId: id, Rules: added[id]})
	}
	return out, nil
}

func overrideProto(row store.AlertOverride) *nagiv1.AlertOverride {
	o := &nagiv1.AlertOverride{}
	if len(row.Rules) > 0 {
		_ = proto.Unmarshal(row.Rules, o) // 存的就是 AlertOverride，只用它的 rules
	}
	return &nagiv1.AlertOverride{Scope: row.Scope, NodeId: row.NodeID, ProjectId: row.ProjectID, Container: row.Container, Route: row.Route, Rules: o.GetRules(), Revision: row.Revision}
}

// alertOverride 读一条覆盖，没有时返回 nil 的 rules。
func (r *Registry) alertOverride(ctx context.Context, o store.AlertOverride) (map[string]*nagiv1.AlertRule, error) {
	row, err := r.q.GetAlertOverride(ctx, o)
	if err != nil {
		return nil, err
	}
	rules := overrideProto(row).GetRules()
	if o.Scope == "node" {
		added, err := r.alertRules038(ctx, settingNodeOverrides038)
		if err != nil {
			return nil, err
		}
		rules = withRules038(rules, added[o.NodeID])
	}
	return rules, nil
}

// AlertLayers 返回一个容器（container 为空时是项目）的规则层：全局、项目、容器。
func (r *Registry) AlertLayers(ctx context.Context, projectID, container string) (*nagiv1.AlertPolicy, []map[string]*nagiv1.AlertRule, error) {
	policy, err := r.AlertPolicy(ctx)
	if err != nil {
		return nil, nil, err
	}
	project, err := r.alertOverride(ctx, store.AlertOverride{Scope: "project", ProjectID: projectID})
	if err != nil {
		return nil, nil, err
	}
	layers := []map[string]*nagiv1.AlertRule{project}
	if container != "" {
		c, err := r.alertOverride(ctx, store.AlertOverride{Scope: "container", ProjectID: projectID, Container: container})
		if err != nil {
			return nil, nil, err
		}
		layers = append(layers, c)
	}
	return policy, layers, nil
}

// ContainerAlertRules 返回容器生效的规则（随容器配置、入口计划下发给节点）。读不到时返回 nil，节点按旧字段判断。
func (r *Registry) ContainerAlertRules(ctx context.Context, projectID, container string) *nagiv1.EffectiveAlertRules {
	policy, layers, err := r.AlertLayers(ctx, projectID, container)
	if err != nil {
		r.log.Warn("读取告警规则失败", "project", projectID, "container", container, "err", err)
		return nil
	}
	return alert.Effective(policy, false, layers...)
}

// NodeAlertEffective 返回节点生效的规则。
func (r *Registry) NodeAlertEffective(ctx context.Context, nodeID string) (*nagiv1.EffectiveAlertRules, error) {
	policy, err := r.AlertPolicy(ctx)
	if err != nil {
		return nil, err
	}
	node, err := r.alertOverride(ctx, store.AlertOverride{Scope: "node", NodeID: nodeID})
	if err != nil {
		return nil, err
	}
	return alert.Effective(policy, true, node), nil
}

// SetAlertOverride 保存一条覆盖（整组替换），检查规则、对象和修订号。节点的覆盖立即下发；项目、容器的由调用方重新下发容器配置。
func (r *Registry) SetAlertOverride(ctx context.Context, o *nagiv1.AlertOverride, base int64) (*nagiv1.AlertOverride, error) {
	row := store.AlertOverride{Scope: o.GetScope(), NodeID: o.GetNodeId(), ProjectID: o.GetProjectId(), Container: o.GetContainer()}
	policy, err := r.AlertPolicy(ctx)
	if err != nil {
		return nil, err
	}
	below := []map[string]*nagiv1.AlertRule{policy.GetRules()}
	switch row.Scope {
	case "node":
		if _, err := r.q.GetNode(ctx, row.NodeID); err != nil {
			return nil, i18n.New("节点不存在")
		}
		row.ProjectID, row.Container = "", ""
		err = alert.CheckLayer(o.GetRules(), "node", below...)
	case "project":
		if _, err := r.q.GetProject(ctx, row.ProjectID); err != nil {
			return nil, i18n.New("项目不存在")
		}
		row.NodeID, row.Container = "", ""
		err = alert.CheckLayer(o.GetRules(), "project", below...)
	case "container":
		if _, err := r.q.GetContainer(ctx, store.GetContainerParams{ProjectID: row.ProjectID, Name: row.Container}); err != nil {
			return nil, i18n.New("容器不存在")
		}
		row.NodeID = ""
		project, perr := r.alertOverride(ctx, store.AlertOverride{Scope: "project", ProjectID: row.ProjectID})
		if perr != nil {
			return nil, perr
		}
		err = alert.CheckLayer(o.GetRules(), "container", append(below, project)...)
	case "route":
		routes, rerr := r.q.ListRoutes(ctx, row.ProjectID)
		if rerr != nil {
			return nil, rerr
		}
		i := slices.IndexFunc(routes, func(x store.Route) bool { return x.Name == o.GetRoute() })
		if i < 0 {
			return nil, i18n.New("端口映射不存在")
		}
		rt := routes[i]
		row.NodeID, row.Container, row.Route = "", "", rt.Name
		_, layers, lerr := r.AlertLayers(ctx, row.ProjectID, rt.Container)
		if lerr != nil {
			return nil, lerr
		}
		err = alert.CheckLayer(o.GetRules(), "route", append(below, layers...)...)
	default:
		return nil, i18n.New("覆盖只能设置在节点、项目、容器或端口映射上")
	}
	if err != nil {
		return nil, err
	}
	rules := alert.Clean(o.GetRules())
	old, added := alert.SplitSince038(rules)
	if len(rules) > 0 {
		// 只有新增规则时也写一行，修订号照旧由这一行管：存一个没有 rules、只有占位 route 的 AlertOverride
		// （空消息编码后是 0 字节，会被当成删除）。v0.37.x 和这里一样只读 rules，读到的是没有规则。
		keep := &nagiv1.AlertOverride{Rules: old}
		if len(old) == 0 {
			keep.Route = "-"
		}
		if row.Rules, err = proto.Marshal(keep); err != nil {
			return nil, err
		}
	}
	if row.Scope == "node" {
		// 先核对修订号，再写新增规则，最后写覆盖表（修订号加一）；不一致时最多是新增规则已写、修订号没变，再保存一次即可。
		if cur, err := r.q.GetAlertOverride(ctx, row); err != nil {
			return nil, err
		} else if cur.Revision != base {
			return nil, ErrAlertConflict
		}
		if err := r.setAlertRules038(ctx, settingNodeOverrides038, row.NodeID, added); err != nil {
			return nil, err
		}
	} else if len(added) > 0 {
		return nil, i18n.New("这条规则只能在全局或节点上设置") // CheckLayer 已经拒绝，兜底
	}
	rev, err := r.q.SetAlertOverride(ctx, row, base)
	if errors.Is(err, store.ErrAlertOverrideConflict) {
		return nil, ErrAlertConflict
	}
	if err != nil {
		return nil, err
	}
	if row.Scope == "node" {
		if c, err := r.Get(row.NodeID); err == nil {
			go r.pushAlertConfig(context.Background(), c, nil)
		}
	}
	return &nagiv1.AlertOverride{Scope: row.Scope, NodeId: row.NodeID, ProjectId: row.ProjectID, Container: row.Container, Route: row.Route, Rules: rules, Revision: rev}, nil
}

// RouteAlertRules 返回容器下有映射层覆盖的映射生效的规则（键是映射名）；没有覆盖的映射不在里面，用容器的。
func (r *Registry) RouteAlertRules(ctx context.Context, projectID, container string) map[string]*nagiv1.EffectiveAlertRules {
	routes, err := r.q.ListRoutes(ctx, projectID)
	if err != nil {
		return nil
	}
	var out map[string]*nagiv1.EffectiveAlertRules
	for _, rt := range routes {
		if rt.Container != container {
			continue
		}
		own, err := r.alertOverride(ctx, store.AlertOverride{Scope: "route", ProjectID: projectID, Route: rt.Name})
		if err != nil || len(own) == 0 {
			continue
		}
		policy, layers, err := r.AlertLayers(ctx, projectID, container)
		if err != nil {
			continue
		}
		if out == nil {
			out = map[string]*nagiv1.EffectiveAlertRules{}
		}
		out[rt.Name] = alert.Effective(policy, false, append(layers, own)...)
	}
	return out
}

// ForgetNodeAlertRules 删除被移除的节点的覆盖。
func (r *Registry) ForgetNodeAlertRules(ctx context.Context, nodeID string) error {
	if err := r.setAlertRules038(ctx, settingNodeOverrides038, nodeID, nil); err != nil {
		return err
	}
	return r.q.DeleteNodeAlertOverride(ctx, nodeID)
}

func (r *Registry) pushAllAlertConfigs() {
	for _, c := range r.Conns() {
		go r.pushAlertConfig(context.Background(), c, nil)
	}
}

// ---- 旧规则的迁移 ----

// LegacyContainerRules 是旧版本里一个容器的规则：项目的和容器单独设置的。
type LegacyContainerRules struct {
	ProjectID string
	Container string
	Project   *nagiv1.AlertRules
	Own       *nagiv1.AlertRules
}

// MigrateAlertPolicy 把旧版本的节点、项目、容器规则换成覆盖，只在主面板上做一次（见 docs/monitoring.md#告警）：
//   - 节点、项目：写了的阈值、关掉的开关各成为覆盖的字段；
//   - 容器单独设置的：只留和项目当时的生效值不一样的字段，其余以后跟随项目。
//
// 已经有覆盖的对象不动。projects 返回旧版本的项目规则（按项目）和容器单独设置的规则。
func (r *Registry) MigrateAlertPolicy(ctx context.Context, projects func(context.Context) (map[string]*nagiv1.AlertRules, []LegacyContainerRules, error)) error {
	if r.ReadOnly {
		return nil
	}
	if err := r.migrateLoginNotices(ctx); err != nil {
		return err
	}
	if v, err := r.q.GetSetting(ctx, settingAlertPolicyMigrated); err == nil && v != "" {
		return nil
	}
	nodes, err := r.q.ListNodes(ctx)
	if err != nil {
		return err
	}
	projectRules, containers, err := projects(ctx)
	if err != nil {
		return err
	}
	set := func(o store.AlertOverride, rules map[string]*nagiv1.AlertRule) error {
		if len(rules) == 0 {
			return nil
		}
		if cur, err := r.q.GetAlertOverride(ctx, o); err != nil || cur.Revision != 0 {
			return err
		}
		b, err := proto.Marshal(&nagiv1.AlertOverride{Rules: rules})
		if err != nil {
			return err
		}
		o.Rules = b
		_, err = r.q.SetAlertOverride(ctx, o, 0)
		return err
	}
	count := 0
	for _, n := range nodes {
		rules := alert.FromLegacy(NodeAlertRules(n), alert.NodeRules)
		if err := set(store.AlertOverride{Scope: "node", NodeID: n.ID}, rules); err != nil {
			return err
		}
		count += len(rules)
	}
	for id, legacy := range projectRules {
		rules := alert.FromLegacy(legacy, alert.ContainerRules)
		if err := set(store.AlertOverride{Scope: "project", ProjectID: id}, rules); err != nil {
			return err
		}
		count += len(rules)
	}
	for _, c := range containers {
		if c.Own == nil {
			continue
		}
		rules := diffLegacy(c.Project, c.Own)
		if err := set(store.AlertOverride{Scope: "container", ProjectID: c.ProjectID, Container: c.Container}, rules); err != nil {
			return err
		}
		count += len(rules)
	}
	if err := r.q.SetSetting(ctx, store.SetSettingParams{Key: settingAlertPolicyMigrated, Value: "1"}); err != nil {
		return err
	}
	r.log.Info("已把旧的告警规则换成覆盖", "rules", strconv.Itoa(count))
	r.pushAllAlertConfigs()
	return nil
}

// legacyLoginNotices 是以前 设置 → 告警 → 登录安全 的三个开关（设置项为 "0" 表示关闭）和对应的事件通知。
var legacyLoginNotices = map[string]string{
	"alert_totp_failures":   "login_totp",
	"alert_login_ratelimit": "login_ratelimit",
	"alert_admin_network":   "login_new_network",
}

// migrateLoginNotices 把以前关掉的登录安全开关换成事件通知的开关（只做一次；旧设置项保留，回滚到旧版本时还在）。
func (r *Registry) migrateLoginNotices(ctx context.Context) error {
	const done = "alert_notices_migrated"
	if v, err := r.q.GetSetting(ctx, done); err == nil && v != "" {
		return nil
	}
	r.policyMu.Lock()
	defer r.policyMu.Unlock()
	p, err := r.AlertPolicy(ctx)
	if err != nil {
		return err
	}
	changed := false
	for setting, key := range legacyLoginNotices {
		if v, err := r.q.GetSetting(ctx, setting); err == nil && v == "0" {
			if p.Notifications == nil {
				p.Notifications = map[string]bool{}
			}
			p.Notifications[key], changed = false, true
		}
	}
	if changed {
		p.Revision++
		if err := r.savePolicy(ctx, p); err != nil {
			return err
		}
	}
	return r.q.SetSetting(ctx, store.SetSettingParams{Key: done, Value: "1"})
}

// diffLegacy 返回容器单独设置的规则里和项目生效值不一样的字段。
// 以前容器单独设置的规则整组替换项目的，没写的字段用内置默认值（不是项目的），所以按「内置默认 + 容器自己的」比较。
func diffLegacy(project, own *nagiv1.AlertRules) map[string]*nagiv1.AlertRule {
	return diffEffective(alert.Merge(alert.FromLegacy(project, alert.ContainerRules)), alert.Merge(alert.FromLegacy(own, alert.ContainerRules)), alert.ContainerRules)
}

// DiffRules 返回 layer 盖到 base（生效值）上以后，和 base 不一样的字段（names 里的规则）。
func DiffRules(base, layer map[string]*nagiv1.AlertRule, names []string) map[string]*nagiv1.AlertRule {
	return diffEffective(base, alert.Merge(base, layer), names)
}

// diffEffective 返回 mine 和 base（都是生效值）不一样的字段。
func diffEffective(base, mine map[string]*nagiv1.AlertRule, names []string) map[string]*nagiv1.AlertRule {
	out := map[string]*nagiv1.AlertRule{}
	for _, name := range names {
		a, b := base[name], mine[name]
		if a == nil || proto.Equal(a, b) {
			continue
		}
		x := &nagiv1.AlertRule{}
		if a.GetEnabled() != b.GetEnabled() {
			x.Enabled = proto.Bool(b.GetEnabled())
		}
		for _, f := range []struct{ a, b, x **float64 }{{&a.Threshold, &b.Threshold, &x.Threshold}, {&a.RecoverThreshold, &b.RecoverThreshold, &x.RecoverThreshold}, {&a.MinRequests, &b.MinRequests, &x.MinRequests}} {
			if *f.b != nil && (*f.a == nil || **f.a != **f.b) {
				*f.x = proto.Float64(**f.b)
			}
		}
		for _, f := range []struct{ a, b, x **uint32 }{{&a.ForSeconds, &b.ForSeconds, &x.ForSeconds}, {&a.RecoverSeconds, &b.RecoverSeconds, &x.RecoverSeconds}, {&a.RepeatMinutes, &b.RepeatMinutes, &x.RepeatMinutes}, {&a.WindowMinutes, &b.WindowMinutes, &x.WindowMinutes}} {
			if *f.b != nil && (*f.a == nil || **f.a != **f.b) {
				*f.x = proto.Uint32(**f.b)
			}
		}
		out[name] = x
	}
	return alert.Clean(out)
}

// ReplaceAlertOverride 不检查修订号，直接替换一条覆盖（旧接口用：它们按整组提交，没有修订号）。
func (r *Registry) ReplaceAlertOverride(ctx context.Context, o *nagiv1.AlertOverride) error {
	for range 3 {
		cur, err := r.q.GetAlertOverride(ctx, store.AlertOverride{Scope: o.GetScope(), NodeID: o.GetNodeId(), ProjectID: o.GetProjectId(), Container: o.GetContainer(), Route: o.GetRoute()})
		if err != nil {
			return err
		}
		if _, err = r.SetAlertOverride(ctx, o, cur.Revision); !errors.Is(err, ErrAlertConflict) {
			return err
		}
	}
	return ErrAlertConflict
}
