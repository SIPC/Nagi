package nodes

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"testing/synctest"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/grpc"
)

type addressAgent struct {
	nagiv1.AgentServiceClient
	resume chan struct{}
	got    []string
}

func (a *addressAgent) AddPanel(_ context.Context, req *nagiv1.AddPanelRequest, _ ...grpc.CallOption) (*nagiv1.AddPanelResponse, error) {
	if req.Address == "b:443" {
		<-a.resume
	}
	a.got = append(a.got, req.Address)
	return &nagiv1.AddPanelResponse{}, nil
}

func TestPushAddressOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRegistry(nil, slog.Default(), nil, nil)
		a := &addressAgent{resume: make(chan struct{})}
		r.addSession(&Conn{NodeID: "n", Agent: a})
		r.PushAddress("b:443", "primary")
		synctest.Wait() // 第一条 RPC 尚未返回，期间节点换了连接。
		r.addSession(&Conn{NodeID: "n", Agent: a})
		r.PushAddress("a:443", "primary")
		synctest.Wait()
		close(a.resume)
		synctest.Wait()
		if !slices.Equal(a.got, []string{"b:443", "a:443"}) {
			t.Fatalf("慢推送覆盖了最新地址：%v", a.got)
		}
	})
}
