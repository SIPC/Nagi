//go:build linux

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// shellSession 是节点上的一个 shell。
type shellSession struct {
	cmd  *exec.Cmd
	pty  *os.File
	once sync.Once
	done chan struct{}
	code int
	// login：经 login 登录的，shell 在 login 的子会话里。
	login bool
	// exit 取经 login 登录的 shell 的退出码，用不了时为 nil。
	exit *shellExit
	// notice 是节点自己要显示的一行提示，第一次读时先交出去（只作为输出，不进 shell 的输入）。
	notice string
}

const shellPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// loginShell 找当前用户的登录 shell，没有时依次试 bash、sh。
func loginShell(u *user.User) string {
	if b, err := os.ReadFile("/etc/passwd"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Split(line, ":")
			if len(f) >= 7 && f[0] == u.Username && isExecutable(f[6]) && !strings.HasSuffix(f[6], "nologin") && !strings.HasSuffix(f[6], "false") {
				return f[6]
			}
		}
	}
	for _, s := range []string{"/bin/bash", "/usr/bin/bash", "/bin/sh"} {
		if isExecutable(s) {
			return s
		}
	}
	return "/bin/sh"
}

func isExecutable(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

var (
	scopeOnce sync.Once
	scopeArgs []string
)

// systemdScope 返回把 shell 放进单独 scope 的命令前缀，不可用时为空。
// 否则 shell 和节点进程在同一个 cgroup 里，systemctl restart nagi-agent 或者升级时，在 shell 里启动的 tmux 会被一起杀掉。
func systemdScope() []string {
	scopeOnce.Do(func() {
		if _, err := os.Stat("/run/systemd/system"); err != nil {
			return
		}
		run, err := exec.LookPath("systemd-run")
		if err != nil {
			return
		}
		args := []string{run, "--scope", "--quiet", "--collect", "--description=Nagi node shell", "--"}
		// 总线不通时 systemd-run 会直接失败，先试一次。
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		probe := exec.CommandContext(ctx, args[0], append(args[1:], "/bin/true")...)
		if probe.Run() == nil {
			scopeArgs = args
		}
	})
	return scopeArgs
}

// shellCommand 建一个节点上的 shell 命令：root 的登录 shell，放进单独的 scope，不继承节点进程的环境变量。
func shellCommand(ctx context.Context, cwd, term string, args ...string) *exec.Cmd {
	// 查不到用户时（容器里没有登记的 uid）照常打开，只是没有用户名和主目录。
	u, err := user.Current()
	if err != nil {
		u = &user.User{Username: strconv.Itoa(os.Getuid()), HomeDir: "/"}
	}
	shell := loginShell(u)
	lang := os.Getenv("LANG")
	if lang == "" {
		lang = "C.UTF-8"
	}
	argv := append(append(systemdScope(), shell), args...)
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = []string{
		"PATH=" + shellPath, "HOME=" + u.HomeDir, "USER=" + u.Username, "LOGNAME=" + u.Username, "SHELL=" + shell,
		"TERM=" + term, "LANG=" + lang, "NAGI_NODE_SHELL=1",
	}
	cmd.Dir = u.HomeDir
	if info, err := os.Stat(cwd); cwd != "" && filepath.IsAbs(cwd) && err == nil && info.IsDir() {
		cmd.Dir = cwd
	}
	return cmd
}

// loginPath 找系统的 login 程序。节点进程不是 root（login -f 要 root）或者没有 login 时为空。
func loginPath() string {
	if os.Geteuid() != 0 {
		return ""
	}
	for _, p := range []string{"/bin/login", "/usr/bin/login", "/usr/sbin/login", "/sbin/login"} {
		if isExecutable(p) {
			return p
		}
	}
	return ""
}

// loginCommand 经 login -f root 打开终端，和 SSH 登录一样走 PAM：/etc/environment、limits、登录会话、
// utmp/wtmp 和审计的登录 UID。-p 保留这里给的环境变量（TERM、LANG、NAGI_NODE_SHELL），PATH、HOME 这些由 login 设置；
// 不传 -h：Debian 没有 /etc/pam.d/remote，带 -h 时 PAM 退回 other，/etc/environment 又不生效了。
func loginCommand(login, term string) *exec.Cmd {
	lang := os.Getenv("LANG")
	if lang == "" {
		lang = "C.UTF-8"
	}
	argv := append(systemdScope(), login, "-p", "-f", "root")
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = []string{"TERM=" + term, "LANG=" + lang, "NAGI_NODE_SHELL=1"}
	cmd.Dir = "/"
	return cmd
}

// typeable：路径能否当作键盘输入交给 shell。要是合法的 UTF-8，并且没有 C0（含 \r、\n、Ctrl-U、Ctrl-W、ESC）、
// DEL 和 C1 控制字符：这些在 shell 解析之前就被终端的行规程或行编辑器解释，单引号挡不住。其余字符由 shellQuote 处理。
func typeable(p string) bool {
	if !utf8.ValidString(p) {
		return false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return false
		}
	}
	return true
}

