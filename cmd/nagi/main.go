// nagi 是 Nagi 的唯一二进制，用子命令区分角色。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/SIPC/nagi/internal/agent"
	"github.com/SIPC/nagi/internal/agent/auditlog"
	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/SIPC/nagi/internal/pkg/invite"
	"github.com/SIPC/nagi/internal/pkg/logstore"
	"github.com/SIPC/nagi/internal/server"
	"github.com/SIPC/nagi/internal/server/audit"
	"github.com/SIPC/nagi/internal/server/standby"
	"github.com/spf13/cobra"
)

// version 在发布构建时通过 -ldflags "-X main.version=..." 注入。
var version = "dev"

func main() {
	root := &cobra.Command{
		Use:           "nagi",
		Short:         tr("Nagi（凪）：风平浪静的容器部署平台"),
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(serverCmd(), agentCmd(), enrollCmd(), panelCmd(), nodeCmd(), resetCmd(), auditCmd(), versionCmd(), linkProxyCmd())
	root.AddCommand(serviceCmds()...)
	localizeCobra(root)
	err := root.Execute()
	if code := exitCode.Load(); code != 0 {
		os.Exit(int(code)) // 按 nagi stop、nagi restart 的要求退出，见 control.go
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, tr("错误：%s", errText(err)))
		os.Exit(1)
	}
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func serverCmd() *cobra.Command {
	var (
		dataDir     string
		port        int
		noAgent     bool
		noProxy     bool
		newKey      bool
		standbyCode string
		devAppKeys  bool
	)
	cmd := &cobra.Command{
		Use:   "server",
		Short: tr("启动面板（默认同时启动一个内嵌节点）"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			log := slog.New(slog.NewTextHandler(os.Stderr, nil))
			logs, logConfig, err := logstore.OpenLocal(ctx, filepath.Join(dataDir, "logs"))
			if err != nil {
				log.Error("无法打开本机日志，继续运行；新日志未入库，请检查磁盘和日志配置", "err", err)
			} else {
				defer logs.Close()
				log = logs.Logger(log, logConfig)
			}
			standbyCode = standbyCodeFrom(standbyCode, log)

			panelDir := filepath.Join(dataDir, "panel")
			// 内嵌节点：配对来的面板（备用面板，以后提升了也一样）不带；第一个主面板带着，降为备用面板后也照常运行。
			runAgent := !noAgent && standbyCode == "" && !standby.Paired(panelDir)
			if standbyCode != "" && !standby.Paired(panelDir) {
				if _, err := os.Stat(filepath.Join(panelDir, "pki", "ca.pem")); err == nil {
					return i18n.New("这个数据目录已经是一个面板了，备用面板要用一个空的数据目录")
				}
			}
			var gate *agent.StopGate
			if runAgent {
				gate = &agent.StopGate{}
			}
			serveControl(ctx, cancel, gate, log)
			errc := make(chan error, 1)
			agentStarted := false
			for {
				srv, err := server.New(ctx, server.Config{
					DataDir:      panelDir,
					Port:         port,
					Logger:       log.With("component", "panel"),
					Version:      version,
					SelfTLS:      !runAgent || noProxy,
					NewMasterKey: newKey,
					StandbyCode:  standbyCode,
					DevAppKeys:   devAppKeys,
					Logs:         logs,
					LogConfig:    logConfig,
				})
				if err != nil {
					return err
				}
				if runAgent && !agentStarted {
					agentStarted = true
					go func() { errc <- runEmbeddedAgent(ctx, srv, dataDir, noProxy, log, logs, logConfig, gate) }()
				}
				runc := make(chan error, 1)
				go func() { runc <- srv.Run(ctx) }()
				select {
				case err = <-runc:
				case err = <-errc:
				}
				// 主备角色变了（提升为主面板、降为备用面板）：按新角色重新启动面板，内嵌节点不受影响。
				if errors.Is(err, server.ErrRoleChanged) && ctx.Err() == nil {
					log.Info("面板角色已变化，重新启动面板")
					continue
				}
				cancel()
				if errors.Is(err, context.Canceled) {
					return nil
				}
				return err
			}
		},
	}
	cmd.Flags().StringVar(&dataDir, "data-dir", "/var/lib/nagi", tr("数据目录"))
	cmd.Flags().IntVar(&port, "port", 0, tr("面板端口（默认首次启动时随机选择并记住）"))
	cmd.Flags().BoolVar(&noAgent, "no-agent", false, tr("只运行面板，不启动内嵌节点"))
	cmd.Flags().BoolVar(&noProxy, "no-proxy", false, tr("内嵌节点不启动 Caddy（仅用于开发）"))
	cmd.Flags().BoolVar(&newKey, "new-master-key", false, tr("面板主密钥确实丢了时使用：生成新的主密钥，清掉用旧密钥加密的数据"))
	cmd.Flags().StringVar(&standbyCode, "standby", "", tr("作为备用面板启动：主面板生成的配对码（数据目录须为空；建议改用环境变量 %s）", standbyEnv))
	cmd.Flags().BoolVar(&devAppKeys, "dev-app-keys", false, tr("开发模式：安卓 App 可以用软件密钥和模拟器添加（仅用于开发和测试）"))
	return cmd
}

// runEmbeddedAgent 启动面板自带的节点。它和远程节点走完全相同的加入流程和控制连接。
func runEmbeddedAgent(ctx context.Context, srv *server.Server, dataDir string, noProxy bool, log *slog.Logger, logs *logstore.Store, logConfig logstore.Config, gate *agent.StopGate) error {
	agentDir := filepath.Join(dataDir, "agent")
	cfg := agent.Config{
		DataDir:      agentDir,
		Version:      version,
		DisableProxy: noProxy,
		Embedded:     true,
		PanelRelay:   srv.RelayBytes,
		Logger:       log.With("component", "agent"),
		Logs:         logs,
		LogConfig:    logConfig,
		Stop:         gate,
	}
	// 只在第一次启动时自动加入本面板。之后即使本机节点被移交给了别的面板，也不会再自动加回来。
	if !agent.HasPanels(agentDir) {
		token, err := srv.CreateEnrollToken(ctx)
		if err != nil {
			return err
		}
		cfg.Panel, cfg.Fingerprint, cfg.Token = srv.LocalAddr(), srv.Fingerprint(), token
	}
	return agent.Run(ctx, cfg)
}

func agentCmd() *cobra.Command {
	var cfg agent.Config
	cmd := &cobra.Command{
		Use:   "agent",
		Short: tr("启动节点，主动连接面板"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			cfg.Version = version
			cfg.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
			cfg.Token = tokenFromEnv(cfg.Token)
			cfg.Stop = &agent.StopGate{}
			serveControl(ctx, cancel, cfg.Stop, cfg.Logger)
			return agent.Run(ctx, cfg)
		},
	}
	cmd.Flags().StringVar(&cfg.DataDir, "data-dir", "/var/lib/nagi", tr("数据目录"))
	cmd.Flags().StringVar(&cfg.Panel, "server", "", tr("面板地址，例如 203.0.113.10:34567（首次加入时需要）"))
	cmd.Flags().StringVar(&cfg.Fingerprint, "fingerprint", "", tr("面板公钥指纹（首次加入时需要）"))
	cmd.Flags().StringVar(&cfg.Token, "token", "", tr("一次性加入令牌（首次加入时需要；建议改用环境变量 %s）", tokenEnv))
	cmd.Flags().BoolVar(&cfg.DisableProxy, "no-proxy", false, tr("不启动 Caddy（仅用于开发）"))
	cmd.Flags().Uint16Var(&cfg.MeshPort, "mesh-port", 0, tr("mesh 的 UDP 端口（默认首次启动时随机选择并记住）"))
	return cmd
}

func enrollCmd() *cobra.Command {
	var cfg agent.Config
	cmd := &cobra.Command{
		Use:   "enroll",
		Short: tr("用一次性令牌加入面板（安装脚本会调用它）"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := signalContext()
			defer cancel()
			cfg.Token = tokenFromEnv(cfg.Token)
			return agent.Enroll(ctx, cfg)
		},
	}
	cmd.Flags().StringVar(&cfg.DataDir, "data-dir", "/var/lib/nagi", tr("数据目录"))
	cmd.Flags().StringVar(&cfg.Panel, "server", "", tr("面板地址，例如 203.0.113.10:34567"))
	cmd.Flags().StringVar(&cfg.Fingerprint, "fingerprint", "", tr("面板公钥指纹"))
	cmd.Flags().StringVar(&cfg.Token, "token", "", tr("一次性加入令牌（建议改用环境变量 %s）", tokenEnv))
	return cmd
}

// tokenEnv 是传加入令牌的环境变量。进程参数同一台机器上的任何用户都能读到（/proc/<pid>/cmdline），
// 环境变量只有同一用户和 root 能读，所以安装脚本用它把令牌传给 nagi enroll。
const tokenEnv = "NAGI_TOKEN"

// standbyEnv 是传备用面板配对码的环境变量，道理和 tokenEnv 一样：配对码能换到面板的 CA、主密钥和整个数据库，
// 写在进程参数里的话，同一台机器上的其他用户可以读到、抢在面板之前用掉。面板安装脚本用它传配对码。
const standbyEnv = "NAGI_STANDBY"

// standbyCodeFrom 返回备用面板的配对码：给了 --standby 就用它（旧写法，仍然接受，但提示改用环境变量），
// 否则读环境变量 NAGI_STANDBY。读完就清掉环境变量，不传给内嵌节点启动的子进程。
func standbyCodeFrom(flag string, log *slog.Logger) string {
	if flag != "" {
		log.Warn("配对码写在命令参数里，本机其他用户可以看到。建议改用环境变量：" + standbyEnv + "=<配对码> nagi server")
	}
	code := flagOrEnv(flag, standbyEnv)
	os.Unsetenv(standbyEnv)
	return code
}

// tokenFromEnv 返回加入令牌：命令行给了 --token（旧的安装脚本、手动执行）就用它，否则读环境变量 NAGI_TOKEN。
func tokenFromEnv(flag string) string { return flagOrEnv(flag, tokenEnv) }

// flagOrEnv 返回命令行参数的值，没给时读环境变量 env。
func flagOrEnv(flag, env string) string {
	if flag != "" {
		return flag
	}
	return strings.TrimSpace(os.Getenv(env))
}

// linkProxyCmd 是项目内网和项目连接的代理容器里运行的程序，由节点创建，不用手动运行。
func linkProxyCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "link-proxy",
		Short:  tr("项目内网的代理（在代理容器里运行）"),
		Hidden: true,
		RunE: func(*cobra.Command, []string) error {
			return agent.RunLinkProxy()
		},
	}
}

