// Package mcp 让 agent 通过 MCP 查看和管理集群（见 docs/mcp.md）。
//
// 工具不直接调用业务代码：先按访问令牌核对成员，再在进程内调用面板自己的 Connect 接口，
// 角色、访问范围、备用面板只读和活动记录这些检查都由接口的拦截器照常完成。
package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/SIPC/nagi/internal/proto/nagi/v1/nagiv1connect"
	"github.com/SIPC/nagi/internal/server/api"
	"github.com/SIPC/nagi/internal/server/audit"
	"github.com/SIPC/nagi/internal/server/auth"
	"github.com/SIPC/nagi/internal/server/oauth"
	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Options 是挂载 MCP 需要的东西。
type Options struct {
	// Handler 是面板的接口（同一个 mux），工具在进程内调用它。
	Handler http.Handler
	Auth    *auth.Service
	OAuth   *oauth.Server
	// Exec 在容器里执行一条命令（api.API.RunCommand）。
	Exec func(ctx context.Context, projectID, container, service string, command []string, timeout time.Duration) (api.ExecResult, error)
	// NodeExec 在节点上执行一条命令（api.API.RunNodeCommand）。
	NodeExec func(ctx context.Context, nodeID, command, cwd string, timeout time.Duration) (api.ExecResult, error)
	Version  string
	// Files 读写卷里的文件。
	Files FileAccess
	// Direct 签发直连下载的链接或命令（get_download_link、get_node_download_link）。
	Direct DirectAccess
	// Record 把被拒绝的工具调用记进活动记录（api.API.RecordMCPDenied）。
	Record func(ctx context.Context, u auth.User, tool, reason string)
	// Audit 记一次工具调用和它触发的接口调用（api.API.RecordMCPCall）。project 是参数里的项目（名称或 ID）。
	Audit func(ctx context.Context, u auth.User, e audit.Event, project string, children *audit.Collector)
	// PanelAlert 在调用管理面板的工具时发告警（api.API.AlertPanelTool）。
	PanelAlert func(ctx context.Context, u auth.User, tool string)
	// Standby 表示这是备用面板：只给查看类的工具。
	Standby bool
	Log     *slog.Logger
}

// 每份凭据的默认总限额和「执行命令」类工具的固定子限额（见 docs/mcp.md#安全）。
const (
	defaultCallsPerMinute = 60
	execPerMinute         = 10
)

type handler struct {
	o       Options
	clients clients
	schemas *mcp.SchemaCache
	http    http.Handler

	mu      sync.Mutex
	calls   map[string][]callStamp
	swept   time.Time
	uploads sync.Map // 一次性凭证的哈希 → pendingUpload
}

type credentialRate struct {
	key   string
	limit uint32
}

type callStamp struct {
	at   time.Time
	exec bool
}

// clients 是进程内调用面板接口的 Connect 客户端。
type clients struct {
	projects nagiv1connect.ProjectServiceClient
	nodes    nagiv1connect.NodeServiceClient
	// settings、account 只用于管理面板和自己的项目页排序（令牌能调用的见 auth.TokenAllowed）。
	settings nagiv1connect.SettingsServiceClient
	account  nagiv1connect.AuthServiceClient
	// alerts 只用来读 设置 → 告警 的规则（get_alert_rules）。
	alerts nagiv1connect.AlertServiceClient
}

