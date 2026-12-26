package agent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
)

// StopGate 让同一个进程里处理 nagi stop、nagi restart 的代码问节点能不能停（见 docs/agent.md#启动和停止）。
// 磁盘上的记录可能没写成、读不出来，或者检查完又变了，所以只有运行中的节点说了才算。
type StopGate struct {
	mu sync.Mutex
	a  *agent // 节点读完顶替记录之前为空
}

func (g *StopGate) open(a *agent) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.a = a
	g.mu.Unlock()
}

// StopCheck 是节点的回答。Approved 为 false 时，Held、Unknown 都为空表示节点还在启动。
type StopCheck struct {
	Approved bool
	Held     []string // 本节点持有租约的容器（"项目 / 容器"）
	Unknown  []string // 不知道本节点是不是持有者的顶替记录
}

// Hold 判断能不能停止节点。能停时，在 release 之前节点不会成为任何容器的持有者；要停的进程不调用 release，直接退出。
func (g *StopGate) Hold() (c StopCheck, release func()) {
	g.mu.Lock()
	a := g.a
	g.mu.Unlock()
	release = func() {}
	if a == nil {
		return c, release
	}
	f := a.failovers
	f.mu.Lock()
	defer f.mu.Unlock()
	c.Held, c.Unknown = a.stopBlockers()
	if len(c.Held) > 0 || len(c.Unknown) > 0 {
		return c, release
	}
	c.Approved = true
	f.stopping++
	return c, sync.OnceFunc(func() {
		if a.ctx.Err() != nil {
			return // 节点已经在退出，顶替的循环可能还在跑，不放开
		}
		f.mu.Lock()
		f.stopping--
		f.mu.Unlock()
	})
}

// stopBlockers 返回本节点持有的容器和说不准的顶替记录。调用方持有 f.mu。
func (a *agent) stopBlockers() (held, unknown []string) {
	f := a.failovers
	for name := range f.unreadable {
		unknown = append(unknown, name)
	}
	self, err := a.id.wgPublicKey()
	for id, st := range f.m {
		name := st.cfg.GetProjectName() + " / " + st.cfg.GetContainer()
		// 自己的票也算：对方刚转让过来、记录还没跟上，或者记录没写成又重启过时，只有票是新的。
		holder, epoch, _ := f.voter.State(id, leaseOf(st.cfg))
		switch {
		case err != nil || !validParties(st.cfg, self),
			st.epoch == 0 || !isParticipant(st.cfg, st.holder),
			epoch == 0 || !isParticipant(st.cfg, holder):
			unknown = append(unknown, name)
		case bytes.Equal(st.holder, self), bytes.Equal(holder, self) && epoch >= st.epoch:
			held = append(held, name)
		}
	}
	// 有票没有记录：记录丢了。
	votes, err := os.ReadDir(filepath.Join(f.dir, "votes"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		unknown = append(unknown, "votes")
	}
	for _, e := range votes {
		id, ok := strings.CutSuffix(e.Name(), ".vote.json")
		if ok && f.m[id] == nil && !f.unreadable[id+".json"] {
			unknown = append(unknown, e.Name())
		}
	}
	slices.Sort(held)
	slices.Sort(unknown)
	return held, unknown
}

// validParties 判断顶替设置里的三方是不是完整、互不相同，并且本节点是其中之一。
func validParties(cfg *nagiv1.FailoverConfig, self []byte) bool {
	keys := [][]byte{cfg.GetA().GetKey(), cfg.GetB().GetKey(), cfg.GetWitness().GetKey()}
	mine := false
	for i, k := range keys {
		if len(k) != 32 || slices.ContainsFunc(keys[:i], func(o []byte) bool { return bytes.Equal(o, k) }) {
			return false
		}
		mine = mine || bytes.Equal(k, self)
	}
	return mine
}