// nodeCmd 是节点本地命令：打开或关闭节点访问（在面板上打开节点的终端、管理节点上的文件）。
// 面板没有接口能改这个开关，所以面板被攻破也打不开。立即生效，不用重启节点。
func nodeCmd() *cobra.Command {
	var dataDir string
	cmd := &cobra.Command{Use: "node", Short: tr("节点本地设置")}
	access := &cobra.Command{
		Use:   "access",
		Short: tr("打开或关闭节点访问（面板自带的节点用 --data-dir <面板数据目录>/agent）"),
	}
	access.PersistentFlags().StringVar(&dataDir, "data-dir", "/var/lib/nagi", tr("节点数据目录"))
	set := func(use, short string, enabled bool, msg string) *cobra.Command {
		return &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.NoArgs,
			RunE: func(*cobra.Command, []string) error {
				if err := agent.SetNodeAccess(dataDir, enabled); err != nil {
					return err
				}
				fmt.Println(msg)
				return nil
			},
		}
	}
	access.AddCommand(
		set("enable", tr("打开节点访问"), true, tr("节点访问已打开")),
		set("disable", tr("关闭节点访问：面板上不能再打开这个节点的终端和文件"), false, tr("节点访问已关闭")),
		&cobra.Command{
			Use:   "status",
			Short: tr("查看节点访问是否打开"),
			Args:  cobra.NoArgs,
			RunE: func(*cobra.Command, []string) error {
				if agent.NodeAccessDisabled(dataDir) {
					say("节点访问已关闭")
				} else {
					say("节点访问已打开")
				}
				return nil
			},
		},
	)
	cmd.AddCommand(access)
	return cmd
}

