package agent

import (
	"errors"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// 面板没来得及处理上报（超时、上一次还在处理）时保留控制连接，连续 maxBusyReports 次才断开重连；
// 连接断了、被拒绝等其他错误照旧马上断开。
func TestKeepAfterReportError(t *testing.T) {
	timeout := status.Error(codes.DeadlineExceeded, "context deadline exceeded")
	stillRunning := status.Error(codes.ResourceExhausted, "上一次上报还在处理")
	for _, tc := range []struct {
		name string
		err  error
		busy int
		keep bool
	}{
		{"first timeout", timeout, 1, true},
		{"previous still running", stillRunning, 2, true},
		{"last allowed", timeout, maxBusyReports - 1, true},
		{"too many in a row", timeout, maxBusyReports, false},
		{"connection gone", status.Error(codes.Unavailable, "connection closed"), 1, false},
		{"stale connection", status.Error(codes.Unavailable, "这条控制连接已被替换或节点已移除"), 1, false},
		{"plain error", errors.New("连接已关闭"), 1, false},
	} {
		if got := keepAfterReportError(tc.err, tc.busy); got != tc.keep {
			t.Errorf("%s: keep = %v, want %v", tc.name, got, tc.keep)
		}
	}
}
