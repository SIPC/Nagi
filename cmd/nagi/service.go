package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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
	// unitDir 是安装脚本写服务文件的地方。
	unitDir = "/etc/systemd/system"
	// settle 是启动后等多久再看服务是否还在运行：服务启动失败时 systemctl start 照样返回成功。
	settle = 3 * time.Second
	// pollEvery 是等服务停止或重启时多久看一次状态。
	pollEvery = 200 * time.Millisecond
	// queryTimeout 是读一次服务状态最多等多久。
	queryTimeout = 10 * time.Second
)

// unitState 是 systemd 里服务现在的状态和实际生效的配置。带不带节点不从配置推断，由运行中的进程回答。
type unitState struct {
	name              string
	load, active, sub string // LoadState、ActiveState（active、inactive、failed、activating 等）、SubState
	pid               int    // 主进程，没在运行时是 0
	job               string // 正在排队或执行的启动、停止任务，没有时为空
	invocation        string // 服务这一次运行的编号，每次启动都不同
	// props 是 systemctl show 输出的所有属性。命令（ExecStart 等）每条一行，没有命令时不输出。
	props map[string][]string
}

// stateProps 是判断服务是否在运行要用的属性，缺一个都不能判断。
var stateProps = []string{"LoadState", "ActiveState", "SubState", "MainPID", "Job"}

func unitStateOf(name string) (u unitState, err error) {
	show := append([]string{"InvocationID", "SuccessExitStatus", "RestartPreventExitStatus", "RestartForceExitStatus", "FragmentPath", "DropInPaths"}, stateProps...)
	show = append(show, execProps...)
	for p := range installed {
		show = append(show, p)
	}
	props, err := systemctlShow(name, "-p", strings.Join(show, ","))
	for _, p := range stateProps {
		if err == nil && len(props[p]) != 1 {
			err = errors.New(p)
		}
	}
	u = unitState{name: name, props: props}
	if err == nil {
		u.load, u.active, u.sub, u.job, u.invocation = u.prop("LoadState"), u.prop("ActiveState"), u.prop("SubState"), u.prop("Job"), u.prop("InvocationID")
		u.pid, err = strconv.Atoi(u.prop("MainPID"))
	}
	if err != nil {
		return u, i18n.Errorf("读取 %s 的状态失败: %w", name, err)
	}
	return u, nil
}

func systemctlShow(args ...string) (map[string][]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", append([]string{"show"}, args...)...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	props := map[string][]string{}
	for line := range strings.Lines(string(out)) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[k] = append(props[k], v)
		}
	}
	return props, nil
}

func (u unitState) prop(name string) string { return strings.Join(u.props[name], "\n") }

// stopped：确定没在运行，也没有正要启动。systemd 254 起，自动重启前有一小段时间状态是 inactive（dead-before-auto-restart）。
func (u unitState) stopped() bool {
	return (u.active == "inactive" || u.active == "failed") && u.pid == 0 && u.job == "" && !strings.Contains(u.sub, "auto-restart")
}

// running：稳定地运行着，没有正在进行的启动、停止或重启。
func (u unitState) running() bool { return u.active == "active" && u.pid != 0 && u.job == "" }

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

// exitFile 是 systemd 在服务的主进程退出后写的记录：这一次运行的编号、怎样退出（exited、killed 等）、退出码或信号。
// 不看 ExecMainStatus：重启后它已经是新进程的，没有设置开机启动的服务停止后 systemd 也会忘掉它。
func exitFile(name string) string { return filepath.Join(controlDir, name+".exit") }

func exitRecord(invocation string, code int) string {
	return fmt.Sprintf("%s exited %d", invocation, code)
}

// recordExit 是让 systemd 记下主进程怎样退出的 shell 命令。
func recordExit(name string) string {
	return `echo "$$INVOCATION_ID $$EXIT_CODE $$EXIT_STATUS" >` + exitFile(name)
}

// dropIn 告诉 systemd 退出码 exitStop、exitRestart 的含义，并让它记下主进程怎样退出。放在 systemdDir 下，机器重启后消失。
// 已有的内容不一样时拒绝，不覆盖，所以改这里的内容时要换文件名（见 dropInFile）。
func dropIn(name string) string {
	return fmt.Sprintf(`# nagi stop / nagi restart
[Service]
SuccessExitStatus=%[1]d %[2]d
RestartPreventExitStatus=%[1]d
RestartForceExitStatus=%[2]d
ExecStopPost=-/bin/sh -c '%[3]s'
`, exitStop, exitRestart, recordExit(name))
}

func dropInFile(name string) string {
	return filepath.Join(systemdDir, name+".service.d", "zz-nagi-exit.conf")
}

