// Package server 是面板：Web UI、Connect 接口、节点控制连接都在同一个面板端口上。
package server

import (
	"context"
	crand "crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/SIPC/nagi/internal/pkg/db"
	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/SIPC/nagi/internal/pkg/logstore"
	"github.com/SIPC/nagi/internal/pkg/mesh"
	"github.com/SIPC/nagi/internal/pkg/tlsutil"
	"github.com/SIPC/nagi/internal/pkg/tunnel"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/api"
	"github.com/SIPC/nagi/internal/server/audit"
	"github.com/SIPC/nagi/internal/server/auth"
	"github.com/SIPC/nagi/internal/server/mcp"
	"github.com/SIPC/nagi/internal/server/nodes"
	"github.com/SIPC/nagi/internal/server/oauth"
	"github.com/SIPC/nagi/internal/server/projects"
	"github.com/SIPC/nagi/internal/server/sealer"
	"github.com/SIPC/nagi/internal/server/standby"
	"github.com/SIPC/nagi/internal/server/store"
	"github.com/SIPC/nagi/web"
)

// Config 是面板的配置。
type Config struct {
	// DataDir 是面板的数据目录。
	DataDir string
	// Port 是面板端口；为 0 时首次启动随机选一个并记住。
	Port   int
	Logger *slog.Logger
	// Version 是面板（也是它提供给节点的 nagi）的版本。
	Version string
	// SelfTLS：本机没有 Caddy（--no-agent 或 --no-proxy），绑定域名时由面板自己申请证书、监听 80/443。
	SelfTLS bool
	// NewMasterKey：用户确认主密钥丢了（--new-master-key）。见 checkMasterKey。
	NewMasterKey bool
	// StandbyCode：作为备用面板启动时主面板生成的配对码（只在第一次启动、数据目录为空时用）。
	StandbyCode string
	// DevAppKeys：安卓 App 的开发模式（--dev-app-keys），接受软件密钥和模拟器的证明（见 docs/android.md#工程）。
	DevAppKeys bool
	// Logs 是本机库，不是从其他节点接收的近期副本；由启动入口管理，主备切换时不替换。
	Logs      *logstore.Store
	LogConfig logstore.Config
}

const (
	settingPort    = "port"
	enrollTokenTTL = time.Hour
)

// Server 是面板。New 之后端口已经监听，可以先取 Addr、Fingerprint 再调用 Run。
type Server struct {
	cfg Config
	// mesh 是面板的 mesh，启动失败时为 nil。
	mesh      *mesh.Mesh
	panelMesh panelMeshState
	log       *slog.Logger
	db        *sql.DB
	q         *store.Queries
	ca        *tlsutil.CA
	cert      tls.Certificate

	fingerprint   string
	port          int
	publicAddress string
	listener      net.Listener

	auth  *auth.Service
	audit *audit.Log
	// auditReplica 是备用面板从主面板同步来的审计库（界面上看的是它），主面板上为 nil。
	auditReplica *audit.Log
	// movedAudit lists audit databases renamed into the log directory this start, verified in the background.
	movedAudit       []string
	auditHistoryHead int64
	recordings       *audit.Recordings
	nodes            *nodes.Registry
	projects         *projects.Service
	sealer           *sealer.Sealer
	domainCh         chan string

	// 主备面板（见 docs/standby.md）：本面板是主面板时 primary 给备用面板发数据；是备用面板时 standby 不为空。
	primary *standby.Primary
	standby *standby.Client
	role    role
}

// openAudit 打开审计日志（见 docs/audit.md#存储与保留）。审计记录在本机日志目录的 audit/audit.db 里（auditDir），
// 不在面板业务库旁边：备用面板同步主库时不用带上它。
//   - 主面板：audit.db 既写也读。备用面板刚提升上来时，把它做备用面板时自己的记录（audit-standby.db）并进来。
//   - 备用面板：audit.db 是从主面板增量同步来的（auditReplica，界面上看的是它），自己的记录（登录等）写进
//     audit-standby.db。原来是主面板、刚降为备用的，audit.db 里有新主面板没有的记录，归档为 audit-term<任期>.db。
//
// 旧版本放在面板目录里的审计库先逐个核验后搬过来；没搬成的继续在原处使用（auditPath）。
func (s *Server) openAudit(ctx context.Context, isStandby bool) error {
	dir := s.auditDir()
	alog := s.log.With("component", "audit")
	if err := s.relocateAudit(ctx, dir); err != nil {
		return err
	}
	main := s.auditPath("audit.db")
	l, err := audit.Open(ctx, main, alog)
	if err != nil {
		return fmt.Errorf("打开审计库: %w", err)
	}
	if !isStandby {
		_ = l.SetMeta(ctx, "role", "primary")
		// 升级前留下的墓碑没有清理记录，写 legacy 的（见 docs/audit.md#防篡改），只做一次。
		if err := l.CoverLegacyTombstones(ctx); err != nil {
			s.log.Warn("为已有的墓碑写清理记录失败", "err", err)
		}
		if n, err := l.MigrateActivity(ctx, s.db); err != nil {
			s.log.Warn("迁移活动记录失败", "err", err)
		} else if n > 0 {
			s.log.Info("活动记录已迁移到审计库", "count", n)
		}
		local := s.auditPath("audit-standby.db")
		if _, err := os.Stat(local); err == nil {
			if n, err := l.ImportFrom(ctx, local); err == nil {
				_ = os.Rename(local, filepath.Join(filepath.Dir(local), fmt.Sprintf("audit-standby-%d.imported.db", time.Now().Unix())))
				s.log.Info("已并入做备用面板时的审计记录", "count", n)
			}
		}
		s.audit = l
		return nil
	}
	if l.Meta(ctx, "role") == "primary" {
		term, _ := s.q.GetSetting(ctx, standby.SettingSeenTerm)
		l.Close()
		archive := filepath.Join(filepath.Dir(main), fmt.Sprintf("audit-term%s-%d.db", term, time.Now().Unix()))
		for _, suffix := range []string{"", "-wal", "-shm"} {
			_ = os.Rename(main+suffix, archive+suffix)
		}
		s.log.Warn("本面板已降为备用面板，原来的审计库已归档", "path", archive)
		if l, err = audit.Open(ctx, filepath.Join(dir, "audit.db"), alog); err != nil {
			return fmt.Errorf("打开审计库: %w", err)
		}
	}
	// 迁移活动记录只在主面板上做，备用面板的记录全部从主面板同步。
	_ = l.SetMeta(ctx, "activity_migrated", "done")
	s.auditReplica = l
	if s.audit, err = audit.Open(ctx, s.auditPath("audit-standby.db"), alog); err != nil {
		return fmt.Errorf("打开审计库: %w", err)
	}
	return nil
}

