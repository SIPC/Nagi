package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/SIPC/nagi/internal/pkg/i18n"
)

// 停止许可：nagi stop、nagi restart 停掉节点之前，经数据目录里的 unix socket 问运行中的节点能不能停（见 docs/agent.md#启动和停止）。
// 磁盘上的记录可能没写成、读不出来，或者检查完又变了，所以只有运行中的节点说了才算。
// 节点同意以后，在这个连接断开之前不会成为任何容器的持有者。

// stopReply 是节点的回答。两项都为空时同意停止。
type stopReply struct {
	Held       []string `json:"held,omitempty"`       // 本节点持有租约的容器（"项目 / 容器"）
	Unreadable []string `json:"unreadable,omitempty"` // 不知道持有者是谁的记录
}

// controlFile 在单独的 0700 目录里：只有 root 能连。
func controlFile(dataDir string) string { return filepath.Join(dataDir, "control", "stop.sock") }

// stopGrace：命令的连接断开后，再等这么久才允许重新成为持有者。命令可能在 systemd 接下停止任务以后被中断。
var stopGrace = 10 * time.Second

// serveControl 监听本机命令，直到 ctx 取消。
func (a *agent) serveControl(ctx context.Context) error {
	path := controlFile(a.cfg.DataDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	_ = os.Remove(path) // 上次异常退出时留下的
	ln, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				if ctx.Err() == nil {
					a.log.Error("本机命令的监听已停止", "err", err)
				}
				return
			}
			go a.serveStop(ctx, conn)
		}
	}()
	return nil
}

func (a *agent) serveStop(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	reply := a.holdStop()
	granted := len(reply.Held) == 0 && len(reply.Unreadable) == 0
	if json.NewEncoder(conn).Encode(reply) == nil && granted {
		_, _ = io.Copy(io.Discard, conn) // 等命令放开
	}
	if !granted {
		return
	}
	select {
	case <-ctx.Done():
		return // 节点已经在退出，顶替的循环可能还在跑，不放开
	case <-time.After(stopGrace):
	}
	f := a.failovers
	f.mu.Lock()
	f.stopping--
	f.mu.Unlock()
}

// holdStop 判断能不能停止节点，能停时在同一把锁里禁止本节点成为持有者。
func (a *agent) holdStop() stopReply {
	var r stopReply
	self, err := a.id.wgPublicKey()
	f := a.failovers
	f.mu.Lock()
	defer f.mu.Unlock()
	for name := range f.unreadable {
		r.Unreadable = append(r.Unreadable, name)
	}
	for _, st := range f.m {
		name := st.cfg.GetProjectName() + " / " + st.cfg.GetContainer()
		if err != nil {
			r.Unreadable = append(r.Unreadable, name)
			continue
		}
		if !isParticipant(st.cfg, self) {
			continue // 见证人只投票
		}
		// 自己的票也算：对方刚转让过来、记录还没跟上，或者记录没写成又重启过时，只有票是新的。
		holder, epoch, _ := f.voter.State(unitOf(st.cfg), leaseOf(st.cfg))
		switch {
		case bytes.Equal(st.holder, self), bytes.Equal(holder, self) && epoch >= st.epoch:
			r.Held = append(r.Held, name)
		case len(holder) == 0: // 票丢了或读不出来
			r.Unreadable = append(r.Unreadable, name)
		}
	}
	slices.Sort(r.Held)
	slices.Sort(r.Unreadable)
	if len(r.Held) == 0 && len(r.Unreadable) == 0 {
		f.stopping++
	}
	return r
}

// HoldStop 请 dataDir 的节点同意停止（nagi stop、nagi restart 用）。节点持有顶替容器的租约时返回这些容器；
// 同意时，在调用 release 之前节点不会成为持有者。问不到、节点自己也不确定时返回错误。
func HoldStop(dataDir string) (release func(), held []string, err error) {
	unknown := i18n.New("连不上运行中的节点，无法确认有没有设置了顶替的容器正在本节点运行。请等节点正常运行后重试；仍要继续时加 --force")
	conn, err := net.DialTimeout("unix", controlFile(dataDir), 5*time.Second)
	if err != nil {
		return nil, nil, unknown
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var r stopReply
	if err := json.NewDecoder(conn).Decode(&r); err != nil {
		conn.Close()
		return nil, nil, unknown
	}
	if len(r.Held) > 0 || len(r.Unreadable) > 0 {
		conn.Close()
		if len(r.Held) > 0 {
			return nil, r.Held, nil
		}
		return nil, nil, i18n.Errorf("有些顶替记录读不出来（%s），无法确认这些容器是不是正在本节点运行。请先在面板上重新设置它们的顶替；仍要继续时加 --force", strings.Join(r.Unreadable, ", "))
	}
	return func() { conn.Close() }, nil, nil
}