// panelCmd 是节点本地命令：查看和修改信任的面板列表。用于旧面板已经挂掉、无法再发指令的情况。
// 需要 root（能读写节点数据目录）。运行中的节点会在 10 秒内按新列表调整连接。
func panelCmd() *cobra.Command {
	var dataDir string
	cmd := &cobra.Command{
		Use:   "panel",
		Short: tr("查看和修改节点信任的面板（面板自带的节点用 --data-dir <面板数据目录>/agent）"),
	}
	cmd.PersistentFlags().StringVar(&dataDir, "data-dir", "/var/lib/nagi", tr("节点数据目录"))

	list := &cobra.Command{
		Use:   "list",
		Short: tr("列出信任的面板"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			panels, err := agent.ListPanels(dataDir)
			if err != nil {
				return err
			}
			if len(panels) == 0 {
				say("没有信任任何面板")
			}
			for _, p := range panels {
				fmt.Println(p.Address, p.Fingerprint)
			}
			return nil
		},
	}

	var server, fingerprint, token string
	add := &cobra.Command{
		Use:   tr("add [接入码]"),
		Short: tr("加入一个面板：粘贴新面板生成的接入码，或者用 --server、--fingerprint、--token"),
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				inv, err := invite.Decode(args[0])
				if err != nil {
					return err
				}
				server, fingerprint, token = inv.Address, inv.Fingerprint, inv.Token
			}
			if server == "" || fingerprint == "" || token == "" {
				return i18n.New("需要接入码，或者 --server、--fingerprint 和 --token")
			}
			ctx, cancel := signalContext()
			defer cancel()
			if err := agent.AddPanel(ctx, dataDir, server, fingerprint, token); err != nil {
				return err
			}
			say("已加入面板 %s", server)
			return nil
		},
	}
	add.Flags().StringVar(&server, "server", "", tr("面板地址，例如 203.0.113.10:34567"))
	add.Flags().StringVar(&fingerprint, "fingerprint", "", tr("面板公钥指纹"))
	add.Flags().StringVar(&token, "token", "", tr("加入令牌"))

	var force bool
	remove := &cobra.Command{
		Use:   tr("remove <地址或指纹>"),
		Short: tr("从信任列表移除一个面板"),
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, witnessOf, err := agent.RemovePanel(dataDir, args[0], force)
			if err != nil {
				return err
			}
			say("已移除面板 %s", p.Address)
			if len(witnessOf) > 0 {
				say("注意：移除后这些项目的顶替参与方之间联系不上：%s。在新面板上更换见证人、或者让相关节点都加入新面板之前，所在节点挂了没法顶替。", i18n.List(witnessOf))
			}
			return nil
		},
	}
	remove.Flags().BoolVar(&force, "force", false, tr("允许移除最后一个面板，或者移除后顶替参与方之间联系不上的面板"))

	cmd.AddCommand(list, add, remove)
	return cmd
}