// IsStandby 判断本面板是不是备用面板。
func (s *Server) IsStandby() bool { return s.standby != nil }

// auditNodes 返回可以代发本地审计的节点（见 docs/audit.md#节点本地审计）：在线、已批准、认本面板是主面板。
// 被隔离的节点也代发：它的记录正是要留证的。
func (s *Server) auditNodes() []audit.NodeSource {
	var out []audit.NodeSource
	for _, c := range s.nodes.Conns() {
		if c.Agent == nil || !c.Trusted() {
			continue
		}
		agent := c.Agent
		out = append(out, audit.NodeSource{ID: c.NodeID, Name: c.Name(),
			Read: func(ctx context.Context, after int64, limit int) ([][]byte, int64, int64, int64, error) {
				r, err := agent.ReadAuditLog(ctx, &nagiv1.ReadAuditLogRequest{After: after, Limit: int32(limit)})
				if err != nil {
					return nil, 0, 0, 0, err
				}
				return r.GetLines(), r.GetFirst(), r.GetLast(), r.GetStart(), nil
			}})
	}
	return out
}

// checkMasterKey 在主密钥文件不见了、数据库里却有用它加密的数据时拒绝启动：悄悄生成新密钥，
// 这些数据就再也解不开了，而用户多半只是忘了把备份的密钥放回来。
// 用户确认密钥确实丢了（NewMasterKey）时清掉解不开的数据，接着生成新密钥。
func (s *Server) checkMasterKey(ctx context.Context, path string) error {
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	n, err := s.q.CountSealedData(ctx)
	if err != nil || n == 0 {
		return err
	}
	if !s.cfg.NewMasterKey {
		return fmt.Errorf("找不到面板主密钥 %s，但数据库里有用它加密的数据（两步验证、告警配置、项目数据）。"+
			"请把备份的主密钥文件放回这个位置再启动。确实丢了的话，加 --new-master-key 启动：生成新的主密钥，"+
			"关闭两步验证，清掉告警配置（要重新填写，在那之前节点继续按原来的配置发告警）和项目数据（从节点上缓存的配置恢复）", path)
	}
	if err := s.q.ClearTOTPSecrets(ctx); err != nil {
		return err
	}
	if err := nodes.MarkAlertConfigLost(ctx, s.q); err != nil {
		return err
	}
	// 项目数据用旧密钥加密，解不开了；新面板从节点上缓存的配置把项目拼回来（见 docs/panel.md#项目数据）。
	if list, err := s.q.ListProjects(ctx); err == nil {
		for _, p := range list {
			if err := s.q.DeleteProject(ctx, p.ID); err != nil {
				return err
			}
		}
	}
	s.log.Warn("主密钥丢失：已生成新的主密钥，关闭了两步验证，清掉了告警配置和项目数据", "path", path)
	return nil
}

