package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMain 设置了 NAGI_TEST_CONTROL 时当一个不带节点的面板进程，听从 nagi stop、nagi restart。
func TestMain(m *testing.M) {
	if dir := os.Getenv("NAGI_TEST_CONTROL"); dir != "" {
		controlDir, systemdDir = dir, dir
		ctx, cancel := context.WithCancel(context.Background())
		serveControl(ctx, cancel, nil, slog.New(slog.DiscardHandler))
		<-ctx.Done()
		os.Exit(int(exitCode.Load()))
	}
	os.Exit(m.Run())
}

// fakeSystemd 准备一个假的 systemctl 和安装脚本写的服务文件。set 设置 systemctl show 输出的属性（每行一项，没写的和安装脚本装的一样），
// calls 返回收到的其他动作。没设置过的服务是没安装。
func fakeSystemd(t *testing.T) (set func(unit, state string), calls func() string) {
	if os.Geteuid() != 0 {
		t.Skip("需要 root")
	}
	dir := t.TempDir()
	script := `#!/bin/sh
cd "` + dir + `"
case "$1" in
show) ;;
daemon-reload) echo "$@" >>calls; for u in nagi-server nagi-agent; do [ ! -f $u.service.d/zz-nagi-exit.conf ] || touch $u.loaded; done; exit ;;
*) echo "$@" >>calls; exit ;;
esac
if [ "$2" = -p ]; then echo "Version=${FAKE_VERSION:-259.9}"; exit; fi
if [ -f "$2.state" ]; then cat "$2.state"; if [ -f "$2.loaded" ]; then cat "$2.on"; else echo DropInPaths=; fi; exit; fi
printf 'LoadState=not-found\nActiveState=inactive\nSubState=dead\nMainPID=0\nJob=\n'
`
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	oldControl, oldSystemd, oldUnits, oldSettle, oldPoll := controlDir, systemdDir, unitDir, settle, pollEvery
	controlDir, systemdDir, unitDir, settle, pollEvery = dir, dir, dir, 0, 10*time.Millisecond
	t.Cleanup(func() {
		controlDir, systemdDir, unitDir, settle, pollEvery = oldControl, oldSystemd, oldUnits, oldSettle, oldPoll
	})
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "tmp"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(dir, "tmp"), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	set = func(unit, state string) {
		file, command := nodeUnit, "/usr/local/bin/nagi agent --data-dir /var/lib/nagi"
		if unit == "nagi-server" {
			command = "/usr/local/bin/nagi server --data-dir /var/lib/np --no-agent"
			file = "[Unit]\nDescription=Nagi panel\nAfter=network-online.target\nWants=network-online.target\n\n[Service]\n\nExecStart=" + command +
				"\nRestart=always\nRestartSec=5\nLimitNOFILE=1048576\n\n[Install]\nWantedBy=multi-user.target\n"
		}
		if _, err := os.Stat(filepath.Join(dir, unit+".service")); err != nil {
			write(unit+".service", file)
		}
		const info = " ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }"
		// 属性取自 systemd 259 的 systemctl show。state 里的同名属性代替它。
		base := "Names=" + unit + ".service\nLoadState=loaded\nSubState=running\nJob=\nInvocationID=run1\nFragmentPath=" + filepath.Join(dir, unit+".service") +
			"\nExecStart=" + execLine("/usr/local/bin/nagi", command, "no") + info +
			"\nRequires=sysinit.target system.slice\nWants=network-online.target docker.service\nWantedBy=multi-user.target\nConflicts=shutdown.target" +
			"\nType=simple\nExitType=main\nRestartMode=normal\nStopWhenUnneeded=no\nRemainAfterExit=no\nNeedDaemonReload=no" +
			"\nSuccessAction=none\nFailureAction=none\nStartLimitAction=none\nJobTimeoutAction=none"
		for _, p := range strings.Fields("BindsTo Requisite PartOf RequiredBy RequisiteOf BoundBy ConsistsOf ConflictedBy OnFailure Triggers TriggeredBy JoinsNamespaceOf OnSuccess OnSuccessOf OnFailureOf PropagatesStopTo StopPropagatedFrom Upholds UpheldBy") {
			base += "\n" + p + "="
		}
		on := "DropInPaths=" + dropInFile(unit) + "\nSuccessExitStatus=90 91\nRestartPreventExitStatus=90\nRestartForceExitStatus=91" +
			"\nExecStopPost=" + execLine("/bin/sh", "/bin/sh -c "+recordExit(unit), "yes") + info
		keep := func(conf string) (out string) {
			for _, l := range strings.Split(conf, "\n") {
				k, _, _ := strings.Cut(l, "=")
				if !strings.Contains("\n"+state, "\n"+k+"=") && !strings.Contains("\n"+state, "\n-"+k) {
					out += l + "\n"
				}
			}
			return out
		}
		write(unit+".on", keep(on))
		var lines string
		for _, l := range strings.Split(state, "\n") {
			if !strings.HasPrefix(l, "-") { // "-名字"：不输出这个属性
				lines += strings.TrimPrefix(l, "+") + "\n" // "+名字=值"：再多输出一行
			}
		}
		write(unit+".state", keep(base)+lines)
	}
	return set, func() string {
		b, _ := os.ReadFile(filepath.Join(dir, "calls"))
		return strings.TrimSpace(string(b))
	}
}

