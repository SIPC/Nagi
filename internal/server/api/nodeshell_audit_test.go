package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/audit"
	"github.com/SIPC/nagi/internal/server/auth"
	"github.com/coder/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// fakeShellNode 是只实现 NodeShell 的假节点：reject 不为空时像真节点拒绝登录一样只回错误（不发响应头），
// 否则发响应头（真节点 startRecording 发录制编号）、等一会儿才有输出（shell 在等输入），再以退出码 0 结束。
type fakeShellNode struct {
	nagiv1.UnimplementedAgentServiceServer
	reject error
	mu     sync.Mutex
	start  *nagiv1.NodeShellStart
}

func (f *fakeShellNode) NodeShell(stream nagiv1.AgentService_NodeShellServer) error {
	in, err := stream.Recv()
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.start = in.GetStart()
	f.mu.Unlock()
	if f.reject != nil {
		return f.reject
	}
	_ = stream.SendHeader(metadata.Pairs("x-test", "1"))
	time.Sleep(300 * time.Millisecond)
	if err := stream.Send(&nagiv1.ExecOutput{Output: &nagiv1.ExecOutput_Stdout{Stdout: []byte("ink@node:~$ ")}}); err != nil {
		return err
	}
	return stream.Send(&nagiv1.ExecOutput{Output: &nagiv1.ExecOutput_ExitCode{ExitCode: 0}})
}

// 安全审查 L1：节点拒绝打开终端（用户不存在、nologin）时，面板的活动记录要记失败和节点给的原因，不发「节点终端已打开」的告警；
// 节点打开了才记成功、发告警，登录用户写进记录。shell 起来以后不输出也要记（不能等第一条输出）。
func TestNodeShellAuditWaitsForNode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		user   string
		reject error
		want   string // 失败原因，空表示应该成功
	}{
		{"nologin", "nobody", status.Error(codes.InvalidArgument, "用户 nobody 不能登录（shell 是 /usr/sbin/nologin）"), "用户 nobody 不能登录（shell 是 /usr/sbin/nologin）"},
		{"no-such-user", "ghost", status.Error(codes.InvalidArgument, "节点上没有用户 ghost"), "节点上没有用户 ghost"},
		{"too-many", "", status.Error(codes.ResourceExhausted, "终端数量已达上限（8 个），请关闭不用的终端"), "终端数量已达上限（8 个），请关闭不用的终端"},
		{"ok", "ink", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newLinkHarness(t)
			h.mux.Handle("/ws/node-shell", h.a.NodeShellHandler())
			node := &fakeShellNode{reject: tc.reject}
			ln := bufconn.Listen(1 << 20)
			srv := grpc.NewServer()
			nagiv1.RegisterAgentServiceServer(srv, node)
			go srv.Serve(ln)
			t.Cleanup(srv.Stop)
			cc, err := grpc.NewClient("passthrough:///node", grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return ln.DialContext(ctx) }),
				grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cc.Close() })
			oldAgent, oldAlert := nodeShellAgent, alertNodeShell
			t.Cleanup(func() { nodeShellAgent, alertNodeShell = oldAgent, oldAlert })
			nodeShellAgent = func(*API, string) (nagiv1.AgentServiceClient, *nagiv1.NodeInfo, error) {
				return nagiv1.NewAgentServiceClient(cc), &nagiv1.NodeInfo{ShellUser: true}, nil
			}
			var alerts []string
			var mu sync.Mutex
			alertNodeShell = func(_ *API, _ context.Context, _, _, _, login string) {
				mu.Lock()
				alerts = append(alerts, login)
				mu.Unlock()
			}
			h.exec(`INSERT INTO settings (key, value) VALUES ('audit_recording', '0')`)

			token, _ := h.login(1)
			h.exec(`UPDATE sessions SET elevated_until = ?`, time.Now().Add(time.Hour).Unix())
			srvHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.RemoteAddr = linkIP + ":5000"
				h.mux.ServeHTTP(w, r)
			}))
			t.Cleanup(srvHTTP.Close)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			hdr := http.Header{"Cookie": {auth.CookieName + "=" + token}, "User-Agent": {chromeUA}}
			url := "ws" + strings.TrimPrefix(srvHTTP.URL, "http") + "/ws/node-shell?node=n1&lang=zh-CN"
			if tc.user != "" {
				url += "&user=" + tc.user
			}
			ws, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: hdr})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for {
				typ, b, err := ws.Read(ctx)
				if err != nil {
					break
				}
				if typ == websocket.MessageText {
					got = append(got, string(b))
				}
			}
			ws.CloseNow()

			events, err := h.a.Audit.List(context.Background(), audit.Filter{Limit: 20})
			if err != nil {
				t.Fatal(err)
			}
			var opens []audit.Event
			for _, e := range events {
				if e.Action == "OpenNodeShell" {
					opens = append(opens, e)
				}
			}
			if len(opens) != 1 {
				t.Fatalf("应该正好一条 OpenNodeShell，得到 %d：%+v", len(opens), opens)
			}
			e := opens[0]
			mu.Lock()
			defer mu.Unlock()
			if tc.want != "" {
				if e.Result != audit.ResultFailed || e.Error != tc.want {
					t.Errorf("节点拒绝时应该记失败「%s」，得到 %s「%s」", tc.want, e.Result, e.Error)
				}
				if len(alerts) != 0 {
					t.Errorf("节点拒绝时不该发「节点终端已打开」的告警：%v", alerts)
				}
				if !strings.Contains(strings.Join(got, ""), `"type":"error"`) || !strings.Contains(strings.Join(got, ""), tc.want) {
					t.Errorf("浏览器应该看到节点的原因：%v", got)
				}
				for _, x := range events {
					if x.Action == "CloseNodeShell" {
						t.Errorf("没打开就不该记关闭：%+v", x)
					}
				}
				return
			}
			var p map[string]string
			_ = json.Unmarshal([]byte(e.Params), &p)
			if e.Result != audit.ResultOK || p["user"] != "ink" {
				t.Errorf("打开成功应该记成功和登录用户：%s %s", e.Result, e.Params)
			}
			if len(alerts) != 1 || alerts[0] != "ink" {
				t.Errorf("打开成功应该发一次告警：%v", alerts)
			}
			if !strings.Contains(strings.Join(got, ""), `"type":"exit"`) {
				t.Errorf("应该收到退出：%v", got)
			}
		})
	}
}