// New 打开数据库、准备证书、监听面板端口。
func New(ctx context.Context, cfg Config) (*Server, error) {
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	d, err := db.OpenMigrated(ctx, filepath.Join(cfg.DataDir, "panel.db"), store.Migrations)
	if err != nil {
		return nil, fmt.Errorf("打开面板数据库: %w", err)
	}
	// 旧版本给 v0.1.0 的节点升级时缓存的 nagi（release/<版本>/），v0.28.0 起不再提供，删掉。
	_ = os.RemoveAll(filepath.Join(cfg.DataDir, "release"))
	s := &Server{cfg: cfg, log: log, db: d, q: store.New(d), domainCh: make(chan string, 1), role: role{ch: make(chan struct{})}}

	s.publicAddress, err = s.setting(ctx, api.SettingPublicAddress, detectAddress)
	if err != nil {
		return nil, err
	}
	// 自带节点的 Caddy 反代面板时带的请求头的值：面板据此才相信 X-Forwarded-For（见 auth.RequestIP）。
	proxySecret, err := s.setting(ctx, nodes.SettingProxySecret, func() string {
		t, _ := auth.RandomToken()
		return t
	})
	if err != nil {
		return nil, err
	}
	auth.SetProxySecret(proxySecret)
	if err := s.listen(ctx); err != nil {
		d.Close()
		return nil, err
	}
	// 第一次以备用面板启动：先向主面板配对，拿到 CA 和主密钥。
	info, err := standby.Load(cfg.DataDir)
	if err != nil {
		d.Close()
		return nil, err
	}
	// 配过对的数据目录（之后可能提升成了主面板）不再配对。
	if info == nil && cfg.StandbyCode != "" && !standby.Paired(cfg.DataDir) {
		host, _ := os.Hostname()
		if err := standby.Pair(ctx, cfg.DataDir, cfg.StandbyCode, host, net.JoinHostPort(s.publicAddress, strconv.Itoa(s.port))); err != nil {
			d.Close()
			return nil, fmt.Errorf("与主面板配对: %w", err)
		}
		if info, err = standby.Load(cfg.DataDir); err != nil {
			d.Close()
			return nil, err
		}
		log.Info("已与主面板配对，本面板是备用面板", "primary", info.PrimaryAddress)
	}
	if err := s.loadPKI(); err != nil {
		d.Close()
		return nil, fmt.Errorf("准备证书: %w", err)
	}
	keyPath := filepath.Join(cfg.DataDir, "pki", "master.key")
	if err := s.checkMasterKey(ctx, keyPath); err != nil {
		d.Close()
		return nil, err
	}
	s.sealer, err = sealer.Load(keyPath)
	if err != nil {
		d.Close()
		return nil, fmt.Errorf("读取面板主密钥: %w", err)
	}
	if err := s.openAudit(ctx, info != nil); err != nil {
		d.Close()
		return nil, err
	}
	if s.auditHistoryHead, err = s.audit.HistoryHead(ctx); err != nil {
		d.Close()
		return nil, fmt.Errorf("读取面板旧审计迁移边界: %w", err)
	}
	s.audit.Capture = func(e audit.Event) {
		s.cfg.Logs.Report(audit.JournalEvent(e))
	}
	for _, l := range []*audit.Log{s.audit, s.auditReplica} {
		if l != nil {
			if err := l.UseBudget(ctx, cfg.Logs, l == s.auditReplica); err != nil {
				log.Error("无法把旧面板审计接入统一本机容量", "err", err)
			}
		}
	}
	// Former panel terms remain evidence until explicitly migrated. Account for
	// them too, but never silently unlink an unimported audit chain to make space.
	archives, err := s.auditGlob("audit-*.db")
	if err != nil {
		return nil, err
	}
	for _, path := range archives {
		if s.auditReplica != nil && path == s.auditPath("audit-standby.db") {
			continue
		}
		if err := cfg.Logs.RegisterArchive(ctx, logstore.Archive{Name: path, Priority: 4,
			Size: func() (int64, error) { return logstore.FileBytes(path) },
			Trim: func(context.Context) (bool, error) { return false, nil },
		}); err != nil {
			log.Error("无法把旧任期审计接入统一本机容量", "path", path, "err", err)
		}
	}
	s.recordings = &audit.Recordings{Dir: filepath.Join(cfg.DataDir, "audit", "recordings"), Sealer: s.sealer}
	if cfg.Logs != nil {
		s.recordings.FlushInterval = time.Duration(cfg.LogConfig.RecordingFlushSeconds) * time.Second
		if err := s.recordings.UseDatabase(ctx, filepath.Join(cfg.Logs.Directory(), "panel-recordings.db"), cfg.Logs); err != nil {
			log.Error("无法打开本机旧录制迁移库，保留旧文件", "err", err)
		}
	}
	if err := s.recordings.UseBudget(ctx, cfg.Logs); err != nil {
		log.Error("无法把终端录制接入统一本机容量", "err", err)
	}
	s.auth = auth.New(s.q, s.sealer)
	s.auth.SetAudit(s.audit)
	if cfg.DevAppKeys {
		s.auth.SetDevAppKeys(true)
		log.Warn("安卓 App 开发模式已打开（--dev-app-keys）：手机可以用软件密钥和模拟器添加，不要在正式环境使用")
	}
	if info != nil {
		s.standby = &standby.Client{Info: info, DataDir: cfg.DataDir, DB: d, Log: log.With("component", "standby")}
	} else {
		s.primary = &standby.Primary{Q: s.q, DataDir: cfg.DataDir, CA: s.ca, Log: log.With("component", "standby")}
	}
	s.nodes = nodes.NewRegistry(s.q, log, s.sealer, s.ca)
	s.nodes.Audit = s.audit
	s.nodes.AlertLogs = cfg.Logs
	s.nodes.AlertPrimary = s.alertPrimary
	if s.standby != nil {
		s.standby.OnApply = func() { s.nodes.ReloadIsolation(context.Background()) }
		// 备用面板用同步来的 PSK 根密钥，不自己生成；主面板由 RunMeshPSK 加载和轮换。
		s.nodes.ReloadIsolation(context.Background())
	}
	s.nodes.OnIsolate = func(context.Context) { s.projects.RefreshLinks() }
	// 会话被盗用这类安全告警由面板发出（备用面板不发告警）。
	if s.standby == nil {
		s.auth.Alert = func(ctx context.Context, key, title, message string) {
			s.nodes.PanelAlert(ctx, &nagiv1.Alert{Key: key, Title: title, Message: message})
		}
	}
	s.auth.NoticeEnabled = func(ctx context.Context, notice string) bool {
		p, err := s.nodes.AlertPolicy(ctx)
		v, off := p.GetNotifications()[notice]
		return err != nil || !off || v
	}
	s.nodes.SetWitnessDir(filepath.Join(cfg.DataDir, "witness"))
	s.projects = &projects.Service{Q: s.q, Sealer: s.sealer, Nodes: s.nodes, Log: log, Fingerprint: s.Fingerprint,
		ReservedDomain: func(d string) bool {
			v, err := s.q.GetSetting(context.Background(), api.SettingDomain)
			return err == nil && v != "" && v == d
		}}
	s.nodes.Behind = s.behind
	s.nodes.Self = s.fingerprint
	if s.standby != nil {
		// 备用面板只查询、接收本机近期副本，不补推配置、不下发告警配置。
		s.nodes.ReadOnly = true
	} else {
		// 主备信息只由主面板告诉节点：备用面板不发，节点不会因为它改认主面板。
		s.nodes.Cluster = func(ctx context.Context) *nagiv1.PanelCluster {
			addr := s.publicAddress
			if v, err := s.q.GetSetting(ctx, api.SettingPublicAddress); err == nil && v != "" {
				addr = v
			}
			return standby.Cluster(ctx, s.q, net.JoinHostPort(addr, strconv.Itoa(s.port)))
		}
		if err := standby.Init(ctx, s.q, s.fingerprint); err != nil {
			d.Close()
			return nil, err
		}
		// 记下本面板（主面板）现在的地址，随同步传给备用面板。
		if err := s.q.SetSetting(ctx, store.SetSettingParams{Key: standby.SettingPrimaryAddress, Value: s.hostPort(ctx)}); err != nil {
			d.Close()
			return nil, err
		}
		s.nodes.OnReport = s.projects.Sync
	}
	// Every panel owns a persistent mesh identity, including a read-only standby.
	// Node control connections authenticate each identity independently; log bodies
	// and acknowledgements never travel over those control connections.
	if m, err := s.startMesh(); err != nil {
		log.Warn("mesh 启动失败，依赖 mesh 的功能不可用", "err", err)
	} else {
		s.mesh = m
		s.nodes.SetMesh(m, "面板 "+s.publicAddress)
		s.nodes.AuthorizeLogPanel = s.authorizeLogPanel
	}
	return s, nil
}

