package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/spf13/cobra"
)

// nagi start、stop、restart、status 操作安装脚本装好的 systemd 服务：面板是 nagi-server，节点是 nagi-agent。
// 一台机器上可以两个都有（面板用 --no-agent 单独运行）。

var (
	// systemdDir 存在时说明系统由 systemd 管理（和安装脚本的判断一致）。
	systemdDir = "/run/systemd/system"
	// settle 是启动后等多久再看服务是否还在运行：服务启动失败时 systemctl start 照样返回成功。
	settle = 3 * time.Second
	// pollEvery 是等服务停止或重启时多久看一次状态。
	pollEvery = 200 * time.Millisecond
)

// unitState 是 systemd 里服务现在的状态。带不带节点不从服务配置推断（可能有 drop-in），由运行中的进程回答。
type unitState struct {
	load, active, sub string // LoadState、ActiveState（active、inactive、failed、activating 等）、SubState
	pid               int    // 主进程，没在运行时是 0
	// 最近一个主进程和它的退出码（被信号结束时是信号的编号）。
	lastPID, lastStatus int
}

// stopped：systemd 254 起，自动重启前有一小段时间状态是 inactive（dead-before-auto-restart），不算停止。
func (u unitState) stopped() bool {
	return (u.active == "inactive" || u.active == "failed") && !strings.Contains(u.sub, "auto-restart")
}

func unitStateOf(name string) (u unitState, err error) {
	out, err := exec.Command("systemctl", "show", name, "-p", "LoadState", "-p", "ActiveState", "-p", "SubState", "-p", "MainPID", "-p", "ExecMainPID", "-p", "ExecMainStatus").Output()
	if err != nil {
		return u, i18n.Errorf("读取 %s 的状态失败: %w", name, err)
	}
	for line := range strings.Lines(string(out)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "LoadState":
			u.load = v
		case "ActiveState":
			u.active = v
		case "SubState":
			u.sub = v
		case "MainPID":
			u.pid, _ = strconv.Atoi(v)
		case "ExecMainPID":
			u.lastPID, _ = strconv.Atoi(v)
		case "ExecMainStatus":
			u.lastStatus, _ = strconv.Atoi(v)
		}
	}
	if u.active == "" {
		return u, i18n.Errorf("读取 %s 的状态失败: %w", name, errors.New(strings.TrimSpace(string(out))))
	}
	return u, nil
}

// services 返回本机装好的服务；which 是 server 或 agent 时只要那一个。
func services(which []string) ([]string, error) {
	_, noDir := os.Stat(systemdDir)
	if _, err := exec.LookPath("systemctl"); err != nil || noDir != nil {
		return nil, i18n.New("未检测到 systemd，请用运行 nagi 的方式（例如容器或 supervisor）启动和停止它")
	}
	var out []string
	for _, name := range []string{"server", "agent"} {
		if len(which) > 0 && which[0] != name {
			continue
		}
		u, err := unitStateOf("nagi-" + name)
		if err != nil {
			return nil, err
		}
		if u.load == "not-found" && u.stopped() {
			continue
		}
		out = append(out, "nagi-"+name)
	}
	if len(out) == 0 {
		if len(which) > 0 {
			return nil, i18n.Errorf("本机没有安装 %s 服务", "nagi-"+which[0])
		}
		return nil, i18n.New("本机没有安装 nagi-server 或 nagi-agent 服务")
	}
	return out, nil
}

// systemctl 对这些服务执行一个动作。
func systemctl(action string, list ...string) error {
	out, err := exec.Command("systemctl", append([]string{action}, list...)...).CombinedOutput()
	if err == nil {
		return nil
	}
	if msg := strings.TrimSpace(string(out)); msg != "" {
		return errors.New(msg)
	}
	return err
}