func active(pid int) string { return fmt.Sprintf("ActiveState=active\nMainPID=%d", pid) }

func runService(args ...string) error {
	for _, c := range serviceCmds() {
		if c.Name() == args[0] {
			c.SetArgs(args[1:])
			c.SilenceUsage, c.SilenceErrors = true, true
			return c.Execute()
		}
	}
	panic(args[0])
}

// 默认操作装好的全部服务，写了 server 或 agent 时只操作那一个；没装的报错，不去碰别的服务。
func TestServiceSelection(t *testing.T) {
	set, calls := fakeSystemd(t)
	set("nagi-agent", active(10))
	if err := runService("stop", "server"); err == nil || calls() != "" {
		t.Errorf("没有安装面板时应该报错、什么都不做：%v，%q", err, calls())
	}
	set("nagi-server", active(11))
	if err := runService("restart", "--force"); err != nil {
		t.Fatal(err)
	}
	if err := runService("start", "agent"); err != nil {
		t.Fatal(err)
	}
	if got, want := calls(), "restart nagi-server nagi-agent\nstart nagi-agent"; got != want {
		t.Errorf("systemctl 收到 %q，应该是 %q", got, want)
	}
}

// 进程没有明确同意时不停止：没有回应、回答是空的或不完整、来自别的进程、列出了持有的容器或说不准的记录。
func TestStopNeedsExplicitApproval(t *testing.T) {
	const pid = 4242
	for _, c := range []struct{ reply, want string }{
		{"", "没有回应"},
		{`{}`, "没有回应"},
		{`{"version":1,"pid":4242}`, "没有回应"},
		{`{"approved":true}`, "没有回应"},
		{`{"version":2,"pid":4242,"approved":true}`, "没有回应"},
		{`{"version":1,"pid":4243,"approved":true}`, "没有回应"},
		{`{"version":1,"pid":4242,"approved":true,"held":["商店 / db"]}`, "商店 / db"},
		{`{"version":1,"pid":4242,"approved":true,"unknown":["p-db.json"]}`, "p-db.json"},
	} {
		for _, action := range []string{"stop", "restart"} {
			set, calls := fakeSystemd(t)
			set("nagi-server", active(pid))
			ln, err := net.Listen("unix", controlFile(pid))
			if err != nil {
				t.Fatal(err)
			}
			sent := make(chan string, 1)
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				buf := make([]byte, 1024)
				_, _ = conn.Read(buf)
				if c.reply == "" {
					sent <- ""
					return
				}
				_, _ = conn.Write([]byte(c.reply + "\n"))
				n, _ := conn.Read(buf)
				sent <- string(buf[:n])
			}()
			err = runService(action)
			if err == nil || !strings.Contains(err.Error(), c.want) || calls() != "daemon-reload" {
				t.Errorf("%s，回答 %q：%v，%q", action, c.reply, err, calls())
			}
			if got := <-sent; got != "" {
				t.Errorf("%s，回答 %q：没有同意却发了确认 %q", action, c.reply, got)
			}
			ln.Close()
		}
	}
}

