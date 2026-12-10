//go:build linux

package agent

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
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
	s, err := startShell(dir, "", 100, 30)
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
	s, err := startShell("/no/such/dir", "", 80, 24)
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
	s, err := startShell("", "", 80, 24)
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
	// 经 login 登录时 login 自己总是以 0 退出，退出码要取 shell 的（和 SSH 一样）。
	code := s.Wait()
	// 进程事件里是主机的进程号，不在主机的 PID 命名空间里（容器）时拿不到。
	if s.login && code == 0 {
		if _, err := os.Stat("/proc/net/connector"); err != nil || s.exit == nil || !initPIDNamespace() {
			t.Skip("没有主机的进程事件，拿不到 shell 的退出码")
		}
	}
	if code != 7 {
		t.Fatalf("退出码 %d", code)
	}
}

// H1：起始目录是替用户输入的一行，先经过终端的行规程和行编辑器，控制字符在 shell 解析之前就起作用，单引号挡不住。
// 容器能在自己的卷里建任意名字的目录，所以目录名里有控制字符时不能输入，留在主目录并提示。
func TestShellCwdWithControlCharsNotTyped(t *testing.T) {
	if loginPath() == "" {
		t.Skip("不经 login 时起始目录不靠输入")
	}
	base := t.TempDir()
	// 目录名里不能有 /，命令用 cd 到 base 再 touch 一个相对路径的文件。
	marker := filepath.Join(base, "PWNED")
	for i, ctl := range []string{"\x15", "\r", "\n", "\x17", "\x1b", "\x03", "\x7f", "\u0085"} {
		dir := filepath.Join(base, fmt.Sprintf("x%d%scd ..;touch PWNED #", i, ctl))
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		s, err := startShell(dir, "", 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write([]byte("echo \"cwd=$PWD\"; echo DO''NE\n")); err != nil {
			t.Fatal(err)
		}
		out := readUntil(t, s, "DONE")
		s.Close()
		time.Sleep(200 * time.Millisecond)
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("%q：目录名里的命令被执行了：%q", ctl, out)
		}
		if strings.Contains(out, " cd -- ") || !strings.Contains(out, "cwd=/root") {
			t.Errorf("%q：不该输入 cd，应该留在主目录：%q", ctl, out)
		}
		if !strings.Contains(out, "目录名含控制字符，已留在主目录") {
			t.Errorf("%q：没有提示：%q", ctl, out)
		}
	}
}

func TestTypeable(t *testing.T) {
	for p, want := range map[string]bool{
		"/srv/nagi/shop/api":      true,
		"/tmp/it's here":          true,
		"/tmp/$(id);`x`\"y\"|&<>": true, // shell 的特殊字符由单引号挡住
		"/tmp/中文 目录":              true,
		"/tmp/a\x15b":             false,
		"/tmp/a\rb":               false,
		"/tmp/a\x1b[200~b":        false,
		"/tmp/a\x7fb":             false,
		"/tmp/a\u009bb":           false,
		"/tmp/a\xffb":             false,
	} {
		if got := typeable(p); got != want {
			t.Errorf("typeable(%q) = %v", p, got)
		}
	}
}