// dropIn 告诉 systemd 退出码 exitStop、exitRestart 的含义。放在 systemdDir 下，机器重启后消失，每次用之前写。
var dropIn = fmt.Sprintf(`# nagi stop / nagi restart
[Service]
SuccessExitStatus=%d %d
RestartPreventExitStatus=%d
RestartForceExitStatus=%d
`, exitStop, exitRestart, exitStop, exitRestart)

func writeDropIns(list []string) error {
	for _, name := range list {
		dir := filepath.Join(systemdDir, name+".service.d")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "zz-nagi-exit.conf"), []byte(dropIn), 0o644); err != nil {
			return err
		}
	}
	return systemctl("daemon-reload")
}

// approval 是一个服务的主进程对这次停止的同意，只对这个进程有效。
type approval struct {
	name string
	pid  int
	node bool
	conn net.Conn
	dec  *json.Decoder
}

// askStop 请服务的主进程 pid 同意停止。回答不完整、不认识时都算没有同意。
func askStop(name string, pid int) (*approval, error) {
	unknown := i18n.Errorf("%s 没有回应，无法确认有没有设置了顶替的容器正在本节点运行。请等它正常运行后重试；仍要继续时加 --force", name)
	if pid == 0 {
		return nil, unknown
	}
	conn, err := net.DialTimeout("unix", controlFile(pid), 5*time.Second)
	if err != nil {
		return nil, unknown
	}
	a := &approval{name: name, pid: pid, conn: conn, dec: json.NewDecoder(conn)}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	var r controlReply
	if json.NewEncoder(conn).Encode(controlRequest{Version: controlVersion, Action: "check"}) != nil ||
		a.dec.Decode(&r) != nil || r.Version != controlVersion || r.PID != pid {
		conn.Close()
		return nil, unknown
	}
	switch {
	case len(r.Held) > 0:
		err = i18n.Errorf("这些容器设置了顶替，正在本节点运行：%s。节点停止后它们继续运行，另一个节点会再启动一份，两边同时写入。请先在面板上把它们切换到另一个节点；仍要继续时加 --force", i18n.List(r.Held))
	case len(r.Unknown) > 0:
		err = i18n.Errorf("有些顶替记录不完整或读不出来（%s），无法确认这些容器是不是正在本节点运行。请先在面板上重新设置它们的顶替；仍要继续时加 --force", strings.Join(r.Unknown, ", "))
	case !r.Approved:
		err = unknown
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	a.node = r.Node
	return a, nil
}

// commit 让同意停止的进程退出，并等 systemd 处理完。进程中途崩溃时 systemd 会启动新的进程，这里返回错误，不去碰新的进程。
func (a *approval) commit(action string) error {
	failed := i18n.Errorf("%s 没有停止：同意停止的进程已经退出或被替换。请用 nagi status 查看后重试", a.name)
	_ = a.conn.SetDeadline(time.Now().Add(10 * time.Second))
	var r controlReply
	if json.NewEncoder(a.conn).Encode(controlRequest{Version: controlVersion, Action: action}) != nil ||
		a.dec.Decode(&r) != nil || !r.Approved || r.PID != a.pid {
		return failed
	}
	if action == "restart" {
		failed = i18n.Errorf("%s 没有正常运行，查看日志：journalctl -u %s -n 50", a.name, a.name)
	}
	for deadline := time.Now().Add(3 * exitWait); time.Now().Before(deadline); time.Sleep(pollEvery) {
		u, err := unitStateOf(a.name)
		if err != nil {
			return err
		}
		if u.pid == a.pid {
			continue // 还没退完
		}
		if action == "restart" {
			if u.pid != 0 {
				return nil
			}
			if u.active == "failed" && u.stopped() {
				return failed
			}
			continue
		}
		// 没有设置开机启动的服务停止后，systemd 会忘掉它，最近的进程号也就是 0。
		if u.pid != 0 || !(u.lastPID == a.pid && u.lastStatus == exitStop || u.lastPID == 0 && u.stopped()) {
			return failed // 崩溃了，或者已经换成新的进程
		}
		if u.stopped() {
			return nil
		}
	}
	return failed
}

// stopServices 停止或重启服务（action 是 stop 或 restart），返回停下来的里面有没有节点。没在运行的服务直接算停止。
// 不按服务名停止正在运行的服务，由同意停止的进程自己退出（见 control.go）。
func stopServices(action string, list []string) (node bool, err error) {
	if err := writeDropIns(list); err != nil {
		return false, err
	}
	var approved []*approval
	defer func() {
		for _, a := range approved {
			a.conn.Close()
		}
	}()
	var idle []string
	// 全部同意以后才开始停。
	for _, name := range list {
		u, err := unitStateOf(name)
		if err != nil {
			return false, err
		}
		if u.stopped() && u.pid == 0 {
			idle = append(idle, name)
			continue
		}
		a, err := askStop(name, u.pid)
		if err != nil {
			return false, err
		}
		approved = append(approved, a)
	}
	for _, a := range approved {
		if err := a.commit(action); err != nil {
			return node, err
		}
		node = node || a.node
		if action == "stop" {
			say("%s 已停止，机器重启后仍会自动启动", a.name)
		}
	}
	for _, name := range idle {
		if action == "stop" {
			say("%s 已停止，机器重启后仍会自动启动", name)
		} else if err := systemctl("start", name); err != nil {
			return node, err
		}
	}
	return node, nil
}

// checkRunning 等一会儿再确认服务还在运行，没有的指给用户看日志。
func checkRunning(list []string) error {
	time.Sleep(settle)
	for _, name := range list {
		if u, err := unitStateOf(name); err != nil {
			return err
		} else if u.active != "active" {
			return i18n.Errorf("%s 没有正常运行，查看日志：journalctl -u %s -n 50", name, name)
		}
	}
	return nil
}

func serviceCmds() []*cobra.Command {
	var force bool
	command := func(name, short string, root bool, run func([]string) error) *cobra.Command {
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

	start := command("start", tr("启动本机的 nagi 服务（面板 server、节点 agent，默认全部）"), true, func(list []string) error {
		if err := systemctl("start", list...); err != nil {
			return err
		}
		if err := checkRunning(list); err != nil {
			return err
		}
		for _, name := range list {
			say("%s 已启动", name)
		}
		return nil
	})

	restart := command("restart", tr("重启本机的 nagi 服务，项目的容器不受影响"), true, func(list []string) error {
		if force {
			if err := systemctl("restart", list...); err != nil {
				return err
			}
		} else if _, err := stopServices("restart", list); err != nil {
			return err
		}
		if err := checkRunning(list); err != nil {
			return err
		}
		for _, name := range list {
			say("%s 已重启", name)
		}
		return nil
	})

	stop := command("stop", tr("停止本机的 nagi 服务，项目的容器继续运行"), true, func(list []string) error {
		if force {
			if err := systemctl("stop", list...); err != nil {
				return err
			}
			for _, name := range list {
				say("%s 已停止，机器重启后仍会自动启动", name)
			}
			return nil
		}
		node, err := stopServices("stop", list)
		if err != nil {
			return err
		}
		if node {
			say("容器继续运行，但经本节点的域名和端口映射暂时无法访问。启动：nagi start")
		}
		return nil
	})
	for _, c := range []*cobra.Command{stop, restart} {
		c.Flags().BoolVar(&force, "force", false, tr("不检查有没有设置了顶替的容器正在本节点运行"))
	}

	status := command("status", tr("查看本机的 nagi 服务是否在运行"), false, func(list []string) error {
		for _, name := range list {
			u, err := unitStateOf(name)
			if err != nil {
				return err
			}
			text := ""
			switch u.active {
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
				text = u.active
			}
			fmt.Printf("%-12s %s\n", name, text)
		}
		return nil
	})
	return []*cobra.Command{start, stop, restart, status}
}