// 退出设置没有生效时，不去问进程，也不停止。
func TestStopChecksEffectiveExit(t *testing.T) {
	for _, conf := range []string{
		"SuccessExitStatus=90", "RestartPreventExitStatus=", "RestartPreventExitStatus=90 91", "RestartForceExitStatus=", "RestartForceExitStatus=90 91", "InvocationID=", "-RestartForceExitStatus",
	} {
		for _, action := range []string{"stop", "restart"} {
			set, _ := fakeSystemd(t)
			set("nagi-server", active(4242)+"\n"+conf)
			if err := runService(action); err == nil || !strings.Contains(err.Error(), "systemctl cat nagi-server") {
				t.Errorf("%s，%s：%v", action, conf, err)
			}
		}
	}
}

// 只操作和安装脚本写的一样的服务，另一个 nagi 服务正在运行时也要一样；不一样时什么都不改，包括 drop-in。
func TestOnlyInstalledUnits(t *testing.T) {
	const info = " ; start_time=[n/a] }"
	hook := func(unit string) string { return execLine("/bin/sh", "/bin/sh -c "+recordExit(unit), "yes") }
	line := func(path, argv string) string { return execLine(path, argv, "no") + info }
	refuse := func(name, server, agent, want string, prepare func()) {
		t.Helper()
		for _, action := range []string{"start", "stop", "restart"} {
			set, calls := fakeSystemd(t)
			set("nagi-server", server)
			set("nagi-agent", agent)
			if prepare != nil {
				prepare()
			}
			_, before := os.Lstat(dropInFile("nagi-server"))
			err := runService(action, "server")
			_, after := os.Lstat(dropInFile("nagi-server"))
			if err == nil || !strings.Contains(err.Error(), want) || calls() != "" || (before == nil) != (after == nil) {
				t.Errorf("%s，%s：%v，%q", action, name, err, calls())
			}
		}
	}
	const differ = "和安装脚本写的不一样"
	for _, conf := range []string{
		"Requires=sysinit.target x.service", "Wants=network-online.target x.service", "WantedBy=multi-user.target x.target", "Conflicts=shutdown.target x.service",
		"BindsTo=x.service", "PartOf=x.service", "Upholds=x.service", "RequiredBy=x.service", "BoundBy=x.service", "UpheldBy=x.service", "ConsistsOf=x.service", "ConflictedBy=docker.service",
		"OnSuccess=x.service", "OnFailure=x.service", "TriggeredBy=x.timer", "PropagatesStopTo=x.service", "StopPropagatedFrom=x.service", "StopWhenUnneeded=yes", "RemainAfterExit=yes", "SuccessAction=reboot",
		"Names=a.service b.service", "Type=notify", "ExitType=cgroup", "RestartMode=direct", "NeedDaemonReload=yes", "LoadState=masked",
		"FragmentPath=/usr/lib/systemd/system/x.service", "DropInPaths=/etc/systemd/system/service.d/a.conf",
		"ExecStart=" + line("/bin/sh", "/bin/sh -c nagi"),
		"ExecStart=" + line("/usr/local/bin/nagi", "/usr/local/bin/nagi server --data-dir /other"),
		"ExecStop=" + line("/bin/systemctl", "/bin/systemctl stop nagi-agent"), "ExecStartPre=" + line("/bin/true", "/bin/true"),
		// 没有输出的属性不能当成空的。
		"-ConflictedBy", "-UpheldBy", "-StopWhenUnneeded", "-FragmentPath", "-ExecStart",
	} {
		refuse("自己 "+conf, active(4242)+"\n"+conf, active(4243), differ, nil)
		refuse("另一个 "+conf, active(4242), active(4243)+"\n"+conf, differ, nil)
	}
	// 已经有 dropIn 时，ExecStopPost 只能是那一条：同一个文件但命令不同、不忽略错误、多一条、写两遍。
	// 用真的 dropIn，先确认没有 conf 时能通过，拒绝才是因为 conf。
	set, _ := fakeSystemd(t)
	if _, err := installDropIn("nagi-server"); err != nil {
		t.Fatal(err)
	}
	_ = systemctl("daemon-reload")
	for _, conf := range []string{
		"ExecStopPost=" + execLine("/bin/sh", "/bin/sh -c systemctl stop nagi-agent >"+exitFile("nagi-server"), "yes") + info,
		"ExecStopPost=" + strings.Replace(hook("nagi-server"), "=yes", "=no", 1) + info,
		"ExecStopPost=" + hook("nagi-server") + info + "\n+ExecStopPost=" + line("/bin/systemctl", "/bin/systemctl stop nagi-agent"),
		"ExecStopPost=" + hook("nagi-server") + info + "\n+ExecStopPost=" + hook("nagi-server") + info,
	} {
		for _, extra := range []string{"", "\n" + conf} {
			set("nagi-server", active(4242)+extra)
			u, err := unitStateOf("nagi-server")
			if err != nil {
				t.Fatal(err)
			}
			if err := u.checkInstalled(); (err == nil) != (extra == "") {
				t.Errorf("%q：%v", extra, err)
			}
		}
	}
	// 服务文件被改过；dropIn 的位置上是别的内容，不覆盖。
	for _, unit := range []string{"nagi-server", "nagi-agent"} {
		refuse("改过的服务文件 "+unit, active(4242), active(4243), differ, func() {
			f, _ := os.OpenFile(filepath.Join(unitDir, unit+".service"), os.O_APPEND|os.O_WRONLY, 0)
			_, _ = f.WriteString("[Service]\nEnvironment=LD_PRELOAD=/x.so\n")
			f.Close()
		})
	}
	refuse("别人的 drop-in", active(4242), active(4243), "zz-nagi-exit.conf", func() {
		_ = os.MkdirAll(filepath.Dir(dropInFile("nagi-server")), 0o755)
		_ = os.WriteFile(dropInFile("nagi-server"), []byte("[Service]\n"), 0o600)
	})
	// 另一个正在启动、停止或反复重启。
	for _, state := range []string{
		"ActiveState=activating\nSubState=auto-restart\nMainPID=0", "ActiveState=inactive\nSubState=dead-before-auto-restart\nMainPID=0", "ActiveState=inactive\nSubState=dead\nMainPID=0\nJob=7",
		"ActiveState=reloading\nMainPID=4243", "ActiveState=deactivating\nMainPID=4243", active(4243) + "\nJob=7", "ActiveState=\nMainPID=0",
	} {
		refuse(state, active(4242), state, "等它稳定后重试", nil)
	}
	refuse("另一个读不到状态", active(4242), active(4243)+"\n-Job", "读取 nagi-agent 的状态失败", nil)

	// 另一个没在运行时不限制它的配置；没在运行的服务不需要 dropIn。
	set, calls := fakeSystemd(t)
	set("nagi-server", "ActiveState=inactive\nSubState=dead\nMainPID=0\nInvocationID=")
	set("nagi-agent", "ActiveState=inactive\nSubState=dead\nMainPID=0\nBoundBy=x.service")
	for _, action := range []string{"stop", "restart"} {
		_ = runService(action, "server")
	}
	if calls() != "start nagi-server" {
		t.Errorf("%q", calls())
	}
	// 旧版 systemd 没有的属性不算错，那个版本应该有的仍然算。
	set, _ = fakeSystemd(t)
	set("nagi-server", active(4242)+"\n-Upholds\n-UpheldBy\n-ExitType\n-RestartMode")
	for version, ok := range map[string]bool{"249.11-0ubuntu3": true, "250": false, "": false, "259": false} {
		t.Setenv("FAKE_VERSION", version+" ")
		u, err := unitStateOf("nagi-server")
		if err != nil {
			t.Fatal(err)
		}
		if err := u.checkInstalled(); (err == nil) != ok {
			t.Errorf("systemd %q：%v", version, err)
		}
	}
}

