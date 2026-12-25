package nodes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/SIPC/nagi/internal/pkg/alert"
	"github.com/SIPC/nagi/internal/pkg/i18n"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/audit"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// settingAlertConfig 是告警配置在 settings 表里的键。配置里有 Telegram 令牌，用主密钥加密后再存。
const settingAlertConfig = "alert_config"

var alertConfigContext = []byte("alert_config")

// settingAlertConfigLost 标记告警配置随主密钥一起丢了：在用户重新保存之前不给节点下发（下发的会是空配置），
// 节点继续按原来的配置发告警。
const settingAlertConfigLost = "alert_config_lost"

// MarkAlertConfigLost 在主密钥丢失、重新生成时调用：删掉解不开的告警配置并做标记。
func MarkAlertConfigLost(ctx context.Context, q *store.Queries) error {
	if err := q.DeleteSetting(ctx, settingAlertConfig); err != nil {
		return err
	}
	return q.SetSetting(ctx, store.SetSettingParams{Key: settingAlertConfigLost, Value: "1"})
}

// AlertConfigLost 返回告警配置是否随主密钥丢了、还没有重新保存。
func (r *Registry) AlertConfigLost(ctx context.Context) bool {
	v, err := r.q.GetSetting(ctx, settingAlertConfigLost)
	return err == nil && v != ""
}

// AlertConfig 读取告警配置，没有配置时返回空配置。
func (r *Registry) AlertConfig(ctx context.Context) (*nagiv1.AlertConfig, error) {
	cfg := &nagiv1.AlertConfig{}
	v, err := r.q.GetSetting(ctx, settingAlertConfig)
	if err != nil || v == "" {
		return cfg, nil
	}
	sealed, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		return nil, err
	}
	plain, err := r.sealer.Open(sealed, alertConfigContext)
	if err != nil {
		return nil, i18n.Detail(i18n.New("无法解密告警配置，面板主密钥可能已重新生成，请重新填写告警渠道"), err)
	}
	return cfg, proto.Unmarshal(plain, cfg)
}

// SetAlertConfig 保存告警配置，并下发给所有在线节点。
func (r *Registry) SetAlertConfig(ctx context.Context, cfg *nagiv1.AlertConfig) error {
	plain, err := proto.Marshal(cfg)
	if err != nil {
		return err
	}
	sealed, err := r.sealer.Seal(plain, alertConfigContext)
	if err != nil {
		return err
	}
	if err := r.q.SetSetting(ctx, store.SetSettingParams{
		Key: settingAlertConfig, Value: base64.StdEncoding.EncodeToString(sealed),
	}); err != nil {
		return err
	}
	if err := r.q.DeleteSetting(ctx, settingAlertConfigLost); err != nil {
		return err
	}
	r.mu.RLock()
	conns := make([]*Conn, 0, len(r.conns))
	for _, c := range r.conns {
		conns = append(conns, c)
	}
	r.mu.RUnlock()
	for _, c := range conns {
		go r.pushAlertConfig(context.Background(), c, cfg)
	}
	return nil
}