// RelayBytes 返回面板替节点中转的累计字节数（收、发），面板自带的节点把它记进监控（见 docs/monitoring.md）。
func (s *Server) RelayBytes() (rx, tx uint64) {
	if s.mesh == nil {
		return 0, 0
	}
	return s.mesh.RelayBytes()
}

// startMesh 启动面板的 mesh：UDP 用和面板端口相同的号码，同时替节点中转。
func (s *Server) startMesh() (*mesh.Mesh, error) {
	path := filepath.Join(s.cfg.DataDir, "pki", "mesh.key")
	var priv mesh.Key
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if _, err := crand.Read(priv[:]); err != nil {
			return nil, err
		}
		// WireGuard 私钥的标准钳位处理
		priv[0] &= 248
		priv[31] = (priv[31] & 127) | 64
		if err := os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(priv[:])), 0o600); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
		if err != nil || len(raw) != len(priv) {
			return nil, errors.New("mesh 私钥文件损坏")
		}
		copy(priv[:], raw)
	}
	m, err := mesh.New(mesh.Config{PrivateKey: priv, Port: uint16(s.port), Relay: true, ExtraPorts: mesh.DefaultExtraPorts, Logger: s.log.With("component", "mesh")})
	if err != nil {
		return nil, err
	}
	s.log.Info("mesh 已启动", "address", m.Addr(), "udp_port", m.Port())
	return m, nil
}

// Port 返回面板端口。
func (s *Server) Port() int { return s.port }

// LocalAddr 返回本机访问面板的地址，供内嵌的 agent 使用。
func (s *Server) LocalAddr() string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(s.port)) }

// URL 返回面板的对外访问地址。
func (s *Server) URL() string {
	if d, err := s.q.GetSetting(context.Background(), api.SettingDomain); err == nil && d != "" {
		return "https://" + d
	}
	addr := s.publicAddress
	if v, err := s.q.GetSetting(context.Background(), api.SettingPublicAddress); err == nil && v != "" {
		addr = v
	}
	return "https://" + net.JoinHostPort(addr, strconv.Itoa(s.port))
}

// Fingerprint 返回面板公钥指纹。
func (s *Server) Fingerprint() string { return s.fingerprint }

// CreateEnrollToken 生成一个一次性的节点加入令牌，1 小时内有效。
func (s *Server) CreateEnrollToken(ctx context.Context) (string, error) {
	token, err := auth.RandomToken()
	if err != nil {
		return "", err
	}
	now := time.Now()
	err = s.q.CreateEnrollToken(ctx, store.CreateEnrollTokenParams{
		TokenHash: auth.HashToken(token), CreatedAt: now.Unix(), ExpiresAt: now.Add(enrollTokenTTL).Unix(),
	})
	return token, err
}

// Run 提供服务，直到 ctx 取消。
// mountPublicRoutes 挂上不需要登录的备用面板接口，并让节点安装脚本（GET /install.sh，在 api 包里挂）和这几个地址
// 在请求方法不对时返回 404，不落到前端页面（开了安全入口时，前端页面会暴露这是面板）。pair 为 nil 时是备用面板，不接受配对。
func mountPublicRoutes(mux *http.ServeMux, pair, status http.Handler) {
	if pair != nil {
		mux.Handle("POST /api/standby/pair", pair)
	}
	mux.Handle("/api/standby/pair", http.NotFoundHandler())
	mux.Handle("GET /api/standby/status", status)
	mux.Handle("/api/standby/status", http.NotFoundHandler())
	mux.Handle("/install.sh", http.NotFoundHandler())
}