// 认得安装脚本现在和以前写的服务文件：直接执行脚本里写服务的那几个函数。
func TestInstallerUnits(t *testing.T) {
	api, err := os.ReadFile("../../internal/server/api/install.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(api), "\n"+nodeUnit+"UNIT\n") {
		t.Error("节点的服务文件和安装脚本写的不一样，installed 也要核对")
	}
	dir := t.TempDir()
	for _, c := range []struct{ vars, command string }{
		{"", "/usr/local/bin/nagi server --data-dir " + dir},
		{"PORT=28443", "/usr/local/bin/nagi server --data-dir " + dir + " --port 28443"},
		{"NO_AGENT=1", "/usr/local/bin/nagi server --data-dir " + dir + " --no-agent"},
		{"NO_AGENT=1 PORT=1 CODE=abc_-=+/x", "/usr/local/bin/nagi server --data-dir " + dir + " --port 1 --no-agent"},
	} {
		script := `set -eu; PORT= NO_AGENT= CODE= DATA_DIR=` + dir + ` UNIT=` + dir + `/unit BIN=/usr/local/bin/nagi; ` + c.vars + `
STANDBY_ENV="$DATA_DIR/standby.env"; systemctl() { :; }; fail() { exit 1; }
eval "$(sed -n '/^server_args() {/,/^}/p;/^write_standby_env() {/,/^}/p;/^write_unit() {/,/^}/p' ../../scripts/install.sh)"
write_unit "$CODE"`
		if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("%v：%s", err, out)
		}
		unit, _ := os.ReadFile(filepath.Join(dir, "unit"))
		if command, ok := installedCommand("nagi-server", string(unit)); !ok || command != c.command {
			t.Errorf("%q：%v，%q\n%s", c.vars, ok, command, unit)
		}
		// 以前的版本没有 EnvironmentFile 那一行。
		if command, ok := installedCommand("nagi-server", strings.Replace(string(unit), "[Service]\n\n", "[Service]\n", 1)); !ok || command != c.command {
			t.Errorf("以前的服务文件，%q：%v", c.vars, ok)
		}
		for _, bad := range []string{"Restart=always\nUser=x", "Restart=always\nExecStop=/bin/true", "Restart=no"} {
			if _, ok := installedCommand("nagi-server", strings.Replace(string(unit), "Restart=always", bad, 1)); ok {
				t.Errorf("不应该认得 %q", bad)
			}
		}
		if strings.Contains(c.vars, "CODE") {
			if err := os.WriteFile(filepath.Join(dir, "standby.env"), []byte("NAGI_STANDBY=x\nLD_PRELOAD=/x.so\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, ok := installedCommand("nagi-server", string(unit)); ok {
				t.Error("环境变量文件里有别的变量时不应该认得")
			}
		}
	}
}