// pushAlertConfig 把告警配置下发给一个节点。cfg 为 nil 时读取当前配置。
// 带上节点在面板上的名称：节点自己发的告警用它，和界面上一致（节点改过名时不再是主机名）。
func (r *Registry) pushAlertConfig(ctx context.Context, c *Conn, cfg *nagiv1.AlertConfig) {
	if r.ReadOnly || !c.trusted() {
		return
	}
	if cfg == nil {
		if r.AlertConfigLost(ctx) {
			return
		}
		var err error
		if cfg, err = r.AlertConfig(ctx); err != nil {
			r.log.Warn("读取告警配置失败", "err", err)
			return
		}
	}
	cfg = proto.CloneOf(cfg)
	cfg.NodeName = c.Name()
	// 规则按节点下发：节点自己的规则（内存、磁盘、CPU、证书）。容器的规则随容器配置下发（ContainerSpec.effective_alert_rules）。
	// 旧版本节点只认 rules，按生效值换算后一起下发。
	cfg.Rules = nil
	if eff, err := r.NodeAlertEffective(ctx, c.NodeID); err == nil {
		cfg.Effective, cfg.Rules = eff, alert.Legacy(eff)
	} else {
		r.log.Warn("读取告警规则失败", "node", c.NodeID, "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := c.Agent.SetAlertConfig(ctx, &nagiv1.SetAlertConfigRequest{Config: cfg}); err != nil {
		r.log.Warn("下发告警配置失败", "node", c.NodeID, "err", err)
	}
	r.pushAuditSinks(ctx, c)
}

// pushAuditSinks 给节点下发空的外送目标列表（见 docs/audit.md#节点本地审计）：节点的本地审计由面板代发，
// 节点不再持有凭据。v0.29.1 以前的节点收到后删掉以前保存的凭据；更早的节点没有这个接口，不报错。
func (r *Registry) pushAuditSinks(ctx context.Context, c *Conn) {
	if r.ReadOnly || c.Agent == nil || !c.trusted() {
		return
	}
	_, err := c.Agent.SetAuditSink(ctx, &nagiv1.SetAuditSinkRequest{})
	if err != nil && status.Code(err) != codes.Unimplemented {
		r.log.Warn("清除节点的日志外送配置失败", "node", c.NodeID, "err", err)
	}
}

// SendAlert 把告警发到面板配置的渠道。channelIDs 为空时发到所有渠道。没有写明语言的（面板自己的通知）用设置的通知语言。
func (r *Registry) SendAlert(ctx context.Context, a *nagiv1.Alert, channelIDs []string) error {
	cfg, err := r.AlertConfig(ctx)
	if err != nil {
		return err
	}
	if a.GetLanguage() == "" {
		if p, err := r.AlertPolicy(ctx); err == nil {
			a = proto.CloneOf(a)
			a.Language = alert.Language(p.GetLanguage())
		}
	}
	var errs []error
	for _, ch := range cfg.GetChannels() {
		if len(channelIDs) > 0 && !slices.Contains(channelIDs, ch.GetId()) {
			continue
		}
		if err := alert.Send(ctx, ch, a); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", ch.GetName(), err))
		}
	}
	return errors.Join(errs...)
}

// RelayAlert 替节点发送它直接发不出去的告警。
// 每个节点在 relayWindow 内最多代发 relayLimit 条告警：节点不一定可信，不能借面板的渠道刷屏。
const (
	relayLimit  = 30
	relayWindow = 10 * time.Minute
)

func (r *Registry) allowRelay(nodeID string) bool {
	r.relayMu.Lock()
	defer r.relayMu.Unlock()
	if r.relayed == nil {
		r.relayed = map[string][]time.Time{}
	}
	return allowWithin(r.relayed, nodeID, relayLimit)
}

func (r *Registry) allowReport(nodeID string) bool {
	r.relayMu.Lock()
	defer r.relayMu.Unlock()
	if r.reported == nil {
		r.reported = map[string][]time.Time{}
	}
	return allowWithin(r.reported, nodeID, 2*relayLimit)
}

// allowWithin 判断 relayWindow 内的次数有没有到上限，没到就记一次。调用方持有 relayMu。
func allowWithin(seen map[string][]time.Time, nodeID string, limit int) bool {
	now := time.Now()
	recent := seen[nodeID][:0]
	for _, t := range seen[nodeID] {
		if now.Sub(t) < relayWindow {
			recent = append(recent, t)
		}
	}
	if len(recent) >= limit {
		seen[nodeID] = recent
		return false
	}
	seen[nodeID] = append(recent, now)
	return true
}

// ReportAlert 把节点发出的告警记入活动记录。限制频率和长度：节点不一定可信。
func (p *panelService) ReportAlert(ctx context.Context, req *nagiv1.ReportAlertRequest) (*nagiv1.ReportAlertResponse, error) {
	if p.conn.Pending() {
		return nil, status.Error(codes.PermissionDenied, "节点尚未批准")
	}
	if !p.r.allowReport(p.conn.NodeID) {
		return nil, status.Error(codes.ResourceExhausted, "上报的告警过多，请稍后重试")
	}
	name := p.conn.NodeID
	if node, err := p.r.q.GetNode(ctx, p.conn.NodeID); err == nil && node.Name != "" {
		name = node.Name
	}
	p.r.recordAlert(ctx, name, p.conn.NodeID, req.GetAlert())
	return &nagiv1.ReportAlertResponse{}, nil
}

