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

// fakeSystemd 准备一个假的 systemctl，返回设置服务状态（systemctl show 的输出）和读取其他动作的函数。没设置过的服务是没安装。
func fakeSystemd(t *testing.T) (set func(unit, state string), calls func() string) {
	if os.Geteuid() != 0 {
		t.Skip("需要 root")
	}
	dir := t.TempDir()
	script := `#!/bin/sh
cd "` + dir + `"
if [ "$1" != show ]; then echo "$@" >>calls; exit; fi
cat "$2.state" 2>/dev/null || printf 'LoadState=not-found\nActiveState=inactive\nMainPID=0\n'
`
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	oldControl, oldSystemd, oldSettle, oldPoll := controlDir, systemdDir, settle, pollEvery
	controlDir, systemdDir, settle, pollEvery = dir, dir, 0, 10*time.Millisecond
	t.Cleanup(func() { controlDir, systemdDir, settle, pollEvery = oldControl, oldSystemd, oldSettle, oldPoll })
	set = func(unit, state string) {
		tmp := filepath.Join(dir, "tmp")
		// 后面的同名设置覆盖前面的，用例可以改掉 drop-in 的配置。
		conf := "LoadState=loaded\nInvocationID=run1\nSuccessExitStatus=90 91\nRestartPreventExitStatus=90\nRestartForceExitStatus=91\nExecStopPost={ " + exitFile(unit) + " }\n"
		if err := os.WriteFile(tmp, []byte(conf+strings.ReplaceAll(state, " ", "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(dir, unit+".state")); err != nil {
			t.Fatal(err)
		}
	}
	return set, func() string {
		b, _ := os.ReadFile(filepath.Join(dir, "calls"))
		return strings.TrimSpace(string(b))
	}
}

func active(pid int) string { return fmt.Sprintf("ActiveState=active MainPID=%d", pid) }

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

// 退出设置被别的 drop-in 改掉时，不去问进程，也不停止。
func TestStopChecksEffectiveUnit(t *testing.T) {
	for _, conf := range []string{
		"SuccessExitStatus=90", "RestartPreventExitStatus=", "RestartPreventExitStatus=90\t91", "RestartForceExitStatus=", "RestartForceExitStatus=90\t91", "InvocationID=", "RemainAfterExit=yes",
	} {
		for _, action := range []string{"stop", "restart"} {
			set, _ := fakeSystemd(t)
			set("nagi-server", active(4242)+" "+conf)
			if err := runService(action); err == nil || !strings.Contains(err.Error(), "systemctl cat nagi-server") {
				t.Errorf("%s，%s：%v", action, conf, err)
			}
		}
	}
	if err := (unitState{invocation: "run1", success: []string{"90", "91"}, prevent: []string{"90"}, force: []string{"91"}}).checkUnit("nagi-server"); err == nil {
		t.Error("没有 ExecStopPost 时应该拒绝")
	}
}

// 服务退出会连带停掉别的服务或整台机器时，不停止；启动会停掉正在运行的另一个服务时，不启动。
func TestStopDoesNotSpread(t *testing.T) {
	for _, conf := range []string{
		"BoundBy=nagi-agent.service", "RequiredBy=x.service", "RequisiteOf=x.service", "ConsistsOf=x.service", "PropagatesStopTo=x.service", "OnSuccess=x.service", "SuccessAction=reboot",
	} {
		for _, action := range []string{"stop", "restart"} {
			set, _ := fakeSystemd(t)
			set("nagi-server", active(4242)+" SuccessAction=none "+conf)
			if err := runService(action, "server"); err == nil || !strings.Contains(err.Error(), conf) {
				t.Errorf("%s，%s：%v", action, conf, err)
			}
		}
	}
	for _, c := range []struct{ server, agent string }{
		{active(4243) + " Conflicts=nagi-agent.service", active(4242)},
		{active(4243) + " ConflictedBy=nagi-agent.service", active(4242)},
		{active(4243), active(4242) + " StopWhenUnneeded=yes"},
	} {
		for _, action := range []string{"start", "stop", "restart"} {
			set, calls := fakeSystemd(t)
			set("nagi-server", c.server)
			set("nagi-agent", c.agent)
			if err := runService(action, "server"); err == nil || !strings.Contains(err.Error(), "StopWhenUnneeded") || strings.Contains(calls(), "start") {
				t.Errorf("%s，%v：%v，%q", action, c, err, calls())
			}
		}
	}
	for _, action := range []string{"start", "restart"} {
		set, calls := fakeSystemd(t)
		set("nagi-server", "ActiveState=inactive MainPID=0 Conflicts=nagi-agent.service")
		set("nagi-agent", active(4242))
		if err := runService(action, "server"); err == nil || strings.Contains(calls(), "start") {
			t.Errorf("%s：%v，%q", action, err, calls())
		}
	}
}

// 只有 systemd 记下同意的那次运行按约定的退出码退出才算成功。
func TestCommitNeedsExitRecord(t *testing.T) {
	const old, next = 77, 78
	stopped, restarted := "ActiveState=inactive MainPID=0", fmt.Sprintf("ActiveState=active MainPID=%d InvocationID=run2", next)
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
				set("nagi-server", "ActiveState=inactive SubState=dead MainPID=0")
			} else {
				set("nagi-server", "ActiveState=inactive SubState=dead-before-auto-restart MainPID=0")
				time.Sleep(50 * time.Millisecond)
				set("nagi-server", active(next)+" InvocationID=run2")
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