// 连接断开时，shell 里正在跑的前台命令也要结束。
func TestShellCloseKillsForeground(t *testing.T) {
	s, err := startShell("", "", 80, 24)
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
	// 用到 bash 的 disown 和任务控制。
	if u, err := user.Current(); err != nil || !strings.HasSuffix(loginShell(u), "bash") {
		t.Skip("登录 shell 不是 bash")
	}
	t.Cleanup(func() { _ = exec.Command("pkill", "-f", "^sleep 30[0-9][0-9]$").Run() })
	alive := func(arg string) bool { return exec.Command("pgrep", "-f", "^sleep "+arg+"$").Run() == nil }
	for i := range 4 {
		job, kept, nohup := fmt.Sprint(3000+i*10+1), fmt.Sprint(3000+i*10+2), fmt.Sprint(3000+i*10+3)
		s, err := startShell("", "", 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Write([]byte("sleep " + kept + " & disown; nohup sleep " + nohup + " >/dev/null 2>&1 &\nsleep " + job + " &\nsleep 0.3; echo STAR''TED\n")); err != nil {
			t.Fatal(err)
		}
		out := readUntil(t, s, "STARTED")
		// 等 shell 回到提示符（readline 开始读输入时打开括号粘贴 \x1b[?2004h）再断开，和人断开时一样。
		// bash 刚执行完命令、还在跑 PROMPT_COMMAND 时被挂断，会来不及挂断后台任务：纯 bash 在 PTY 里关掉主端也是这样，
		// 和 Nagi 无关，systemd 的 OSC 3008 提示符钩子（Ubuntu 26.04）让这段时间变长，测试紧接着断开就会撞上。
		if i := strings.Index(out, "STARTED\r\n"); i < 0 || !strings.Contains(out[i:], "\x1b[?2004h") {
			out += readUntil(t, s, "\x1b[?2004h")
		}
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
	s, err := startShell(dir, "", 80, 24)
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

// 用户名直接交给 login：以 - 开头会被当成选项（-f、-h、-p），带空白、控制字符、引号的会混进 PAM 和日志。
// 这些都要在查 /etc/passwd 之前拒绝，不能因为节点上恰好没有这个用户才拒绝。
func TestShellUserRejectsBadNames(t *testing.T) {
	for _, name := range []string{
		"-froot", "-f", "--", "-h", ".hidden", "a b", "a\tb", "ink\n", "ink\x00root", "ink;id", "$(id)", "`id`",
		"a/b", "../root", "ink$", "x\x1b[31m", "用户", strings.Repeat("a", 33), " root", "root ",
	} {
		_, err := checkShellUser(name)
		var bad badShellUser
		if !errors.As(err, &bad) || !strings.Contains(err.Error(), "用户名只能用") {
			t.Errorf("%q：应该按用户名不合规拒绝，得到 %v", name, err)
		}
	}
	for _, name := range []string{"", "root"} {
		if got, err := checkShellUser(name); err != nil || got != "root" {
			t.Errorf("%q：应该是 root，得到 %q %v", name, got, err)
		}
	}
}

// 不存在的用户、不能登录的系统用户（nologin）：拒绝并说明原因，不退回 root。
func TestShellUserMustExistAndLogIn(t *testing.T) {
	if _, err := checkShellUser("nagi-no-such-user"); err == nil || !strings.Contains(err.Error(), "节点上没有用户 nagi-no-such-user") {
		t.Errorf("不存在的用户：%v", err)
	}
	// 找一个 shell 不能登录的系统用户（Debian 的 daemon、bin 都是 nologin）。
	b, _ := os.ReadFile("/etc/passwd")
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Split(line, ":")
		if len(f) >= 7 && f[0] != "root" && shellUserRe.MatchString(f[0]) && strings.HasSuffix(f[6], "nologin") {
			if _, err := checkShellUser(f[0]); err == nil || !strings.Contains(err.Error(), "不能登录") {
				t.Errorf("%s（%s）：应该拒绝，得到 %v", f[0], f[6], err)
			}
			if slices.Contains(mustShellUsers(t), f[0]) {
				t.Errorf("%s 不能登录，不该出现在可选的用户里", f[0])
			}
			break
		}
	}
	if s, err := startShell("", "nagi-no-such-user", 80, 24); err == nil {
		s.Close()
		t.Fatal("不存在的用户也打开了终端")
	}
}

func mustShellUsers(t *testing.T) []string {
	users, reason := shellUsers()
	if reason != "" {
		t.Skip(reason)
	}
	return users
}

// 选普通用户：和 ssh 这个用户登录一样，id、HOME、USER、主目录、自己的 .profile 都是这个用户的，
// 读不了 root 才能读的文件，写不了 /root，NAGI_NODE_SHELL 照旧。要 root 和 login，测试里临时建一个用户。
func TestShellAsUser(t *testing.T) {
	if loginPath() == "" {
		t.Skip("不是 root 或者没有 login")
	}
	if _, err := exec.LookPath("useradd"); err != nil {
		t.Skip("没有 useradd")
	}
	name := "nagi-t-user"
	_ = exec.Command("userdel", "-r", name).Run()
	if out, err := exec.Command("useradd", "-m", "-u", "4321", "-s", "/bin/bash", name).CombinedOutput(); err != nil {
		t.Fatalf("useradd：%v %s", err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("pkill", "-KILL", "-u", name).Run()
		_ = exec.Command("userdel", "-r", name).Run()
	})
	home := "/home/" + name
	// 用户自己的登录脚本要被读到（和截图里 ink 的 .bashrc 加载 clashctl 是同一件事）。
	if err := os.WriteFile(home+"/.profile", []byte("export NAGI_T_PROFILE=mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(mustShellUsers(t), name) {
		t.Errorf("可选的用户里应该有 %s：%v", name, mustShellUsers(t))
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s3cret"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 从 /tmp 下的目录打开：照旧替用户输入 cd。
	dir, err := os.MkdirTemp("", "nagi-t-cwd-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	_ = os.Chmod(dir, 0o755)
	s, err := startShell(dir, name, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cmd := "echo \"id=$(id -u):$(id -g) user=$USER logname=$LOGNAME home=$HOME cwd=$PWD mark=$NAGI_NODE_SHELL profile=$NAGI_T_PROFILE\"; " +
		"cat " + secret + " >/dev/null 2>&1 && echo READ=yes || echo READ=no; touch /root/nagi-t 2>/dev/null && echo ROOTW=yes || echo ROOTW=no; echo DO''NE\n"
	if _, err := s.Write([]byte(cmd)); err != nil {
		t.Fatal(err)
	}
	out := readUntil(t, s, "DONE")
	for _, want := range []string{"id=4321:", "user=" + name + " ", "logname=" + name + " ", "home=" + home + " ", "cwd=" + dir + " ", "mark=1 ", "profile=mine", "READ=no", "ROOTW=no"} {
		if !strings.Contains(out, want) {
			t.Errorf("没有 %q：%q", want, out)
		}
	}
	_ = os.Remove("/root/nagi-t")
	// 登录记录里是这个用户（utmp，和 SSH 一样 who 看得到）。
	if w, err := exec.Command("who").Output(); err == nil && len(w) > 0 && !strings.Contains(string(w), name) {
		t.Errorf("who 里没有 %s：%q", name, w)
	}
}

// 退回原来的方式（节点进程不是 root、没有 login）时没有办法切换用户：选了别的用户要拒绝，不能悄悄以 root（节点进程的用户）打开。
func TestShellUserWithoutLogin(t *testing.T) {
	if loginPath() != "" {
		t.Skip("有 login，不走退回的方式")
	}
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	if users, reason := shellUsers(); reason == "" || users != nil {
		t.Errorf("没有 login 时不该能选用户：%v %q", users, reason)
	}
	// 用一个确实存在、能登录的用户（当前用户自己，或者 /etc/passwd 里第一个能登录的），确认拒绝的原因是不能切换，而不是用户不存在。
	name := u.Username
	if name == "root" || !shellUserRe.MatchString(name) {
		t.Skip("当前用户是 root 或名字不合规")
	}
	s, err := startShell("", name, 80, 24)
	if err == nil {
		s.Close()
		t.Fatal("不经 login 时不该能选用户")
	}
	var unsupported errShellUserUnsupported
	if !errors.As(err, &unsupported) {
		t.Errorf("应该说明不能切换用户：%v", err)
	}
}