// alertContainer 从告警的 key 里取出它属于哪个容器：health:<项目>/<容器>/<服务>、lease:<项目>-<容器> 等。
// 没有对应的容器时返回空。
func alertContainer(key string) (project, container string) {
	kind, rest, ok := strings.Cut(key, ":")
	if !ok {
		return "", ""
	}
	if kind == "event" || kind == "restart" && strings.HasPrefix(rest, "c:") {
		_, rest, _ = strings.Cut(rest, ":")
	}
	if kind == "lease" {
		project, container, _ = strings.Cut(rest, "-")
		return project, container
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 2 {
		return "", ""
	}
	return parts[0], parts[1]
}

// recordAlert 把告警写进活动记录。
// nodeID 不为空时，告警里的容器要确实在这个节点上才关联，节点不能往别的项目写记录。
func (r *Registry) recordAlert(ctx context.Context, node, nodeID string, a *nagiv1.Alert) {
	projectID, target := "", clipText(a.GetProject(), 64)
	if p, c := alertContainer(a.GetKey()); nodeID != "" && c != "" {
		if row, err := r.q.GetContainer(ctx, store.GetContainerParams{ProjectID: p, Name: c}); err == nil && row.NodeID == nodeID {
			projectID, target = p, c
		}
	}
	action := "firing"
	if a.GetStatus() == "resolved" {
		action = "resolved"
	}
	params, _ := json.Marshal(map[string]string{"title": clipText(a.GetTitle(), 120), "key": clipText(a.GetKey(), 200)})
	e := audit.Event{
		Category: audit.Alert, Action: action, ActorType: audit.ActorNode, ActorID: nodeID, ActorName: clipText(node, 64),
		Via: audit.ViaNode, ProjectID: projectID, TargetName: target, Params: string(params),
	}
	if target != "" && projectID != "" {
		e.TargetType, e.TargetID = "container", target
	}
	if nodeID != "" {
		container := ""
		if e.TargetType == "container" {
			container = target
		}
		r.alerts.record(nodeID, node, projectID, container, a)
		r.Changes.Bump()
	}
	if nodeID == "" {
		// 面板自己发出的告警（节点离线等）：操作者是面板，对象是告警里的节点。
		e.ActorType, e.ActorName, e.Via = audit.ActorPanel, "", audit.ViaSystem
		if e.TargetType == "" && node != "" {
			e.TargetType, e.TargetName = "node", clipText(node, 64)
		}
	}
	r.Audit.Record(ctx, e)
}

func (p *panelService) RelayAlert(ctx context.Context, req *nagiv1.RelayAlertRequest) (*nagiv1.RelayAlertResponse, error) {
	if p.conn.Pending() {
		return nil, status.Error(codes.PermissionDenied, "节点尚未批准")
	}
	if req.GetAlert() == nil {
		return nil, status.Error(codes.InvalidArgument, "缺少告警")
	}
	// 超限只拒绝，不算越权：渠道持续发不出去时，正常节点每 30 秒补发一次队列，也会超限。
	if !p.r.allowRelay(p.conn.NodeID) {
		return nil, status.Error(codes.ResourceExhausted, "代发的告警过多，请稍后重试")
	}
	a := req.GetAlert()
	// 节点名由面板填（节点不能冒充别的节点）；节点给的文字限制长度、去掉控制字符，告警按纯文本发送。
	if node, err := p.r.q.GetNode(ctx, p.conn.NodeID); err == nil && node.Name != "" {
		a.Node = node.Name
	}
	a.Title, a.Message, a.Project = clipText(a.GetTitle(), 120), clipText(a.GetMessage(), 2000), clipText(a.GetProject(), 64)
	if err := p.r.SendAlert(ctx, a, req.GetChannelIds()); err != nil {
		return nil, err
	}
	return &nagiv1.RelayAlertResponse{}, nil
}

// RunOfflineAlerts 检查节点失联：节点离线超过阈值时发告警，重新连上时发恢复通知。
// 失联只能由面板判断，节点自己发不出来。
func (r *Registry) RunOfflineAlerts(ctx context.Context) {
	start := time.Now()
	type offline struct {
		since    time.Time // 失联开始（最后在线）
		notified time.Time
		name     string
		back     time.Time // 重新连上的时间，保持 recover_seconds 才算恢复
	}
	firing := map[string]*offline{}
	if states, err := r.AlertStates(ctx, "", false); err == nil {
		for _, a := range states {
			if id, ok := strings.CutPrefix(a.Alert.Key, "offline:"); ok && a.Alert.Source == "panel" {
				firing[id] = &offline{since: a.Alert.GetSince().AsTime(), notified: a.Alert.Time.AsTime(), name: a.Alert.Node}
			}
		}
	}
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		list, err := r.q.ListNodes(ctx)
		if err != nil {
			continue
		}
		policy, err := r.AlertPolicy(ctx)
		if err != nil {
			continue
		}
		lang := alert.Language(policy.GetLanguage())
		now := time.Now()
		seen := map[string]bool{}
		for _, n := range list {
			seen[n.ID] = true
			name := n.Name
			if name == "" {
				name = n.ID
			}
			eff, err := r.NodeAlertEffective(ctx, n.ID)
			if err != nil {
				continue
			}
			rule := alert.Rule(eff.GetRules(), alert.RuleOffline)
			st := firing[n.ID]
			key := "offline:" + n.ID
			base := func(status string) *nagiv1.Alert {
				th := rule.GetThreshold()
				return &nagiv1.Alert{Key: key, Status: status, Node: name, Time: timestamppb.New(now), Rule: alert.RuleOffline, Language: lang, Threshold: &th}
			}
			if r.Online(n.ID) {
				if st == nil {
					continue
				}
				// 重新连上并保持 recover_seconds 才算恢复：节点反复断连时不来回发失联、恢复。
				if st.back.IsZero() {
					st.back = now
				}
				hold := time.Duration(rule.GetRecoverSeconds()) * time.Second
				if now.Sub(st.back) < hold {
					continue
				}
				delete(firing, n.ID)
				a := base("resolved")
				a.DurationSeconds, a.RecoverSeconds = uint32(st.back.Sub(st.since)/time.Second), uint32(now.Sub(st.back)/time.Second)
				a.Title = "节点已重新连上面板"
				r.sendLogged(ctx, a)
				continue
			}
			if st != nil {
				st.back = time.Time{}
			}
			if !alert.On(rule) {
				if st != nil {
					if _, err := r.trackPanelAlert(ctx, &nagiv1.Alert{Key: key, Status: "ended", EndReason: "rule_disabled", Node: name}); err != nil {
						r.log.Warn("保存告警快照失败", "err", err)
					}
				}
				delete(firing, n.ID)
				continue
			}
			// 面板刚启动时节点需要时间重连，离线时间从面板启动开始算。
			since := time.Unix(n.LastSeen, 0)
			if since.Before(start) {
				since = start
			}
			down := now.Sub(since)
			if down < time.Duration(rule.GetThreshold())*time.Second {
				continue
			}
			a := base("firing")
			a.DurationSeconds = uint32(down / time.Second)
			a.Message = lastSeen(lang, time.Unix(n.LastSeen, 0))
			a.Title = fmt.Sprintf("节点失联已 %s（阈值 %d 秒）", alert.Duration(down, false), int(rule.GetThreshold()))
			every := time.Duration(rule.GetRepeatMinutes()) * time.Minute
			if st != nil && (every <= 0 || now.Sub(st.notified) < every) {
				a.Time = timestamppb.New(st.notified)
				if _, err := r.trackPanelAlert(ctx, a); err != nil {
					r.log.Warn("保存告警快照失败", "err", err)
				}
				continue
			}
			if st != nil {
				a.Reminder = true
			} else {
				st = &offline{since: since, name: name}
				firing[n.ID] = st
			}
			st.notified = now
			r.sendLogged(ctx, a)
		}
		names := map[string]string{}
		for _, n := range list {
			names[n.ID] = n.Name
			if names[n.ID] == "" {
				names[n.ID] = n.ID
			}
		}
		r.CheckOfflineBurst(ctx, now, names)
		// 已被移除的节点不再跟踪。
		for id := range firing {
			if !seen[id] {
				if _, err := r.trackPanelAlert(ctx, &nagiv1.Alert{Key: "offline:" + id, Status: "ended", EndReason: "object_removed"}); err != nil {
					r.log.Warn("保存告警快照失败", "err", err)
				}
				delete(firing, id)
			}
		}
	}
}