// resetCmd 是面板本地命令：在面板机器上用 root 重置密码、两步验证或安全入口。
func resetCmd() *cobra.Command {
	var dataDir string
	cmd := &cobra.Command{
		Use:   "reset",
		Short: tr("在面板机器上重置登录：密码、两步验证、安全入口、管理员登录地址"),
	}
	cmd.PersistentFlags().StringVar(&dataDir, "data-dir", "/var/lib/nagi", tr("数据目录（和 nagi server 的相同）"))
	panelDir := func() string { return filepath.Join(dataDir, "panel") }

	var user string
	password := &cobra.Command{
		Use:   "password",
		Short: tr("生成一个新的随机密码，并让所有登录失效"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			name, pw, err := server.ResetPassword(cmd.Context(), panelDir(), user)
			if err != nil {
				return err
			}
			say("用户 %s 的新密码：%s", name, pw)
			say("登录后请在设置里修改。")
			return nil
		},
	}
	password.Flags().StringVar(&user, "user", "", tr("用户名（只有一个用户时可以不填）"))

	totp := &cobra.Command{
		Use:   "2fa",
		Short: tr("关闭两步验证"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := server.ResetTOTP(cmd.Context(), panelDir()); err != nil {
				return err
			}
			say("已关闭两步验证。")
			return nil
		},
	}

	entrance := &cobra.Command{
		Use:   "entrance",
		Short: tr("关闭安全入口"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			old, err := server.ResetEntrance(cmd.Context(), panelDir())
			if err != nil {
				return err
			}
			if old == "" {
				say("安全入口本来就没有开启。")
			} else {
				say("已关闭安全入口（原来是 /%s）。", old)
			}
			return nil
		},
	}
	adminNetworks := &cobra.Command{
		Use:   "admin-networks",
		Short: tr("清除管理员登录地址"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			old, err := server.ResetAdminNetworks(cmd.Context(), panelDir())
			if err != nil {
				return err
			}
			if old == "" {
				say("管理员登录地址本来就没有限制。")
			} else {
				say("已清除管理员登录地址（原来是 %s）。", i18n.List(strings.Split(old, "\n")))
			}
			return nil
		},
	}
	cmd.AddCommand(password, totp, entrance, adminNetworks)
	return cmd
}