// 只有 systemd 记下同意的那次运行按约定的退出码退出才算成功。
func TestCommitNeedsExitRecord(t *testing.T) {
	const old, next = 77, 78
	stopped, restarted := "ActiveState=inactive\nSubState=dead\nMainPID=0", fmt.Sprintf("ActiveState=active\nMainPID=%d\nInvocationID=run2", next)
	for _, c := range []struct {
		name, action, record, state string
		ok                          bool
	}{
		{"正常停止", "stop", "run1 exited 90", stopped, true},
		{"正常重启", "restart", "run1 exited 91", restarted, true},
		{"停止时崩溃，正要自动重启", "stop", "run1 killed KILL", stopped, false},
		{"停止时崩溃，已经自动重启", "stop", "run1 killed KILL", restarted, false},
		{"按 90 退出但又被启动", "stop", "run1 exited 90", restarted, false},
		{"重启时崩溃", "restart", "run1 killed KILL", restarted, false},
		{"重启时出错退出", "restart", "run1 exited 1", restarted, false},
		{"退出码是停止", "restart", "run1 exited 90", restarted, false},
		{"没有启动新的进程", "restart", "run1 exited 91", stopped, false},
		{"停止没有记录", "stop", "", stopped, false},
		{"重启没有记录", "restart", "", restarted, false},
		{"别的一次运行的记录", "restart", "run0 exited 91", restarted, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			set, _ := fakeSystemd(t)
			set("nagi-server", active(old))
			if _, err := installDropIn("nagi-server"); err != nil {
				t.Fatal(err)
			}
			_ = systemctl("daemon-reload")
			client, server := net.Pipe()
			defer client.Close()
			go func() {
				defer server.Close()
				_, _ = server.Read(make([]byte, 1024))
				if c.record != "" {
					_ = os.WriteFile(exitFile("nagi-server"), []byte(c.record+"\n"), 0o600)
				}
				set("nagi-server", c.state)
				_, _ = fmt.Fprintf(server, `{"version":1,"pid":%d,"approved":true}`+"\n", old)
			}()
			a := &approval{name: "nagi-server", pid: old, conn: client, dec: json.NewDecoder(client)}
			if err := a.commit(c.action); (err == nil) != c.ok {
				t.Errorf("%v", err)
			}
		})
	}
}

