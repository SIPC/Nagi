package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/SIPC/nagi/internal/agent"
	"github.com/SIPC/nagi/internal/pkg/release"
)

// nagi stop、nagi restart 不让 systemd 按服务名停止：检查完到真正停止之间，进程可能崩溃后由 systemd 重新启动，
// 停掉的就是没有检查过的新进程。改成由同意停止的那个进程自己退出，退出码告诉 systemd 要不要再启动它：
//  1. 命令按服务的主进程号连接 controlDir 里的 unix socket，进程检查后回答，只有 approved 为 true 才算同意。
//  2. 命令在同一个连接上发 commit，进程确认后退出。commit 之前连接断开，或者过了 commitWait，许可作废。

// controlVersion 是协议的版本，两边不一致时不停止。
const controlVersion = 1

// 退出码的含义由 dropIn 告诉 systemd。
const (
	exitStop    = 90 // 不再启动
	exitRestart = 91 // 重新启动
)

const (
	commitWait = time.Minute
	// exitWait 之后还没有退完就强制退出：节点已经不会再成为持有者，不能一直停在这个状态。
	exitWait = time.Minute
)

type controlRequest struct {
	Version int    `json:"version"`
	Action  string `json:"action"` // check、stop、restart
}

type controlReply struct {
	Version  int      `json:"version"`
	PID      int      `json:"pid"`
	Approved bool     `json:"approved"`
	Node     bool     `json:"node"`              // 进程带有节点
	Held     []string `json:"held,omitempty"`    // 见 agent.StopCheck
	Unknown  []string `json:"unknown,omitempty"` // 同上
}

var (
	// controlDir 只有 root 能进。
	controlDir = "/run/nagi"
	// exitCode 不为 0 时进程以它退出（见 main）。
	exitCode atomic.Int32
)

func controlFile(pid int) string { return filepath.Join(controlDir, strconv.Itoa(pid)+".sock") }

// serveControl 在由 systemd 管理的机器上监听本机命令，直到 ctx 取消。cancel 让进程正常退出；进程不带节点时 gate 为空。
func serveControl(ctx context.Context, cancel func(), gate *agent.StopGate, log *slog.Logger) {
	if _, err := os.Stat(systemdDir); err != nil || os.Geteuid() != 0 {
		return
	}
	ln, err := listenControl()
	if err != nil {
		log.Warn("无法监听本机命令，nagi stop 和 nagi restart 要加 --force", "err", err)
		return
	}
	context.AfterFunc(ctx, func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				if ctx.Err() == nil {
					log.Error("本机命令的监听已停止", "err", err)
				}
				return
			}
			go answerStop(conn, cancel, gate, log)
		}
	}()
}

func listenControl() (net.Listener, error) {
	if err := os.MkdirAll(controlDir, 0o700); err != nil {
		return nil, err
	}
	// 清掉没能正常退出的进程留下的，包括以前用过同一个进程号的。
	old, _ := filepath.Glob(filepath.Join(controlDir, "*.sock"))
	for _, path := range old {
		pid := strings.TrimSuffix(filepath.Base(path), ".sock")
		if _, err := os.Stat(filepath.Join("/proc", pid)); err != nil || pid == strconv.Itoa(os.Getpid()) {
			_ = os.Remove(path)
		}
	}
	return net.Listen("unix", controlFile(os.Getpid()))
}

func answerStop(conn net.Conn, cancel func(), gate *agent.StopGate, log *slog.Logger) {
	defer conn.Close()
	dec, enc := json.NewDecoder(conn), json.NewEncoder(conn)
	_ = conn.SetDeadline(time.Now().Add(commitWait))
	var req controlRequest
	if dec.Decode(&req) != nil || req.Version != controlVersion || req.Action != "check" {
		return
	}
	reply := controlReply{Version: controlVersion, PID: os.Getpid(), Approved: gate == nil, Node: gate != nil}
	if gate != nil {
		c, release := gate.Hold()
		defer release()
		reply.Approved, reply.Held, reply.Unknown = c.Approved, c.Held, c.Unknown
	}
	if enc.Encode(reply) != nil || !reply.Approved {
		return
	}
	req = controlRequest{}
	if dec.Decode(&req) != nil || req.Version != controlVersion {
		return
	}
	code := map[string]int32{"stop": exitStop, "restart": exitRestart}[req.Action]
	if code == 0 || !exitCode.CompareAndSwap(0, code) {
		return
	}
	// 从这里起一定退出。先取消 ctx 再返回，节点的许可就不会放开（见 StopGate.Hold）。
	// 计时最先开始：后面任何一步卡住，到时也会退出。
	time.AfterFunc(exitWait, func() { os.Exit(int(code)) })
	release.BlockReexec()
	_ = enc.Encode(reply)
	log.Info("按本机命令退出", "action", req.Action)
	cancel()
}