// shellQuote 把路径写成 POSIX shell 的单引号字符串。
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// startShell 启动节点上的交互式 shell：有 login 时经 login 登录 root，否则直接启动 root 的登录 shell。
func startShell(cwd string, cols, rows uint16) (*shellSession, error) {
	if cols == 0 || rows == 0 {
		cols, rows = 80, 24
	}
	login := loginPath()
	var cmd *exec.Cmd
	var exit *shellExit
	if login != "" {
		exit = watchShellExit()
		cmd = loginCommand(login, "xterm-256color")
	} else {
		cmd = shellCommand(context.Background(), cwd, "xterm-256color", "-l")
	}
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		exit.stop()
		return nil, err
	}
	if exit != nil {
		exit.login.Store(int32(cmd.Process.Pid))
	}
	s := &shellSession{cmd: cmd, pty: f, done: make(chan struct{}), login: login != "", exit: exit}
	go func() {
		err := cmd.Wait()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			s.code = ee.ExitCode()
		} else if err != nil {
			s.code = -1
		}
		// login 正常退出时换成 shell 的退出码。shell 先于 login 退出，事件可能还在读的路上，最多等 0.5 秒。
		if exit != nil && err == nil {
			for range 25 {
				if code, ok := exit.result(); ok {
					s.code = code
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
		exit.stop()
		close(s.done)
	}()
	if s.login {
		// login 挂断终端（vhangup）时会清掉之前输入的内容，等 shell 拿到终端再交出去，用户和下面的 cd 输入的都不会丢。
		s.waitShell()
		// login 总是进主目录。要从别的目录打开时替用户输入一条 cd（前面加空格，HISTCONTROL=ignorespace 时不进历史），
		// 任何 shell 都认，终端里看得到这一行。
		if info, err := os.Stat(cwd); cwd != "" && filepath.IsAbs(cwd) && err == nil && info.IsDir() {
			if typeable(cwd) {
				_, _ = f.Write([]byte(" cd -- " + shellQuote(cwd) + "\n"))
			} else {
				// 输入的内容先经过终端的行规程和 readline，控制字符（Ctrl-U 清掉整行等）在 shell 解析之前就起作用了，
				// 单引号挡不住：容器能在自己的卷里建这样的目录，点「在此打开终端」就会以 root 执行目录名里的命令。所以不输入，留在主目录。
				s.notice = "nagi: 目录名含控制字符，已留在主目录\r\n"
			}
		}
	}
	return s, nil
}

// waitShell 等 shell 拿到终端，最多等 10 秒：util-linux 和 shadow 的 login 挂断终端以后另起一个进程运行 shell，
// 终端的前台进程组随之换掉；BusyBox 的 login 直接换成 shell，进程名不再是 login。
// 期间 login 的输出（MOTD）留在 PTY 里，之后照常读出、录制。
func (s *shellSession) waitShell() {
	conn, err := s.pty.SyscallConn()
	if err != nil {
		return
	}
	pid := s.cmd.Process.Pid
	comm := fmt.Sprintf("/proc/%d/comm", pid)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		pgrp := 0
		_ = conn.Control(func(fd uintptr) { pgrp, _ = unix.IoctlGetInt(int(fd), unix.TIOCGPGRP) })
		if pgrp > 0 && pgrp != pid {
			// shell 是 login 的子进程，也是终端的前台进程组的组长。
			if s.exit != nil {
				s.exit.shell.Store(int32(pgrp))
			}
			return
		}
		// 用 systemd-run 时进程先是 systemd-run，再换成 login。
		if b, err := os.ReadFile(comm); err == nil {
			if name := strings.TrimSpace(string(b)); name != "login" && name != "systemd-run" {
				return
			}
		}
		select {
		case <-s.done:
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Read 读终端的输出。login 登录时会挂断终端再重新打开（vhangup），这一瞬间没有进程打开终端，读会返回 EIO，
// 这时 shell 还没起来，所以只要进程还在就接着读；进程结束了才把错误交出去。
func (s *shellSession) Read(p []byte) (int, error) {
	if s.notice != "" {
		n := copy(p, s.notice)
		s.notice = s.notice[n:]
		return n, nil
	}
	for {
		n, err := s.pty.Read(p)
		if err == nil || n > 0 || errors.Is(err, os.ErrClosed) {
			return n, err
		}
		select {
		case <-s.done:
			return n, err
		case <-time.After(20 * time.Millisecond):
		}
	}
}
func (s *shellSession) Write(p []byte) (int, error) { return s.pty.Write(p) }

func (s *shellSession) Resize(cols, rows uint16) {
	if cols > 0 && rows > 0 {
		_ = pty.Setsize(s.pty, &pty.Winsize{Cols: cols, Rows: rows})
	}
}

// Wait 等 shell 结束，返回退出码。读到 PTY 结束时 shell 通常已经退出了，再多等也没有意义。
func (s *shellSession) Wait() int {
	select {
	case <-s.done:
		return s.code
	case <-time.After(3 * time.Second):
		return -1
	}
}

// Close 结束 shell：关掉 PTY，内核向 shell 和前台进程组发 SIGHUP（和 SSH 断开一样），3 秒没退就强制结束。
// 用 tmux、nohup、disown 放到后台的进程留着；shell 收到 SIGHUP 时会结束它的普通后台任务。
//
// 经 login 登录时不再给 login 发 SIGHUP：login 会马上把它转给 shell 的进程组，shell 来不及把挂断转给后台任务就被结束了，
// 后台任务反而留了下来。3 秒没退时才让 login 转发，再过 1 秒强制结束 login，shell 随之失去终端。
// 直接启动时 shell 自己就是进程组的头，照旧给整个进程组发一次。
func (s *shellSession) Close() {
	s.once.Do(func() {
		// 关 PTY 时内核先叫醒在读终端的 shell，再给会话首进程（shell）发 SIGHUP。负载高时 shell 可能先读到 EOF，
		// 当作 exit 正常退出，不挂断后台任务（纯 bash 在 PTY 里关主端也会这样）。所以先给会话首进程发 SIGHUP，等它挂断后台任务、
		// 退出（终端不再属于这个会话）再关 PTY：bash 挂断后台任务时再收到 SIGHUP 会立刻退出，剩下的任务就留下了。
		// bash 在显示提示符、还没进入 readline 的一瞬间收到 SIGHUP 时只记下来，接着一直等输入；这时它睡着、
		// 没有待处理的 SIGHUP，还没开始挂断，再发一次就会处理。最多等 1 秒，之后照常关 PTY。
		if conn, err := s.pty.SyscallConn(); err == nil {
			session := func() (sid int) {
				_ = conn.Control(func(fd uintptr) { sid, _ = unix.IoctlGetInt(int(fd), unix.TIOCGSID) })
				return sid
			}
			if sid := session(); sid > 1 && syscall.Kill(sid, syscall.SIGHUP) == nil {
				for i := 1; i <= 100 && session() == sid; i++ {
					time.Sleep(10 * time.Millisecond)
					if i%20 == 0 && waitingIdle(sid) {
						_ = syscall.Kill(sid, syscall.SIGHUP)
					}
				}
			}
		}
		_ = s.pty.Close()
		pid := s.cmd.Process.Pid
		if !s.login {
			_ = syscall.Kill(-pid, syscall.SIGHUP)
		}
		go func() {
			select {
			case <-s.done:
				return
			case <-time.After(3 * time.Second):
			}
			if s.login {
				_ = syscall.Kill(pid, syscall.SIGHUP)
				select {
				case <-s.done:
					return
				case <-time.After(time.Second):
				}
				// shell 是 login 的子进程，自成一个进程组。
				if b, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", pid, pid)); err == nil {
					for _, c := range strings.Fields(string(b)) {
						if child, err := strconv.Atoi(c); err == nil {
							_ = syscall.Kill(-child, syscall.SIGKILL)
						}
					}
				}
			}
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}()
	})
}

// waitingIdle：进程睡着，并且没有待处理的 SIGHUP。
func waitingIdle(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return false
	}
	sleeping, hup := false, false
	for _, l := range strings.Split(string(b), "\n") {
		k, v, _ := strings.Cut(l, ":")
		v = strings.TrimSpace(v)
		switch k {
		case "State":
			sleeping = strings.HasPrefix(v, "S")
		case "SigPnd", "ShdPnd":
			if n, err := strconv.ParseUint(v, 16, 64); err == nil && n&1 != 0 {
				hup = true
			}
		}
	}
	return sleeping && !hup
}

// runNodeCommand 在节点上执行一条命令（MCP 的 node_exec）：shell -lc，stdout 和 stderr 合在一起交给 out，没有输入。
// ctx 结束时杀掉整个进程组（包括命令启动的子进程），返回 -1。
func runNodeCommand(ctx context.Context, cwd, command string, out io.Writer) int {
	cmd := shellCommand(ctx, cwd, "dumb", "-lc", command)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	// 后台进程拿着输出不放时，不要一直等。
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	var ee *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return -1
	case errors.As(err, &ee):
		return ee.ExitCode()
	case err != nil:
		fmt.Fprintf(out, "nagi: %v\n", err)
		return -1
	}
	return 0
}