// Mount 挂上 /mcp 和 OAuth 的地址。
func Mount(mux *http.ServeMux, o Options) {
	h := &handler{o: o, schemas: mcp.NewSchemaCache(), calls: map[string][]callStamp{}}
	hc := &http.Client{Transport: inProcess{o.Handler}}
	const base = "http://nagi.internal"
	h.clients = clients{
		projects: nagiv1connect.NewProjectServiceClient(hc, base),
		nodes:    nagiv1connect.NewNodeServiceClient(hc, base),
		settings: nagiv1connect.NewSettingsServiceClient(hc, base),
		account:  nagiv1connect.NewAuthServiceClient(hc, base),
		alerts:   nagiv1connect.NewAlertServiceClient(hc, base),
	}
	opts := mcp.StreamableHTTPOptions{
		Logger: o.Log,
		// 不保存会话：每个请求单独处理。面板更新、重启以后客户端拿着旧会话来也能接着用，内存里也不会攒下不再用的会话。
		// 部署这类工具的进度通知在请求的响应流里发，不受影响。
		Stateless: true,
		// SDK 默认拒绝「从本机地址进来、Host 不是 localhost」的请求（防 DNS 重绑定）。面板绑定域名时请求都由本机的
		// Caddy 转发，正是这种情况。/mcp 只认请求头里的令牌，浏览器不会自动带上，DNS 重绑定拿不到权限，所以关掉。
		DisableLocalhostProtection: true,
	}
	regular := mcp.NewStreamableHTTPHandler(h.server, &opts)
	writeOpts := opts
	writeOpts.MaxRequestBodyBytes = maxWriteRequest
	h.http = h.watchDenied(regular, mcp.NewStreamableHTTPHandler(h.server, &writeOpts))
	mux.Handle("/mcp", h)
	o.OAuth.Mount(mux)
}

// ServeHTTP 核对令牌后交给 SDK。没带令牌或令牌无效时返回 401，告诉客户端去哪里授权（OAuth 的发现流程）。
func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, Mcp-Session-Id, MCP-Protocol-Version, Last-Event-ID")
	w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, WWW-Authenticate")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	verify := func(ctx context.Context, token string, r *http.Request) (*mcpauth.TokenInfo, error) {
		u, t, err := h.o.Auth.TokenUser(ctx, token, auth.RequestIP(r.RemoteAddr, r.Header))
		if errors.Is(err, auth.ErrInvalidToken) {
			return nil, mcpauth.ErrInvalidToken
		} else if err != nil {
			return nil, err
		}
		info := &mcpauth.TokenInfo{UserID: strconv.FormatInt(u.ID, 10), Extra: map[string]any{
			userExtra: u, "tokenHash": t.TokenHash, "endpoint": oauth.ResourceURL(r),
			"rate": credentialRate{key: t.MCPRateKey, limit: t.MCPCallsPerMinute},
		}}
		if t.ExpiresAt > 0 {
			info.Expiration = time.Unix(t.ExpiresAt, 0)
		}
		return info, nil
	}
	mw := mcpauth.RequireBearerToken(verify, &mcpauth.RequireBearerTokenOptions{
		ResourceMetadataURL: "https://" + auth.RequestHost(r) + "/.well-known/oauth-protected-resource" + auth.BasePath(r.Context()) + "/mcp",
		// 个人访问令牌可以不过期。
		AllowMissingExpiration: true,
	})
	// 审计记录的来源（见 docs/audit.md#mcp-调用）：工具在进程内调用接口时 ctx 一路带着它。
	r = r.WithContext(auth.WithMeta(r.Context(), auth.Meta{
		IP: auth.RequestIP(r.RemoteAddr, r.Header), UserAgent: r.Header.Get("User-Agent"), Client: r.Header.Get("User-Agent"),
	}))
	rec := &statusRecorder{ResponseWriter: w}
	if r.Method == http.MethodPut {
		h.upload(rec, r)
	} else {
		mw(h.http).ServeHTTP(rec, r)
	}
	// 被拒绝的请求记一条，排查客户端连不上时看面板日志就知道原因。没带令牌的 401 是 OAuth 发现流程的第一步，不记。
	if rec.status >= 400 && rec.status != http.StatusUnauthorized {
		h.o.Log.Warn("MCP 请求被拒绝", "method", r.Method, "status", rec.status, "ip", auth.RequestIP(r.RemoteAddr, r.Header), "host", auth.RequestHost(r))
	}
}

// statusRecorder 记下响应的状态码，Flush 照常传下去（SSE 要用）。
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusRecorder) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

const userExtra = "nagi.user"