func (s *Server) Run(ctx context.Context) error {
	defer s.db.Close()
	defer s.recordings.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if s.cfg.Logs != nil {
		copies, err := s.cfg.Logs.OpenCopies(ctx, s.cfg.LogConfig)
		if err != nil {
			s.log.Error("无法打开面板近期副本，不返回日志持久确认", "err", err)
		} else {
			s.nodes.LogCopies = copies
			c := s.cfg.LogConfig
			if c.CopyReceiveSharePercent == 0 {
				d := logstore.DefaultConfig()
				c.CopyReceiveSharePercent, c.CopyYieldPressurePercent = d.CopyReceiveSharePercent, d.CopyYieldPressurePercent
			}
			s.nodes.CopyIntake = nodes.NewCopyIntake(c.CopyReceiveSharePercent, c.CopyYieldPressurePercent, s.cfg.Logs.Directory())
			defer copies.Close()
			if s.mesh != nil {
				logCtx, stopLogs := context.WithCancel(ctx)
				logDone := make(chan struct{})
				go func() { defer close(logDone); s.panelLogsLoop(logCtx) }()
				defer func() { stopLogs(); <-logDone }()
			}
			expiryCtx, stopExpiry := context.WithCancel(ctx)
			expiryDone := make(chan struct{})
			go func() {
				defer close(expiryDone)
				t := time.NewTicker(time.Minute)
				defer t.Stop()
				for {
					if err := copies.Expire(expiryCtx); err != nil && expiryCtx.Err() == nil {
						s.log.Error("清理面板近期副本失败", "err", err)
					}
					select {
					case <-expiryCtx.Done():
						return
					case <-t.C:
					}
				}
			}()
			defer func() { stopExpiry(); <-expiryDone }()
		}
	}
	if s.cfg.Logs != nil {
		historyCtx, stopHistory := context.WithCancel(ctx)
		historyDone := make(chan struct{})
		go func() {
			defer close(historyDone)
			if s.standby == nil {
				if err := s.recordings.ImportLegacy(historyCtx); err != nil && historyCtx.Err() == nil {
					s.log.Error("旧录制正文迁移未完成，保留原件和已提交位置", "err", err)
				} else if err == nil {
					// Delete only originals whose import completed and still match the database.
					if err := s.recordings.CleanupLegacy(historyCtx, s.cfg.Logs); err != nil && historyCtx.Err() == nil {
						s.log.Error("旧录制原件清理未完成，未核验通过的已保留，重启后重试", "err", err)
					}
				}
			}
			if err := s.audit.MigrateHistory(historyCtx, s.cfg.Logs, s.auditHistoryHead); err != nil && historyCtx.Err() == nil {
				s.log.Error("面板旧审计迁移未完成，保留原库和已提交位置", "err", err)
			}
			// Only closed former-role archives, never the actively replicated
			// primary chain. One broken file must not hide the other archives.
			for _, pattern := range []string{"audit-term*.db", "audit-standby-*.imported.db", "audit-rollback-*.db"} {
				paths, err := s.auditGlob(pattern)
				if err != nil {
					s.log.Error("查找旧角色审计归档失败", "err", err)
					continue
				}
				for _, path := range paths {
					if historyCtx.Err() != nil {
						return
					}
					if err := audit.ImportArchive(historyCtx, path, s.cfg.Logs); err != nil && historyCtx.Err() == nil {
						s.log.Error("旧角色审计归档迁移未完成，保留原库和已提交位置", "path", path, "err", err)
					}
				}
			}
		}()
		defer func() { stopHistory(); <-historyDone }()
	}
	if s.standby != nil {
		go s.standby.Run(ctx)
		alertCtx, stopAlerts := context.WithCancel(ctx)
		alertsDone := make(chan struct{})
		go func() { defer close(alertsDone); s.nodes.RunAlertReplica(alertCtx) }()
		defer func() { stopAlerts(); <-alertsDone }()
		go s.standby.RunAudit(ctx, s.auditReplica, s.recordings)
		go s.watchPrimary(ctx)
	} else if err := s.printSetupLink(ctx); err != nil {
		return err
	}
	go s.verifyMovedAudit(ctx)
	go s.auth.CleanupLoop(ctx)
	// 证明证书的吊销列表（见 docs/android.md#吊销列表）：每天取一次、复查已添加的手机。备用面板只读，不复查。
	if s.standby == nil {
		go s.auth.RevocationLoop(ctx, s.cfg.DataDir, s.log.With("component", "attestation"), nil)
	}

	mux := http.NewServeMux()
	oauthServer := oauth.New(s.q, s.log)
	a := &api.API{Q: s.q, Audit: s.audit, Auth: s.auth, Nodes: s.nodes, Projects: s.projects, CA: s.ca, Sealer: s.sealer, Log: s.log, OAuth: oauthServer, Panel: &api.PanelInfo{
		Q:           s.q,
		DataDir:     s.cfg.DataDir,
		Port:        s.port,
		Fingerprint: s.fingerprint,
		Version:     s.cfg.Version,
		OnDomainChange: func(d string) {
			select {
			case s.domainCh <- d:
			default:
			}
		},
		NewEnrollToken: func(ctx context.Context) (string, time.Time, error) {
			token, err := s.CreateEnrollToken(ctx)
			return token, time.Now().Add(enrollTokenTTL), err
		},
		Primary: s.primary,
		Standby: s.standby,
		Promote: s.Promote,
	}}
	a.Logs, a.LogConfig = s.cfg.Logs, s.cfg.LogConfig
	// 旧版本存下的节点名称可能带着现在不允许的字符，按现在的规则整理一次（见 docs/control-plane.md#节点加入流程）。
	// 备用面板只读，名称随主面板同步。
	if s.standby == nil {
		a.NormalizeNodeNames(ctx)
	}
	// 终端和命令的录制（见 docs/audit.md#终端与命令录制）：用主密钥加密，保留 90 天、总量不超过 10 GB。
	s.recordings.Enabled = a.RecordingEnabled
	a.Recordings = s.recordings
	go a.OriginDenialsLoop(ctx)
	a.AuditView = s.auditReplica
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			if err := a.Recordings.Prune(90*24*time.Hour, 10<<30, time.Now()); err != nil {
				s.log.Warn("清理终端录制失败", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	go s.audit.PruneLoop(ctx, a.Retention)
	// 日志外送（见 docs/audit.md#外送）：只有主面板外送，备用面板只同步。
	if s.standby == nil {
		a.Shipper = &audit.Shipper{Log: s.audit, Recordings: a.Recordings, Nodes: s.auditNodes, Logger: s.log.With("component", "audit"),
			OnFailure: func(ctx context.Context, sk audit.SinkConfig, failing bool, msg string) {
				status := "resolved"
				if failing {
					status = "firing"
				}
				s.nodes.PanelAlert(ctx, &nagiv1.Alert{Key: "audit-sink:" + sk.ID, Status: status,
					Title: i18n.Errorf("日志外送到 %s 失败超过 10 分钟", sk.Name).Error(), Message: msg})
			}}
		a.Shipper.Configure(ctx, a.Sinks(ctx))
	}
	a.Mount(mux)
	// MCP 接入（见 docs/mcp.md）：工具在进程内调用上面挂好的接口。
	mcp.Mount(mux, mcp.Options{
		Handler: mux, Auth: s.auth, OAuth: oauthServer, Exec: a.RunCommand, NodeExec: a.RunNodeCommand, Record: a.RecordMCPDenied, Audit: a.RecordMCPCall,
		PanelAlert: a.AlertPanelTool,
		Files:      mcp.FileAccess{Read: a.ReadVolumeFile, Write: a.WriteVolumeFile},
		Direct:     mcp.DirectAccess{Volume: a.VolumeDirectLink, Node: a.NodeDirectLink},
		Version:    s.cfg.Version, Standby: s.standby != nil, Log: s.log,
	})
	var pair http.Handler
	if s.primary != nil {
		pair = http.HandlerFunc(s.primary.HandlePair)
	}
	mountPublicRoutes(mux, pair, http.HandlerFunc(s.handleStatus))
	mux.Handle("/", web.Handler())

	httpLn := newChanListener(s.listener.Addr())
	srv := &http.Server{
		Handler: s.accessLog(securityHeaders(s.auth.EntranceMiddleware(a.OriginCheck(mux)), false)),
		// TLS 指纹（见 docs/panel.md#会话）：握手时按底层连接记下，这里放进请求的 ctx。
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if tc, ok := c.(*tls.Conn); ok {
				return auth.WithFingerprint(ctx, auth.TakeFingerprint(tc))
			}
			return ctx
		},
		TLSConfig:         s.tlsConfig(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelDebug),
	}
	go s.acceptLoop(ctx, httpLn)
	// 主备各自提供 mesh 日志服务；只有主面板迁移规则、发离线告警。
	go s.nodes.ServeMesh(ctx)
	if s.standby == nil {
		// 旧版本的告警规则是全局的，搬到各个节点和项目上（见 docs/monitoring.md#告警）。
		if err := s.nodes.MigrateAlertRules(ctx, func(r *nagiv1.AlertRules) error { return s.projects.MigrateAlertRules(ctx, r) }); err != nil {
			s.log.Warn("搬迁告警规则失败", "err", err)
		}
		// v0.37.1 起规则集中在 设置 → 告警：旧的节点、项目、容器规则换成覆盖，再把容器的生效规则推给节点。
		if err := s.nodes.MigrateAlertPolicy(ctx, s.projects.LegacyAlertRules); err != nil {
			s.log.Warn("迁移告警规则失败", "err", err)
		} else {
			go s.projects.PushAlertRules(ctx, "")
		}
		go s.nodes.RunOfflineAlerts(ctx)
		go s.runPanelAlerts(ctx)
		go s.nodes.RunMeshPSK(ctx)
	}
	domainDone := make(chan struct{})
	go func() {
		s.serveDomain(ctx, s.accessLog(s.auth.EntranceMiddleware(mux)))
		close(domainDone)
	}()
	if m := s.nodes.Mesh(); m != nil {
		defer m.Close()
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(httpLn) }()
	s.log.Info("面板已启动", "url", s.URL(), "fingerprint", s.fingerprint)
	if e := s.auth.Entrance(ctx); e != "" {
		s.log.Info("安全入口已开启，先打开这个地址才能看到登录页", "url", s.URL()+"/"+e)
	}

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.listener.Close()
		return srv.Shutdown(shutdownCtx)
	case <-s.role.ch:
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelShutdown()
		s.listener.Close()
		_ = srv.Shutdown(shutdownCtx)
		cancel()
		// 等面板域名的 80/443 关掉，按新角色启动时才能再监听。
		select {
		case <-domainDone:
		case <-time.After(10 * time.Second):
		}
		return ErrRoleChanged
	case err := <-errc:
		return err
	}
}