// auditCmd 是面板本地命令：校验审计日志的哈希链（见 docs/audit.md#防篡改）。
func auditCmd() *cobra.Command {
	var dataDir string
	cmd := &cobra.Command{Use: "audit", Short: tr("审计日志")}
	cmd.PersistentFlags().StringVar(&dataDir, "data-dir", "/var/lib/nagi", tr("数据目录（和 nagi server 的相同）"))
	verify := &cobra.Command{
		Use:   "verify",
		Short: tr("校验审计日志的哈希链（面板审计和节点本地审计）：中间的记录被修改或删除时报错"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			found := false
			// 面板审计：v0.37.1 起在本机日志目录；还没迁移（或迁移未通过核验）的在面板目录。
			path := filepath.Join(dataDir, "logs", "audit", "audit.db")
			if _, err := os.Stat(path); err != nil {
				path = filepath.Join(dataDir, "panel", "audit.db")
			}
			if _, err := os.Stat(path); err == nil {
				found = true
				r, err := audit.VerifyFile(cmd.Context(), path)
				if err != nil {
					return err
				}
				if !r.OK() {
					return i18n.Errorf("面板审计哈希链校验失败：%s（共 %d 条记录）", i18n.Text(lang, r.Reason), r.Records)
				}
				say("面板审计哈希链完好：共 %d 条记录，最新一条 %d，哈希 %s", r.Records, r.LastID, r.LastHash)
			}
			// 节点本地审计（v0.37.1 起）。
			nodePath := auditlog.Path(filepath.Join(dataDir, "logs"))
			if _, err := os.Stat(nodePath); err == nil {
				found = true
				r, err := auditlog.VerifyFile(cmd.Context(), nodePath)
				if err != nil {
					return err
				}
				if !r.OK() {
					return i18n.Errorf("节点审计哈希链校验失败：%s（共 %d 条记录）", i18n.Text(lang, r.Reason), r.Records)
				}
				say("节点审计哈希链完好：共 %d 条记录、%d 个已清理的序号，最新一条 %d，哈希 %s", r.Records, r.Tombstones, r.LastSeq, r.LastHash)
			}
			if !found {
				return i18n.Errorf("在 %s 下找不到审计库", dataDir)
			}
			return nil
		},
	}
	cmd.AddCommand(verify)
	return cmd
}

func versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: tr("显示版本"),
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Println(version)
		},
	}
}
