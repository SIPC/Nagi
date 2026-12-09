//go:build linux

package agent

import (
	"encoding/binary"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// shellExit 取经 login 登录的 shell 的退出码。login 等 shell 时丢掉了退出码，自己总是以 0 退出，
// SSH 却会把 shell 的退出码交给客户端。所以经内核的进程事件（proc connector）看 login 的子进程退出：
// 只认父进程是这个 login 的退出事件（login 只启动 shell 一个子进程），其他进程的事件读到就丢。
// 要 CAP_NET_ADMIN 和主机的网络命名空间；用不了（例如节点跑在容器里）时没有退出码，照旧报 login 的。
type shellExit struct {
	fd     int
	login  atomic.Int32 // login 的进程号，启动以后才设
	shell  atomic.Int32 // shell 的进程号，shell 拿到终端以后才设
	done   atomic.Bool
	mu     sync.Mutex
	code   int
	got    bool
	closed sync.Once
}

const (
	cnIdxProc         = 1
	procCnMcastListen = 1
	procCnMcastIgnore = 2
	procEventExit     = 0x80000000
	cnMsgLen          = 20 // nlmsgHdrLen 在 conns.go
)

// watchShellExit 在启动 login 之前订阅进程事件，免得 shell 很快退出时错过。用不了时返回 nil。
func watchShellExit() *shellExit {
	// 事件里的进程号是主机上的，在别的 PID 命名空间里（节点跑在容器里）对不上，不用。
	if !initPIDNamespace() {
		return nil
	}
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, unix.NETLINK_CONNECTOR)
	if err != nil {
		return nil
	}
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: cnIdxProc}); err != nil {
		unix.Close(fd)
		return nil
	}
	if err := sendMcast(fd, procCnMcastListen); err != nil {
		unix.Close(fd)
		return nil
	}
	// 关掉 fd 叫不醒阻塞在 recvfrom 里的协程，所以读设超时，每次醒来看一下是否已经 stop。
	_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Usec: 500000})
	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, 1<<20)
	w := &shellExit{fd: fd}
	go w.read()
	return w
}

// initPIDNamespace：是否在主机的 PID 命名空间里。内核线程 kthreadd 是主机上的 2 号进程，容器里看不到它；
// NSpid 在嵌套的命名空间里（例如 Docker Desktop 的虚拟机）也只有一项，看不出来。
func initPIDNamespace() bool {
	b, err := os.ReadFile("/proc/2/comm")
	return err == nil && strings.TrimSpace(string(b)) == "kthreadd"
}

// sendMcast 发订阅或退订：nlmsghdr、cn_msg（idx=val=CN_IDX_PROC）、4 字节的操作。
func sendMcast(fd int, op uint32) error {
	b := make([]byte, nlmsgHdrLen+cnMsgLen+4)
	le := binary.NativeEndian
	le.PutUint32(b[0:], uint32(len(b)))  // nlmsg_len
	le.PutUint16(b[4:], unix.NLMSG_DONE) // nlmsg_type
	le.PutUint32(b[16:], cnIdxProc)      // cb_id.idx
	le.PutUint32(b[20:], cnIdxProc)      // cb_id.val
	le.PutUint16(b[32:], 4)              // len
	le.PutUint32(b[36:], op)
	return unix.Sendto(fd, b, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK})
}

// read 读事件直到 Close。proc_event 在 nlmsghdr 和 cn_msg 之后：
// what 在 0，退出事件的 exit_code 在 24（wait 的状态值），parent_tgid 在 36。
func (w *shellExit) read() {
	buf := make([]byte, 64*1024)
	le := binary.NativeEndian
	for {
		if w.done.Load() {
			return
		}
		n, _, err := unix.Recvfrom(w.fd, buf, 0)
		if err == unix.ENOBUFS || err == unix.EINTR || err == unix.EAGAIN {
			continue // 事件太多时内核丢了一些，接着读
		}
		if err != nil || n == 0 {
			return
		}
		// 一个数据报可能有几条消息。
		for off := 0; off+nlmsgHdrLen <= n; {
			l := int(le.Uint32(buf[off:]))
			if l < nlmsgHdrLen || off+l > n {
				break
			}
			if l >= nlmsgHdrLen+cnMsgLen {
				w.event(buf[off+nlmsgHdrLen+cnMsgLen : off+l])
			}
			off += (l + 3) &^ 3
		}
	}
}

// event 处理一条 proc_event：只要父进程是 login 的退出事件。
func (w *shellExit) event(ev []byte) {
	le := binary.NativeEndian
	if len(ev) < 40 || le.Uint32(ev[0:]) != procEventExit {
		return
	}
	// 进程号要和 login、shell 都对上：PID 命名空间不是主机的（节点在容器里，有的内核在 NSpid 里看不出来）时，
	// 事件里主机的进程号可能恰好等于 login 的，再核对 shell 才不会拿到别的进程的退出码。
	login, shell := w.login.Load(), w.shell.Load()
	if login == 0 || shell == 0 || int32(le.Uint32(ev[36:])) != login || int32(le.Uint32(ev[20:])) != shell {
		return
	}
	status := unix.WaitStatus(le.Uint32(ev[24:]))
	w.mu.Lock()
	defer w.mu.Unlock()
	// 和直接启动 shell 时一样（exec.ExitError.ExitCode）：正常退出是退出码，被信号结束是 -1。
	w.code, w.got = -1, true
	if status.Exited() {
		w.code = status.ExitStatus()
	}
}

// result 返回 shell 的退出码；没看到（用不了、事件被内核丢了）时 ok 为 false。
func (w *shellExit) result() (code int, ok bool) {
	if w == nil {
		return 0, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.code, w.got
}

// stop 退订并关掉，读事件的协程随之结束。
func (w *shellExit) stop() {
	if w == nil {
		return
	}
	w.closed.Do(func() {
		w.done.Store(true)
		_ = sendMcast(w.fd, procCnMcastIgnore)
		// 读的协程最多 0.5 秒后醒来退出，之后再关 fd，免得 fd 号被别处重用后还在读它。
		go func() {
			time.Sleep(time.Second)
			_ = unix.Close(w.fd)
		}()
	})
}