// ---- 端口与连接分流 ----

func (s *Server) listen(ctx context.Context) error {
	port := s.cfg.Port
	if port == 0 {
		if v, err := s.q.GetSetting(ctx, settingPort); err == nil {
			port, _ = strconv.Atoi(v)
		}
	}
	if port != 0 {
		ln, err := net.Listen("tcp", ":"+strconv.Itoa(port))
		if err != nil {
			return fmt.Errorf("监听面板端口 %d: %w", port, err)
		}
		s.port, s.listener = port, ln
	} else {
		// 首次启动：面板 TCP 与 mesh UDP 使用同一号码，两者都必须空闲。
		for i := 0; i < 50; i++ {
			p := 20000 + rand.IntN(40000)
			ln, err := net.Listen("tcp", ":"+strconv.Itoa(p))
			if err != nil {
				continue
			}
			udp, err := net.ListenPacket("udp", ":"+strconv.Itoa(p))
			if err != nil {
				ln.Close()
				continue
			}
			udp.Close()
			s.port, s.listener = p, ln
			break
		}
		if s.listener == nil {
			return errors.New("找不到可用的面板端口，请用 --port 指定")
		}
	}
	return s.q.SetSetting(ctx, store.SetSettingParams{Key: settingPort, Value: strconv.Itoa(s.port)})
}

