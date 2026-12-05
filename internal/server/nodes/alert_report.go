package nodes

import (
	"context"
	"errors"
	"time"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/protobuf/proto"
)

// 节点上报里的告警快照不在上报里同步保存：保存要等本机日志库（logs.db），日志库清理时可能卡住几分钟，
// 而节点等上报回复最多 20 秒，超时就断开整条控制连接重连（v0.37.5 起 LA-001 上每 8～9 小时一次、每次约 1 小时
// 所有节点每约 30 秒断开一次）。所以每个节点有一个后台保存，上报只等它 alertReportWait；
// 等不到时回复上次算好的处理状态，节点下次上报再取新的。保存只留最新的一份快照（每份都是完整快照）。
const (
	alertReportWait = 2 * time.Second
	// alertSaveTimeout 是后台保存一份快照最多等多久，超时后丢弃这份，节点下次上报会再带上最新的。
	alertSaveTimeout = 5 * time.Minute
)

var errNodeGone = errors.New("节点已移除")

// alertSaver 是一个节点的后台快照保存。字段由 nodeState.mu 保护。
type alertSaver struct {
	running  bool
	next     *nagiv1.AlertSync
	done     chan struct{}        // 下一份保存完成时关闭（next 被处理完）
	handling []*nagiv1.AlertState // 最近一次保存成功后算好的处理状态
}

// reportAlerts 交给后台保存这份快照，最多等 alertReportWait，返回要回给节点的处理状态。
func (r *Registry) reportAlerts(node string, s *nagiv1.AlertSync) []*nagiv1.AlertState {
	st := r.state(node)
	st.mu.Lock()
	a := &st.alerts
	a.next = proto.CloneOf(s)
	if a.done == nil {
		a.done = make(chan struct{})
	}
	done := a.done
	if !a.running {
		a.running = true
		go r.saveAlerts(node, st)
	}
	st.mu.Unlock()

	t := time.NewTimer(alertReportWait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return a.handling
}

// saveAlerts 依次保存节点最新的快照，直到没有新的。
func (r *Registry) saveAlerts(node string, st *nodeState) {
	for {
		st.mu.Lock()
		a := &st.alerts
		s, done := a.next, a.done
		a.next, a.done = nil, nil
		if s == nil {
			a.running = false
			st.mu.Unlock()
			return
		}
		st.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), alertSaveTimeout)
		var handling []*nagiv1.AlertState
		// 排队期间节点可能已被移除或隔离：上报时核对过，但保存晚于上报。移除先撤销再 Forget：
		// 撤销以后才开始的保存在 stillEnrolled 停下；之前开始的，写入时在 r.alerts.mu 里核对 st 还是
		// 节点当前的状态（Forget 在同一把锁里换掉它），所以 Forget 返回以后不会再写。
		err := errNodeGone
		if r.stillEnrolled(ctx, node) {
			err = r.syncAlerts(ctx, node, s, false, func() bool {
				r.stateMu.Lock()
				cur := r.states[node] == st
				r.stateMu.Unlock()
				return cur && !r.Isolated(ctx, node)
			})
		}
		if err == nil {
			handling, err = r.alertHandling(ctx, node, s)
		}
		cancel()
		if err != nil {
			r.log.Warn("保存告警快照失败", "node", node, "err", err)
		}

		st.mu.Lock()
		if err == nil {
			a.handling = handling
		}
		st.mu.Unlock()
		close(done)
	}
}