// installDropIn 写下 dropIn，返回有没有新写。已有的内容由 checkInstalled 核对过，不覆盖。
func installDropIn(name string) (bool, error) {
	path := dropInFile(name)
	if _, err := os.Lstat(path); err == nil {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(path+".tmp", []byte(dropIn(name)), 0o644); err != nil {
		return false, err
	}
	return true, os.Rename(path+".tmp", path)
}

// 普通的启动、停止、重启只支持安装脚本写的服务：服务文件和安装脚本写的完全一样，除了 dropIn 没有别的 drop-in，
// 别的服务也没有对它加依赖。任意的 systemd 依赖和命令会引起什么，没法逐项判断。

const nodeUnit = `[Unit]
Description=Nagi agent
After=network-online.target docker.service
Wants=network-online.target docker.service

[Service]
ExecStart=/usr/local/bin/nagi agent --data-dir /var/lib/nagi
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`

// panelUnit 是 scripts/install.sh 的 write_unit 写的服务。数据目录里有 systemd 会展开或转义的字符时不支持。
var panelUnit = regexp.MustCompile(`^\[Unit\]
Description=Nagi panel
After=(.*)
Wants=(.*)

\[Service\]
(?:(?:EnvironmentFile=(.*)/standby\.env)?
)?ExecStart=(/usr/local/bin/nagi server --data-dir (/[^\s%$"'\\]*)(?: --port [0-9]{1,5})?( --no-agent)?)
Restart=always
RestartSec=5
LimitNOFILE=1048576

\[Install\]
WantedBy=multi-user\.target
$`)

// installedCommand 核对服务文件的内容，返回启动命令。
func installedCommand(name, unit string) (string, bool) {
	if name == "nagi-agent" {
		return "/usr/local/bin/nagi agent --data-dir /var/lib/nagi", unit == nodeUnit
	}
	m := panelUnit.FindStringSubmatch(unit)
	if m == nil {
		return "", false
	}
	wants, env, command, dataDir := "network-online.target docker.service", m[3], m[4], m[5]
	if m[6] != "" { // --no-agent
		wants = "network-online.target"
	}
	if m[1] != wants || m[2] != wants || env != "" && env != dataDir {
		return "", false
	}
	if env != "" { // 备用面板还没有配对：环境变量文件里只能有配对码
		b, err := os.ReadFile(filepath.Join(env, "standby.env"))
		if err != nil || !regexp.MustCompile(`^NAGI_STANDBY=\S*\n?$`).Match(b) {
			return "", false
		}
	}
	return command, true
}

// installed 是安装脚本写的服务生效以后，决定 systemd 会不会连带启动、停止别的服务的属性：允许的值（空的值总是允许），
// 以及 systemctl 从哪个版本起输出它，更旧的版本没有时不算错。别的服务和 .wants、.requires 目录也能加依赖，所以不能只看服务文件。
// systemd 249 支持 Upholds= 但不输出 Upholds、UpheldBy，查不出来；它只会把服务再启动，不会停掉别的服务，所以放行。
var installed = map[string]struct {
	allowed string
	since   int
}{
	"Names": {}, "Requires": {allowed: "sysinit.target system.slice"}, "Wants": {allowed: "network-online.target docker.service"},
	"WantedBy": {allowed: "multi-user.target"}, "Conflicts": {allowed: "shutdown.target"},
	"BindsTo": {}, "Requisite": {}, "PartOf": {}, "RequiredBy": {}, "RequisiteOf": {}, "BoundBy": {}, "ConsistsOf": {}, "ConflictedBy": {},
	"OnFailure": {}, "Triggers": {}, "TriggeredBy": {}, "JoinsNamespaceOf": {},
	"OnSuccess": {since: 249}, "OnSuccessOf": {since: 249}, "OnFailureOf": {since: 249}, "PropagatesStopTo": {since: 249}, "StopPropagatedFrom": {since: 249},
	"Upholds": {since: 250}, "UpheldBy": {since: 250},
	"Type": {allowed: "simple"}, "ExitType": {allowed: "main", since: 250}, "RestartMode": {allowed: "normal", since: 254},
	"StopWhenUnneeded": {allowed: "no"}, "RemainAfterExit": {allowed: "no"}, "NeedDaemonReload": {allowed: "no"},
	"SuccessAction": {allowed: "none"}, "FailureAction": {allowed: "none"}, "StartLimitAction": {allowed: "none"}, "JobTimeoutAction": {allowed: "none"},
}

// execProps 是服务的命令。
var execProps = []string{"ExecStart", "ExecCondition", "ExecStartPre", "ExecStartPost", "ExecReload", "ExecStop", "ExecStopPost"}

// execLine 是 systemctl show 里一条还没有执行信息的命令。
func execLine(path, argv, ignore string) string {
	return "{ path=" + path + " ; argv[]=" + argv + " ; ignore_errors=" + ignore
}

// checkInstalled 核对服务和安装脚本写的一样。可以还没有 dropIn，有的话内容要完全一样。
func (u unitState) checkInstalled() error {
	var custom []string
	differ := func(what string) { custom = append(custom, what) }

	path := filepath.Join(unitDir, u.name+".service")
	unit, err := os.ReadFile(path)
	command, ok := installedCommand(u.name, string(unit))
	if fi, lerr := os.Lstat(path); err != nil || lerr != nil || !fi.Mode().IsRegular() || !ok {
		differ(path)
	}
	if u.load != "loaded" || u.prop("FragmentPath") != path {
		differ("FragmentPath=" + u.prop("FragmentPath"))
	}

	// 服务文件和 dropIn 的内容都一样时，命令也就确定了；这里再核对 systemd 用的就是它们。
	commands := map[string]string{"ExecStart": execLine("/usr/local/bin/nagi", command, "no")}
	if b, err := os.ReadFile(dropInFile(u.name)); err == nil && string(b) != dropIn(u.name) || err != nil && !errors.Is(err, os.ErrNotExist) {
		differ(dropInFile(u.name))
	}
	switch u.prop("DropInPaths") {
	case "":
	case dropInFile(u.name):
		commands["ExecStopPost"] = execLine("/bin/sh", "/bin/sh -c "+recordExit(u.name), "yes")
	default:
		differ("DropInPaths=" + u.prop("DropInPaths"))
	}
	for _, p := range execProps {
		line, _, _ := strings.Cut(u.prop(p), " ; start_time=")
		if len(u.props[p]) > 1 || line != commands[p] {
			differ(p + "=" + line)
		}
	}

	manager, err := systemctlShow("-p", "Version")
	if err != nil {
		return i18n.Errorf("读取 %s 的状态失败: %w", u.name, err)
	}
	version, _ := strconv.Atoi(regexp.MustCompile(`^\d+`).FindString(strings.Join(manager["Version"], "")))
	for _, p := range slices.Sorted(maps.Keys(installed)) {
		rule := installed[p]
		allowed := strings.Fields(rule.allowed)
		if p == "Names" {
			allowed = []string{u.name + ".service"}
		}
		if len(u.props[p]) == 0 && version > 0 && version < rule.since {
			continue
		}
		if len(u.props[p]) != 1 || slices.ContainsFunc(strings.Fields(u.prop(p)), func(v string) bool { return !slices.Contains(allowed, v) }) {
			differ(p + "=" + u.prop(p))
		}
	}
	if len(custom) > 0 {
		return i18n.Errorf("%s 的 systemd 配置和安装脚本写的不一样，nagi 无法确认会不会连带停掉别的服务，没有执行：%s。请去掉这些设置；直接用 systemctl 操作时没有顶替检查，请先在面板上切换设置了顶替的容器", u.name, strings.Join(custom, ", "))
	}
	return nil
}

// checkSupported 只读地核对能不能操作服务：它自己和正在运行的另一个 nagi 服务都要和安装脚本写的一样。
// 不管经过多少层依赖，systemd 要连带停掉另一个服务，最后一步都要经过那个服务自己的依赖
// （例如启动时拉起的服务和它冲突，它就有 ConflictedBy），所以不用查整个依赖图。
func (u unitState) checkSupported() error {
	if err := u.checkInstalled(); err != nil {
		return err
	}
	peer := map[string]string{"nagi-server": "nagi-agent", "nagi-agent": "nagi-server"}[u.name]
	o, err := unitStateOf(peer)
	if err != nil || o.stopped() {
		return err
	}
	if !o.running() {
		return i18n.Errorf("%s 正在启动、停止或反复重启，无法确认操作 %s 会不会影响它，没有执行。请等它稳定后重试", peer, u.name)
	}
	return o.checkInstalled()
}

// checkExit 核对进程自己退出以后，systemd 会照 dropIn 处理。
func (u unitState) checkExit() error {
	if u.prop("DropInPaths") != dropInFile(u.name) || u.invocation == "" ||
		u.prop("SuccessExitStatus") != fmt.Sprintf("%d %d", exitStop, exitRestart) ||
		u.prop("RestartPreventExitStatus") != strconv.Itoa(exitStop) || u.prop("RestartForceExitStatus") != strconv.Itoa(exitRestart) {
		return i18n.Errorf("%s 需要的退出设置没有生效，没有停止。请用 systemctl cat %s 检查；仍要继续时加 --force", u.name, u.name)
	}
	return nil
}

// startServices 启动服务。
func startServices(list []string) error {
	for _, name := range list {
		u, err := unitStateOf(name)
		if err != nil {
			return err
		}
		if err := u.checkSupported(); err != nil {
			return err
		}
	}
	return systemctl("start", list...)
}

// approval 是一个服务的主进程对这次停止的同意，只对这个进程有效。
type approval struct {
	name string
	pid  int
	node bool
	conn net.Conn
	dec  *json.Decoder
}

func noReply(name string) error {
	return i18n.Errorf("%s 没有回应，无法确认有没有设置了顶替的容器正在本节点运行。请等它正常运行后重试；仍要继续时加 --force", name)
}

// askStop 请服务的主进程 pid 同意停止。回答不完整、不认识时都算没有同意。
func askStop(name string, pid int) (*approval, error) {
	unknown := noReply(name)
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

// commit 让同意停止的进程退出，并等 systemd 处理完。只有 systemd 记下它按约定的退出码退出才算成功：
// 进程中途崩溃时 systemd 会启动新的进程，不能因为进程号变了就当作已经重启。
func (a *approval) commit(action string) error {
	u, err := unitStateOf(a.name)
	if err != nil {
		return err
	}
	replaced := i18n.Errorf("%s 没有停止：同意停止的进程已经退出或被替换。请用 nagi status 查看后重试", a.name)
	if u.pid != a.pid {
		return replaced
	}
	if err := u.checkSupported(); err != nil {
		return err
	}
	if err := u.checkExit(); err != nil {
		return err
	}
	want := exitRecord(u.invocation, map[string]int{"stop": exitStop, "restart": exitRestart}[action])
	_ = a.conn.SetDeadline(time.Now().Add(10 * time.Second))
	var r controlReply
	if json.NewEncoder(a.conn).Encode(controlRequest{Version: controlVersion, Action: action}) != nil ||
		a.dec.Decode(&r) != nil || !r.Approved || r.PID != a.pid {
		return replaced
	}
	for deadline := time.Now().Add(3 * exitWait); time.Now().Before(deadline); time.Sleep(pollEvery) {
		u, err := unitStateOf(a.name)
		if err != nil {
			return err
		}
		if u.pid == a.pid || !u.stopped() && !u.running() {
			continue // 还没退完，或者 systemd 还没处理完
		}
		// 先读状态再读记录：systemd 写完记录才会停住或启动新的进程。
		b, _ := os.ReadFile(exitFile(a.name))
		if strings.TrimSpace(string(b)) != want || action == "stop" && u.pid != 0 {
			break
		}
		if action == "restart" && u.pid == 0 {
			return i18n.Errorf("%s 没有正常运行，查看日志：journalctl -u %s -n 50", a.name, a.name)
		}
		return nil
	}
	return i18n.Errorf("无法确认 %s 按要求退出，它可能中途崩溃或被替换。请用 nagi status 和 journalctl -u %s -n 50 查看", a.name, a.name)
}

// stopServices 停止或重启服务（action 是 stop 或 restart），返回停下来的里面有没有节点。没在运行的服务直接算停止。
// 不按服务名停止正在运行的服务，由同意停止的进程自己退出（见 control.go）。
func stopServices(action string, list []string) (node bool, err error) {
	// 先只读地核对所有服务，都支持才写 dropIn。
	var idle, active []string
	for _, name := range list {
		u, err := unitStateOf(name)
		if err != nil {
			return false, err
		}
		if err := u.checkSupported(); err != nil {
			return false, err
		}
		switch {
		case u.stopped():
			idle = append(idle, name)
		case u.running():
			active = append(active, name)
		default:
			return false, noReply(name)
		}
	}
	reload := false
	for _, name := range active {
		written, err := installDropIn(name)
		if err != nil {
			return false, err
		}
		reload = reload || written
	}
	if reload {
		if err := systemctl("daemon-reload"); err != nil {
			return false, err
		}
	}

	// 全部同意以后才开始停。
	var approved []*approval
	defer func() {
		for _, a := range approved {
			a.conn.Close()
		}
	}()
	for _, name := range active {
		u, err := unitStateOf(name)
		if err != nil {
			return false, err
		}
		if err := u.checkSupported(); err != nil {
			return false, err
		}
		if err := u.checkExit(); err != nil {
			return false, err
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
		} else if err := startServices([]string{name}); err != nil {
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
		if err := startServices(list); err != nil {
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