func (s *Server) tlsConfig() *tls.Config {
	browser := &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{s.cert},
		NextProtos:   []string{"h2", "http/1.1"},
	}
	// 节点的控制连接必须出示本面板签发的客户端证书。
	agent := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{s.cert},
		NextProtos:   []string{tunnel.ALPN},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    s.ca.Pool(),
	}
	// 备用面板的同步连接：同样要出示本面板 CA 签发的客户端证书（见 docs/standby.md）。
	standbyCfg := agent.Clone()
	standbyCfg.NextProtos = []string{standby.ALPN, standby.AuditALPN}
	// Separate identity/mesh-packet channel; existing synchronization is unchanged.
	meshCfg := agent.Clone()
	meshCfg.NextProtos = []string{panelMeshALPN}
	// 别的面板询问状态（/api/standby/status）：同样要出示本组 CA 签发的证书，之后按 HTTP/1.1 处理。
	statusCfg := agent.Clone()
	statusCfg.NextProtos = []string{standby.StatusALPN}
	return &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{s.cert},
		NextProtos:   []string{"h2", "http/1.1"},
		// 按客户端声明的 ALPN 选择配置：只向节点和备用面板索要客户端证书，浏览器不会弹出证书选择框。
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			auth.RecordFingerprint(hello)
			for _, p := range hello.SupportedProtos {
				if p == panelMeshALPN {
					return meshCfg, nil
				}
				if p == tunnel.ALPN {
					return agent, nil
				}
				if p == standby.ALPN || p == standby.AuditALPN {
					return standbyCfg, nil
				}
				if p == standby.StatusALPN {
					return statusCfg, nil
				}
			}
			return browser, nil
		},
	}
}

// acceptLoop 接受 TLS 连接，按 ALPN 分流：节点的控制连接交给节点注册表，其余交给 HTTP 服务。
func (s *Server) acceptLoop(ctx context.Context, httpLn *chanListener) {
	cfg := s.tlsConfig()
	handshakes := make(chan struct{}, 256)
	for {
		raw, err := s.listener.Accept()
		if err != nil {
			httpLn.Close()
			return
		}
		// 同时进行的 TLS 握手数有上限，防止大量不发数据的连接占满资源。
		select {
		case handshakes <- struct{}{}:
		default:
			raw.Close()
			continue
		}
		go func() {
			conn, fp, err := handshakeTLS(ctx, raw, cfg)
			<-handshakes
			if err != nil {
				return
			}
			switch conn.ConnectionState().NegotiatedProtocol {
			case panelMeshALPN:
				_ = s.servePanelMesh(ctx, conn, "")
				return
			case tunnel.ALPN:
				s.nodes.Handle(ctx, conn)
				return
			case standby.ALPN:
				if s.primary != nil {
					s.primary.Serve(ctx, conn)
				} else {
					conn.Close()
				}
				return
			case standby.StatusALPN:
				// 同一组的面板询问状态（见 role.go）。
				s.serveGroupStatus(ctx, conn)
				return
			case standby.AuditALPN:
				// 审计日志的增量同步（见 docs/audit.md#备用面板）。
				if s.primary != nil {
					s.primary.ServeAudit(ctx, conn, s.audit, s.recordings)
				} else {
					conn.Close()
				}
				return
			}
			auth.HoldFingerprint(conn, fp)
			if !httpLn.put(conn) {
				auth.TakeFingerprint(conn)
				conn.Close()
			}
		}()
	}
}

// handshakeTLS 做 TLS 握手（最多 10 秒），返回连接和 ClientHello 的指纹。不管成败都从 auth 的指纹表里取走这个连接：
// 握手失败、中途断开的连接不能留在表里（见 auth.fingerprints）。失败时连接已经关掉。
func handshakeTLS(ctx context.Context, raw net.Conn, cfg *tls.Config) (*tls.Conn, string, error) {
	conn := tls.Server(raw, cfg)
	hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := conn.HandshakeContext(hctx)
	cancel()
	fp := auth.TakeFingerprint(raw)
	if err != nil {
		conn.Close()
		return nil, "", err
	}
	return conn, fp, nil
}

// chanListener 是一个由 acceptLoop 喂连接的 net.Listener，供 http.Server 使用。
type chanListener struct {
	addr  net.Addr
	conns chan net.Conn
	done  chan struct{}
}