func lastSeen(lang string, t time.Time) string {
	if lang == "en" {
		return "Last seen: " + t.Local().Format("2006-01-02 15:04:05")
	}
	return "最后在线：" + t.Local().Format("2006-01-02 15:04:05")
}

func (r *Registry) sendLogged(ctx context.Context, a *nagiv1.Alert) {
	if a.Status == "" {
		a.Status = "firing"
	}
	send, err := r.trackPanelAlert(ctx, a)
	if err != nil {
		r.log.Warn("保存告警快照失败", "err", err)
	}
	r.log.Info("告警", "status", a.GetStatus(), "title", a.GetTitle(), "node", a.GetNode())
	r.recordAlert(ctx, a.GetNode(), "", a)
	if !send && err == nil || !r.NoticeOn(ctx, a.GetKey()) {
		return
	}
	if err := r.SendAlert(ctx, a, nil); err != nil {
		r.log.Warn("发送告警失败", "err", err)
	}
}

// clipText 去掉控制字符（保留换行），超过 n 个字时截断。
func clipText(s string, n int) string {
	out := make([]rune, 0, min(len(s), n))
	for _, r := range s {
		if len(out) >= n {
			out = append(out, '…')
			break
		}
		if r == '\n' || !unicode.IsControl(r) {
			out = append(out, r)
		}
	}
	return string(out)
}

