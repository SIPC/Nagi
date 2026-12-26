package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/SIPC/nagi/internal/agent"
	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/spf13/cobra"
)

// nagi start、stop、restart、status 操作安装脚本装好的 systemd 服务：面板是 nagi-server，节点是 nagi-agent。
// 一台机器上可以两个都有（面板用 --no-agent 单独运行）。

var (
	// unitDir 是安装脚本写服务配置的目录，systemdDir 存在时说明系统由 systemd 管理（和安装脚本的判断一致）。
	unitDir    = "/etc/systemd/system"
	systemdDir = "/run/systemd/system"
	// settle 是启动后等多久再看服务是否还在运行：服务启动失败时 systemctl start 照样返回成功。
	settle = 3 * time.Second
)

// service 是本机装好的一个服务。
type service struct {
	name string // nagi-server 或 nagi-agent
	node string // 它运行的节点的数据目录，不带节点时为空
}

// services 返回本机装好的服务；which 是 server 或 agent 时只要那一个。
func services(which []string) ([]service, error) {
	_, noDir := os.Stat(systemdDir)
	if _, err := exec.LookPath("systemctl"); err != nil || noDir != nil {
		return nil, i18n.New("未检测到 systemd，请用运行 nagi 的方式（例如容器或 supervisor）启动和停止它")
	}
	var out []service
	for _, name := range []string{"server", "agent"} {
		if len(which) > 0 && which[0] != name {
			continue
		}
		b, err := os.ReadFile(filepath.Join(unitDir, "nagi-"+name+".service"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return nil, err
		}
		s := service{name: "nagi-" + name}
		dataDir, noAgent := unitArgs(string(b))
		if name == "agent" {
			s.node = dataDir
		} else if dir := filepath.Join(dataDir, "agent"); !noAgent {
			// 备用面板没有自带的节点。
			if _, err := os.Stat(filepath.Join(dir, "identity")); !errors.Is(err, os.ErrNotExist) {
				s.node = dir
			}
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		if len(which) > 0 {
			return nil, i18n.Errorf("本机没有安装 %s 服务", "nagi-"+which[0])
		}
		return nil, i18n.New("本机没有安装 nagi-server 或 nagi-agent 服务")
	}
	return out, nil
}

// unitArgs 从服务配置的启动命令中取出数据目录，以及是否只运行面板。
func unitArgs(unit string) (dataDir string, noAgent bool) {
	dataDir = "/var/lib/nagi"
	for line := range strings.Lines(unit) {
		cmd, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStart=")
		if !ok {
			continue
		}
		args := strings.Fields(cmd)
		for i, a := range args {
			if v, ok := strings.CutPrefix(a, "--data-dir="); ok {
				dataDir = v
			} else if a == "--data-dir" && i+1 < len(args) {
				dataDir = args[i+1]
			} else if a == "--no-agent" {
				noAgent = true
			}
		}
	}
	return dataDir, noAgent
}

// state 返回 systemd 里服务的状态（active、inactive、failed、activating 等）。
func (s service) state() string {
	// 没在运行时 is-active 的退出码不是 0，状态照样打印。
	out, _ := exec.Command("systemctl", "is-active", s.name).Output()
	return strings.TrimSpace(string(out))
}

func (s service) stopped() bool { return slices.Contains([]string{"inactive", "failed"}, s.state()) }

// systemctl 对这些服务执行一个动作。
func systemctl(action string, list []service) error {
	args := []string{action}
	for _, s := range list {
		args = append(args, s.name)
	}
	out, err := exec.Command("systemctl", args...).CombinedOutput()
	if err == nil {
		return nil
	}
	if msg := strings.TrimSpace(string(out)); msg != "" {
		return errors.New(msg)
	}
	return err
}

// checkRunning 等一会儿再确认服务还在运行，没有的指给用户看日志。
func checkRunning(list []service) error {
	time.Sleep(settle)
	for _, s := range list {
		if s.state() != "active" {
			return i18n.Errorf("%s 没有正常运行，查看日志：journalctl -u %s -n 50", s.name, s.name)
		}
	}
	return nil
}

// holdNodes 停止或重启节点前，请运行中的节点确认没有持有顶替容器的租约，并在 release 之前不再成为持有者。
// 节点停止后没有人续约，也没有人在租约到期时停掉容器，另一个节点会再启动一份；重启时服务起不来也一样。
func holdNodes(list []service) (release func(), err error) {
	var releases []func()
	release = func() {
		for _, r := range releases {
			r()
		}
	}
	for _, s := range list {
		if s.node == "" || s.stopped() {
			continue
		}
		r, held, err := agent.HoldStop(s.node)
		if err == nil && len(held) > 0 {
			err = i18n.Errorf("这些容器设置了顶替，正在本节点运行：%s。节点停止后它们继续运行，另一个节点会再启动一份，两边同时写入。请先在面板上把它们切换到另一个节点；仍要继续时加 --force", i18n.List(held))
		}
		if err != nil {
			release()
			return nil, err
		}
		releases = append(releases, r)
	}
	return release, nil
}

func serviceCmds() []*cobra.Command {
	var force bool
	command := func(name, short string, root bool, run func([]service) error) *cobra.Command {
		return &cobra.Command{
			Use:       name + " [server|agent]",
			Short:     short,
			Args:      cobra.MatchAll(cobra.MaximumNArgs(1), cobra.OnlyValidArgs),
			ValidArgs: []string{"server", "agent"},
			RunE: func(_ *cobra.Command, args []string) error {
				list, err := services(args)
				if err != nil {
					return err
				}
				if root && os.Geteuid() != 0 {
					return i18n.New("请使用 root 运行")
				}
				return run(list)
			},
		}
	}

	start := command("start", tr("启动本机的 nagi 服务（面板 server、节点 agent，默认全部）"), true, func(list []service) error {
		if err := systemctl("start", list); err != nil {
			return err
		}
		if err := checkRunning(list); err != nil {
			return err
		}
		for _, s := range list {
			say("%s 已启动", s.name)
		}
		return nil
	})

	restart := command("restart", tr("重启本机的 nagi 服务，项目的容器不受影响"), true, func(list []service) error {
		if !force {
			release, err := holdNodes(list)
			if err != nil {
				return err
			}
			defer release()
		}
		if err := systemctl("restart", list); err != nil {
			return err
		}
		if err := checkRunning(list); err != nil {
			return err
		}
		for _, s := range list {
			say("%s 已重启", s.name)
		}
		return nil
	})

	stop := command("stop", tr("停止本机的 nagi 服务，项目的容器继续运行"), true, func(list []service) error {
		node := slices.ContainsFunc(list, func(s service) bool { return s.node != "" && !s.stopped() })
		if !force {
			release, err := holdNodes(list)
			if err != nil {
				return err
			}
			defer release()
		}
		if err := systemctl("stop", list); err != nil {
			return err
		}
		for _, s := range list {
			say("%s 已停止，机器重启后仍会自动启动", s.name)
		}
		if node {
			say("容器继续运行，但经本节点的域名和端口映射暂时无法访问。启动：nagi start")
		}
		return nil
	})
	for _, c := range []*cobra.Command{stop, restart} {
		c.Flags().BoolVar(&force, "force", false, tr("不检查有没有设置了顶替的容器正在本节点运行"))
	}

	status := command("status", tr("查看本机的 nagi 服务是否在运行"), false, func(list []service) error {
		for _, s := range list {
			text := ""
			switch st := s.state(); st {
			case "active":
				text = tr("运行中")
			case "inactive":
				text = tr("已停止")
			case "failed":
				text = tr("启动失败")
			case "activating":
				text = tr("正在启动")
			case "deactivating":
				text = tr("正在停止")
			default:
				text = st
			}
			fmt.Printf("%-12s %s\n", s.name, text)
		}
		return nil
	})
	return []*cobra.Command{start, stop, restart, status}
}