// 同意的进程自己以约定的退出码退出，命令不按服务名停止；它中途崩溃、systemd 启动了新进程时报告没有停止，不碰新进程。
func TestStopOnlyApprovedProcess(t *testing.T) {
	set, calls := fakeSystemd(t)
	launch := func() *exec.Cmd {
		t.Helper()
		cmd := exec.Command(os.Args[0])
		cmd.Env = append(os.Environ(), "NAGI_TEST_CONTROL="+controlDir)
		var out bytes.Buffer
		cmd.Stderr = &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, err := os.Stat(controlFile(cmd.Process.Pid)); err == nil {
				return cmd
			}
			if time.Now().After(deadline) {
				t.Fatalf("进程没有监听：%s", out.String())
			}
		}
	}
	// systemd 按退出码处理：stop 停住，restart 启动新的进程（用测试进程的进程号代表）。
	next := os.Getpid()
	manage := func(cmd *exec.Cmd) chan int {
		code := make(chan int, 1)
		pid := cmd.Process.Pid
		set("nagi-server", active(pid))
		go func() {
			_ = cmd.Wait()
			c := cmd.ProcessState.ExitCode()
			_ = os.WriteFile(exitFile("nagi-server"), []byte(exitRecord("run1", c)), 0o600)
			if c == exitStop {
				set("nagi-server", "ActiveState=inactive\nSubState=dead\nMainPID=0")
			} else {
				set("nagi-server", "ActiveState=inactive\nSubState=dead-before-auto-restart\nMainPID=0")
				time.Sleep(50 * time.Millisecond)
				set("nagi-server", active(next)+"\nInvocationID=run2")
			}
			code <- c
		}()
		return code
	}

	for _, c := range []struct {
		action string
		code   int
	}{{"stop", exitStop}, {"restart", exitRestart}} {
		cmd := launch()
		code := manage(cmd)
		// 没有确认就断开：许可作废，进程继续运行。
		a, err := askStop("nagi-server", cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		a.conn.Close()
		if err := runService(c.action); err != nil {
			t.Fatalf("%s：%v", c.action, err)
		}
		if got := <-code; got != c.code {
			t.Errorf("%s：退出码 %d，应该是 %d", c.action, got, c.code)
		}
	}

	cmd := launch()
	code := manage(cmd)
	a, err := askStop("nagi-server", cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	defer a.conn.Close()
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-code
	if err := a.commit("stop"); err == nil {
		t.Error("同意的进程崩溃后应该报告没有停止")
	}

	if got := calls(); strings.Contains(got, "stop") || strings.Contains(got, "restart") {
		t.Errorf("不应该按服务名停止：%q", got)
	}
}
