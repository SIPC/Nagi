//go:build linux

package agent

import (
	"bytes"
	"fmt"
	"os/exec"
	"os/user"
	"strings"
	"testing"
	"time"
)

// readUntil 读 shell 的输出，直到出现 want。
func readUntil(t *testing.T, s *shellSession, want string) string {
	t.Helper()
	var out bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, err := s.Read(buf)
			out.Write(buf[:n])
			if err != nil || strings.Contains(out.String(), want) {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("等不到 %q，输出：%q", want, out.String())
	}
	return out.String()
}

func TestShellEnvAndCwd(t *testing.T) {
	t.Setenv("NAGI_SECRET_TEST", "leak")
	dir := t.TempDir()
	s, err := startShell(dir, 100, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Write([]byte("printf 'cwd=%s secret=[%s] mark=%s size=%s\\n' \"$PWD\" \"$NAGI_SECRET_TEST\" \"$NAGI_NODE_SHELL\" \"$(stty size)\"; echo DO''NE\n")); err != nil {
		t.Fatal(err)
	}
	out := readUntil(t, s, "DONE")
	if !strings.Contains(out, "cwd="+dir) {
		t.Errorf("起始目录不对：%q", out)
	}
	if !strings.Contains(out, "secret=[]") {
		t.Errorf("不该继承节点进程的环境变量：%q", out)
	}
	if !strings.Contains(out, "mark=1") {
		t.Errorf("没有 NAGI_NODE_SHELL：%q", out)
	}
	if !strings.Contains(out, "size=30 100") {
		t.Errorf("窗口大小不对：%q", out)
	}
}

func TestShellBadCwdFallsBackToHome(t *testing.T) {
	s, err := startShell("/no/such/dir", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Write([]byte("pwd; echo DO''NE\n")); err != nil {
		t.Fatal(err)
	}
	// 查不到用户时，startShell 用 / 作为主目录。
	home := "/"
	if u, err := user.Current(); err == nil {
		home = u.HomeDir
	}
	if out := readUntil(t, s, "DONE"); !strings.Contains(out, home) {
		t.Errorf("应该回到主目录 %s：%q", home, out)
	}
}

func TestShellExitCode(t *testing.T) {
	s, err := startShell("", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Write([]byte("exit 7\n")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4096)
	for {
		if _, err := s.Read(buf); err != nil {
			break
		}
	}
	// 经 login 登录时拿不到 shell 的退出码：shell 是 login 的子进程，util-linux 的 login 总是以 0 退出。
	if code := s.Wait(); code != 7 && !(s.login && code == 0) {
		t.Fatalf("退出码 %d", code)
	}
}

// 连接断开时，shell 里正在跑的前台命令也要结束。
func TestShellCloseKillsForeground(t *testing.T) {
	s, err := startShell("", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write([]byte("sleep 300\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	s.Close()
	select {
	case <-s.done:
	case <-time.After(6 * time.Second):
		t.Fatal("shell 没有结束")
	}
}

// 断开时和 SSH 一样：shell 的普通后台任务随挂断结束，disown、nohup 的留下。
// 经 login 时如果再给 login 发 SIGHUP，login 会抢先结束 shell，普通后台任务常常留下来（时序相关，所以试几次）。
func TestShellCloseLikeSSH(t *testing.T) {
	t.Cleanup(func() { _ = exec.Command("pkill", "-f", "^sleep 30[0-9][0-9]$").Run() })
	alive := func(arg string) bool { return exec.Command("pgrep", "-f", "^sleep "+arg+"$").Run() == nil }
	for i := range 4 {
		job, kept, nohup := fmt.Sprint(3000+i*10+1), fmt.Sprint(3000+i*10+2), fmt.Sprint(3000+i*10+3)
		s, err := startShell("", 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write([]byte("sleep " + kept + " & disown; nohup sleep " + nohup + " >/dev/null 2>&1 &\nsleep " + job + " &\nsleep 0.3; echo STAR''TED\n")); err != nil {
			t.Fatal(err)
		}
		out := readUntil(t, s, "STARTED")
		s.Close()
		select {
		case <-s.done:
		case <-time.After(6 * time.Second):
			t.Fatal("shell 没有结束")
		}
		time.Sleep(300 * time.Millisecond)
		if alive(job) {
			t.Fatalf("第 %d 次：普通的后台任务应该随挂断结束：%q", i+1, out)
		}
		if !alive(kept) || !alive(nohup) {
			t.Fatalf("第 %d 次：disown、nohup 的进程应该留下：%q", i+1, out)
		}
	}
}

// 节点进程是 root、系统有 login 时经 login 登录：PATH、HOME 由 login 设置，NAGI_NODE_SHELL 和起始目录照旧，
// 登录时清掉的输入不会丢（startShell 返回后马上输入也能执行）。
func TestShellViaLogin(t *testing.T) {
	if loginPath() == "" {
		t.Skip("不是 root 或者没有 login")
	}
	dir := t.TempDir()
	s, err := startShell(dir, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.login {
		t.Fatal("应该经 login 登录")
	}
	if _, err := s.Write([]byte("echo \"cwd=$PWD mark=$NAGI_NODE_SHELL user=$(id -un) home=$HOME\"; echo DO''NE\n")); err != nil {
		t.Fatal(err)
	}
	out := readUntil(t, s, "DONE")
	for _, want := range []string{"cwd=" + dir + " ", "mark=1 ", "user=root ", "home=/root"} {
		if !strings.Contains(out, want) {
			t.Errorf("没有 %q：%q", want, out)
		}
	}
}

func TestShellQuote(t *testing.T) {
	if got := shellQuote("/tmp/it's here"); got != `'/tmp/it'\''s here'` {
		t.Fatal(got)
	}
}

func TestNodeAccessSwitch(t *testing.T) {
	dir := t.TempDir()
	if NodeAccessDisabled(dir) {
		t.Fatal("默认打开")
	}
	if err := SetNodeAccess(dir, false); err != nil {
		t.Fatal(err)
	}
	if !NodeAccessDisabled(dir) {
		t.Fatal("应该已关闭")
	}
	if err := SetNodeAccess(dir, true); err != nil {
		t.Fatal(err)
	}
	if err := SetNodeAccess(dir, true); err != nil {
		t.Fatal("重复打开不算错：", err)
	}
	if NodeAccessDisabled(dir) {
		t.Fatal("应该已打开")
	}
}