func newChanListener(addr net.Addr) *chanListener {
	return &chanListener{addr: addr, conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *chanListener) put(c net.Conn) bool {
	select {
	case l.conns <- c:
		return true
	case <-l.done:
		return false
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	select {
	case <-l.done:
	default:
		close(l.done)
	}
	return nil
}

func (l *chanListener) Addr() net.Addr { return l.addr }

// contentSecurityPolicy 只允许加载面板自己的脚本和资源。样式允许内联：终端（xterm）会插入 <style>。
// script-src 的 'wasm-unsafe-eval' 只允许编译 WebAssembly（回放终端录制的 asciinema-player 用它解析终端输出），不允许 eval。
const contentSecurityPolicy = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; font-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; " +
	"form-action 'self'; frame-ancestors 'none'"

// securityHeaders 加上安全相关的响应头。HSTS 只在确定用的是正式证书时加（domainTLS：面板自己申请证书的域名入口；
// 或者请求经本机 Caddy 按域名转发过来），自签证书加了 HSTS，浏览器就不让用户点"继续访问"了。
func securityHeaders(h http.Handler, domainTLS bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
		if domainTLS || viaLocalProxy(r) {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}
		h.ServeHTTP(w, r)
	})
}

// viaLocalProxy 判断请求是不是本机 Caddy 按面板域名转发过来的（来自回环地址、Host 是域名）。
func viaLocalProxy(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		return false
	}
	name := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		name = h
	}
	return name != "" && name != "localhost" && net.ParseIP(name) == nil
}

// ---- 证书 ----

// loadPKI 读取或生成面板 CA 和服务端私钥。服务端证书每次启动重新签发，私钥不变，
// 所以公钥指纹保持不变。
func (s *Server) loadPKI() error {
	dir := filepath.Join(s.cfg.DataDir, "pki")
	caCertPath, caKeyPath := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca.key")
	serverKeyPath := filepath.Join(dir, "server.key")

	caCert, err := tlsutil.ReadCert(caCertPath)
	if errors.Is(err, os.ErrNotExist) {
		ca, err := tlsutil.NewCA("Nagi Panel CA")
		if err != nil {
			return err
		}
		if err := tlsutil.WriteKey(caKeyPath, ca.Key); err != nil {
			return err
		}
		if err := tlsutil.WriteCert(caCertPath, ca.Cert); err != nil {
			return err
		}
		s.ca = ca
	} else if err != nil {
		return err
	} else {
		caKey, err := tlsutil.ReadKey(caKeyPath)
		if err != nil {
			return err
		}
		s.ca = &tlsutil.CA{Cert: caCert, Key: caKey}
	}

	serverKey, err := tlsutil.ReadKey(serverKeyPath)
	if errors.Is(err, os.ErrNotExist) {
		if serverKey, err = tlsutil.GenerateKey(); err != nil {
			return err
		}
		if err := tlsutil.WriteKey(serverKeyPath, serverKey); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}

	hosts := append([]string{"localhost", "127.0.0.1", "::1", s.publicAddress}, localAddresses()...)
	cert, err := s.ca.IssueServer(serverKey, hosts)
	if err != nil {
		return err
	}
	s.cert = tls.Certificate{Certificate: [][]byte{cert.Raw, s.ca.Cert.Raw}, PrivateKey: serverKey, Leaf: cert}
	s.fingerprint = tlsutil.Fingerprint(cert)
	return nil
}

// ---- 设置 ----

// setting 读取设置；不存在时用 def 生成默认值并保存。
func (s *Server) setting(ctx context.Context, key string, def func() string) (string, error) {
	v, err := s.q.GetSetting(ctx, key)
	if err == nil {
		return v, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	v = def()
	return v, s.q.SetSetting(ctx, store.SetSettingParams{Key: key, Value: v})
}

// printSetupLink 在面板尚未初始化时生成一次性初始化令牌（24 小时内有效），并在日志里打印初始化链接。
func (s *Server) printSetupLink(ctx context.Context) error {
	ok, err := s.auth.HasUsers(ctx)
	if err != nil || ok {
		return err
	}
	token, err := auth.RandomToken()
	if err != nil {
		return err
	}
	// 令牌 24 小时内有效（过期后重启面板会生成新的），记在哈希后面。
	value := auth.HashToken(token) + ":" + strconv.FormatInt(time.Now().Add(api.SetupTokenTTL).Unix(), 10)
	if err := s.q.SetSetting(ctx, store.SetSettingParams{Key: api.SettingSetupToken, Value: value}); err != nil {
		return err
	}
	link := s.URL() + "/setup?token=" + token
	s.log.Info("面板尚未初始化，请打开初始化链接设置管理员账号", "url", link)
	fmt.Fprintf(os.Stderr, "\n  面板尚未初始化。请在浏览器中打开下面的链接（24 小时内有效），设置管理员账号：\n\n    %s\n\n  面板使用自签证书，浏览器会提示不安全，确认公钥指纹后继续即可：\n    %s\n\n", link, s.fingerprint)
	return nil
}

// detectAddress 返回本机默认路由出口的 IPv4 地址，作为面板对外地址的默认值。
// 这里的 UDP "连接" 不会真正发出数据包。
func detectAddress() string {
	conn, err := net.Dial("udp4", "8.8.8.8:53")
	if err != nil {
		return "127.0.0.1"
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}

// localAddresses 返回本机所有网卡上的 IP，写进服务端证书，方便用任意 IP 访问。
func localAddresses() []string {
	var out []string
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
			out = append(out, ipnet.IP.String())
		}
	}
	return out
}

// hostPort 返回本面板的对外地址和端口（host:port）。
func (s *Server) hostPort(ctx context.Context) string {
	addr := s.publicAddress
	if v, err := s.q.GetSetting(ctx, api.SettingPublicAddress); err == nil && v != "" {
		addr = v
	}
	return net.JoinHostPort(addr, strconv.Itoa(s.port))
}