// SendPanelAlert 发送面板自己的告警（例如备用面板连不上主面板），记日志，失败只记日志。
func (r *Registry) SendPanelAlert(ctx context.Context, a *nagiv1.Alert) {
	r.sendLogged(ctx, a)
}

// NodeAlertRules 返回节点的告警规则，没有设置时为 nil（全用默认值）。
func NodeAlertRules(n store.Node) *nagiv1.AlertRules {
	if len(n.AlertRules) == 0 {
		return nil
	}
	rules := &nagiv1.AlertRules{}
	if proto.Unmarshal(n.AlertRules, rules) != nil {
		return nil
	}
	return rules
}

// SetNodeAlertRules 是旧版本界面和 MCP 的接口：把旧格式的节点规则换成节点的覆盖（只留和全局生效值不一样的字段），
// 节点在线时立即下发。
func (r *Registry) SetNodeAlertRules(ctx context.Context, nodeID string, rules *nagiv1.AlertRules) error {
	if err := alert.CheckRules(rules); err != nil {
		return err
	}
	if _, err := r.q.GetNode(ctx, nodeID); err != nil {
		return i18n.New("节点不存在")
	}
	policy, err := r.AlertPolicy(ctx)
	if err != nil {
		return err
	}
	layer := DiffRules(alert.Merge(policy.GetRules()), alert.FromLegacy(rules, alert.NodeRules), alert.NodeRules)
	// 旧格式里没有 v0.38.0 新增的规则：节点上已有的这部分覆盖照留。
	added, err := r.alertRules038(ctx, settingNodeOverrides038)
	if err != nil {
		return err
	}
	return r.ReplaceAlertOverride(ctx, &nagiv1.AlertOverride{Scope: "node", NodeId: nodeID, Rules: withRules038(layer, added[nodeID])})
}

// NodeAlertLegacy 返回节点生效的规则，换成旧格式（节点列表、MCP 显示用）。全局设置 policy 由调用方读好
// （节点列表只读、只解析一次），不改它。
func (r *Registry) NodeAlertLegacy(ctx context.Context, policy *nagiv1.AlertPolicy, nodeID string) *nagiv1.AlertRules {
	node, err := r.alertOverride(ctx, store.AlertOverride{Scope: "node", NodeID: nodeID})
	if err != nil {
		return nil
	}
	return alert.Legacy(alert.Effective(policy, true, node))
}

// MigrateAlertRules 把旧版本的全局告警规则搬到各个节点上（节点的规则），返回其中容器的规则，
// 由调用方写进各个项目；搬完以后去掉全局规则。没有全局规则时返回 nil。只在主面板上运行一次。
func (r *Registry) MigrateAlertRules(ctx context.Context, setProjects func(*nagiv1.AlertRules) error) error {
	if r.ReadOnly || r.AlertConfigLost(ctx) {
		return nil
	}
	cfg, err := r.AlertConfig(ctx)
	if err != nil || cfg.GetRules() == nil {
		return err
	}
	if node := alert.NodePart(cfg.GetRules()); !alert.IsEmpty(node) {
		b, err := proto.Marshal(node)
		if err != nil {
			return err
		}
		list, err := r.q.ListNodes(ctx)
		if err != nil {
			return err
		}
		for _, n := range list {
			if len(n.AlertRules) == 0 {
				if err := r.q.SetNodeAlertRules(ctx, store.SetNodeAlertRulesParams{AlertRules: b, ID: n.ID}); err != nil {
					return err
				}
			}
		}
	}
	if c := alert.ContainerPart(cfg.GetRules()); !alert.IsEmpty(c) {
		if err := setProjects(c); err != nil {
			return err
		}
	}
	cfg.Rules = nil
	r.log.Info("已把全局告警规则搬到各个节点和项目上")
	return r.SetAlertConfig(ctx, cfg)
}

// PanelAlert 发一条面板自己的告警（安全事件等）：记进审计日志，发往告警渠道。
func (r *Registry) PanelAlert(ctx context.Context, a *nagiv1.Alert) {
	if a.GetTime() == nil {
		a.Time = timestamppb.Now()
	}
	if a.GetStatus() == "" {
		a.Status = "firing"
	}
	r.sendLogged(ctx, a)
}