// userOf 取请求对应的成员。每次请求都重新核对令牌，成员的角色、范围改了立即生效。
func userOf(req *mcp.CallToolRequest) (auth.User, bool) {
	if req.Extra == nil || req.Extra.TokenInfo == nil {
		return auth.User{}, false
	}
	u, ok := req.Extra.TokenInfo.Extra[userExtra].(auth.User)
	return u, ok
}

// allow 按凭据限制调用频率。OAuth 刷新不会更换 key。
func (h *handler) allow(rate credentialRate, exec bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if now.Sub(h.swept) >= time.Minute {
		for key, calls := range h.calls {
			if now.Sub(calls[len(calls)-1].at) >= time.Minute {
				delete(h.calls, key)
			}
		}
		h.swept = now
	}
	limit := int(rate.limit)
	if limit == 0 {
		limit = defaultCallsPerMinute
	}
	kept := h.calls[rate.key][:0]
	nExec := 0
	for _, c := range h.calls[rate.key] {
		if now.Sub(c.at) < time.Minute {
			kept = append(kept, c)
			if c.exec {
				nExec++
			}
		}
	}
	if len(kept) >= limit {
		h.calls[rate.key] = kept
		return fmt.Errorf("too many calls: this MCP credential's tool call limit is %d per rolling 60 seconds; try again in a minute", limit)
	}
	if exec && nExec >= execPerMinute {
		h.calls[rate.key] = kept
		return fmt.Errorf("too many calls: tools requiring run-commands permission share a limit of %d calls per rolling 60 seconds for this MCP credential; try again in a minute", execPerMinute)
	}
	h.calls[rate.key] = append(kept, callStamp{at: now, exec: exec})
	return nil
}

// ---- 进程内调用 ----

// inProcess 把 Connect 客户端的请求直接交给面板的接口，不经过网络。请求的 ctx 里带着按令牌核对过的成员
// （auth.WithInternalUser），登录检查直接采用它。
type inProcess struct{ h http.Handler }

func (t inProcess) RoundTrip(req *http.Request) (*http.Response, error) {
	pr, pw := io.Pipe()
	w := &pipeResponse{header: http.Header{}, body: pw, ready: make(chan struct{})}
	srv := req.Clone(req.Context())
	srv.RemoteAddr = "127.0.0.1:0"
	if lang, ok := req.Context().Value(langKey{}).(string); ok {
		srv.Header.Set("Accept-Language", lang)
	}
	srv.RequestURI = req.URL.RequestURI()
	if srv.Body == nil {
		srv.Body = http.NoBody
	}
	go func() {
		defer func() {
			w.WriteHeader(http.StatusOK)
			pw.Close()
		}()
		t.h.ServeHTTP(w, srv)
	}()
	select {
	case <-w.ready:
	case <-req.Context().Done():
		pr.CloseWithError(req.Context().Err())
		return nil, req.Context().Err()
	}
	return &http.Response{
		Status: http.StatusText(w.status), StatusCode: w.status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: w.sent, Body: pr, ContentLength: -1, Request: req,
	}, nil
}

type pipeResponse struct {
	header http.Header
	sent   http.Header
	status int
	body   *io.PipeWriter
	once   sync.Once
	ready  chan struct{}
}

func (w *pipeResponse) Header() http.Header { return w.header }

func (w *pipeResponse) WriteHeader(code int) {
	w.once.Do(func() {
		w.status = code
		w.sent = w.header.Clone()
		close(w.ready)
	})
}

func (w *pipeResponse) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(b)
}

func (w *pipeResponse) Flush() {}

type langKey struct{}

// callCtx 是调用面板接口用的 ctx：带着成员和客户端的语言（错误信息按它返回）。
func callCtx(ctx context.Context, u auth.User, req *mcp.CallToolRequest) context.Context {
	lang := "zh-CN"
	if req.Extra != nil && req.Extra.Header != nil && req.Extra.Header.Get("Accept-Language") != "" {
		lang = req.Extra.Header.Get("Accept-Language")
	}
	return context.WithValue(auth.WithInternalUser(ctx, u), langKey{}, lang)
}
