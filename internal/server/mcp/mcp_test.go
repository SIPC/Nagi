package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/SIPC/nagi/internal/pkg/db"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/proto/nagi/v1/nagiv1connect"
	"github.com/SIPC/nagi/internal/server/auth"
	"github.com/SIPC/nagi/internal/server/oauth"
	"github.com/SIPC/nagi/internal/server/store"
)

// 面板绑定域名时，请求由本机的 Caddy 转发：来源是本机，Host 是域名。这种请求要能正常使用 MCP。
func TestBehindLocalProxy(t *testing.T) {
	ctx := context.Background()
	d, err := db.OpenMigrated(ctx, filepath.Join(t.TempDir(), "panel.db"), store.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, created_at, role) VALUES (1, 'admin', 'x', 0, 'admin')`); err != nil {
		t.Fatal(err)
	}
	q := store.New(d)
	secret := auth.NewSecret()
	if _, err := q.InsertAccessToken(ctx, store.AccessToken{UserID: 1, Name: "t", Source: auth.TokenSourcePersonal, TokenHash: auth.HashToken(secret), CreatedAt: 1}); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mux := http.NewServeMux()
	Mount(mux, Options{Handler: mux, Auth: auth.New(q, nil), OAuth: oauth.New(q, log), Log: log})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	post := func(body string, header map[string]string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(body))
		req.Host = "panel.example.com"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+secret)
		for k, v := range header {
			req.Header.Set(k, v)
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if st, body := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`, nil); st != http.StatusOK || !strings.Contains(body, `"name":"nagi"`) {
		t.Fatalf("经本机代理、Host 是域名的请求应该能初始化：%d %s", st, body)
	}
	// 不保存会话：面板重启后客户端带着旧的会话 ID 来列工具，也要能拿到。
	if st, body := post(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, map[string]string{"Mcp-Session-Id": "gone-after-restart", "MCP-Protocol-Version": "2025-06-18"}); st != http.StatusOK || !strings.Contains(body, `"overview"`) {
		t.Fatalf("带着旧会话 ID 列工具应该成功：%d %s", st, body)
	}
}

func TestCredentialRateLimits(t *testing.T) {
	ctx := t.Context()
	// 先建一份升级前的令牌，再运行当前迁移。
	migrations, err := fs.Sub(store.Migrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	old := fstest.MapFS{}
	files, err := fs.ReadDir(migrations, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if file.Name() >= "0036" {
			continue
		}
		b, err := fs.ReadFile(migrations, file.Name())
		if err != nil {
			t.Fatal(err)
		}
		old[file.Name()] = &fstest.MapFile{Data: b}
	}
	d, err := db.Open(filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := db.Migrate(ctx, d, old); err != nil {
		t.Fatal(err)
	}
	legacy := auth.NewSecret()
	if _, err := d.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, created_at, role) VALUES (1, 'admin', 'x', 0, 'admin');
		INSERT INTO api_tokens (user_id, name, source, token_hash, created_at) VALUES (1, 'legacy', 'personal', ?, 0)`, auth.HashToken(legacy)); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, d, migrations); err != nil {
		t.Fatal(err)
	}
	q := store.New(d)
	key := auth.NewSecret()
	keyID, err := q.InsertAccessToken(ctx, store.AccessToken{UserID: 1, Name: "key", Source: auth.TokenSourcePersonal,
		TokenHash: auth.HashToken(key), MCPCallsPerMinute: 2, AllowExec: true, AllowNodeExec: true})
	if err != nil {
		t.Fatal(err)
	}
	const client, redirect = "local-client", "https://client.example/callback"
	if err := q.InsertOAuthClient(ctx, store.OAuthClient{ID: client, Name: "OAuth client", RedirectURIs: `["` + redirect + `"]`}); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	o := oauth.New(q, log)
	mux := http.NewServeMux()
	mux.Handle(nagiv1connect.NewNodeServiceHandler(&fakeNodeAdmin{}))
	Mount(mux, Options{Handler: mux, Auth: auth.New(q, nil), OAuth: o, Log: log})
	type tokens struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	exchange := func(form url.Values) tokens {
		t.Helper()
		form.Set("client_id", client)
		r := httptest.NewRequest(http.MethodPost, "https://panel.example/oauth/token", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		var pair tokens
		if err := json.Unmarshal(w.Body.Bytes(), &pair); err != nil || w.Code != http.StatusOK || pair.Access == "" || pair.Refresh == "" {
			t.Fatalf("OAuth token exchange: HTTP %d, %v", w.Code, err)
		}
		return pair
	}
	authorize := func(limit uint32) tokens {
		t.Helper()
		verifier := auth.NewSecret()
		sum := sha256.Sum256([]byte(verifier))
		to, err := o.Approve(ctx, auth.User{ID: 1, Role: auth.RoleAdmin}, &nagiv1.OAuthRequest{
			ResponseType: "code", ClientId: client, RedirectUri: redirect, CodeChallengeMethod: "S256", CodeChallenge: base64.RawURLEncoding.EncodeToString(sum[:]),
		}, "https://panel.example", true, 30, oauth.Grant{MCPCallsPerMinute: limit})
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(to)
		if err != nil {
			t.Fatal(err)
		}
		return exchange(url.Values{"grant_type": {"authorization_code"}, "code": {u.Query().Get("code")}, "redirect_uri": {redirect}, "code_verifier": {verifier}})
	}
	post := func(secret, method, params string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "https://panel.example/mcp", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		r.Header.Set("Authorization", "Bearer "+secret)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	check := func(w *httptest.ResponseRecorder, want string) {
		t.Helper()
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("want %q, got HTTP %d: %s", want, w.Code, w.Body)
		}
	}
	call := func(secret, want string) {
		t.Helper()
		check(post(secret, "tools/call", `{"name":"list_nodes","arguments":{}}`), want)
	}
	grantA, grantB := authorize(1), authorize(3) // 同一个账号、同一个客户端的两次授权。
	check(post(grantA.Access, "tools/list", `{}`), `"name":"list_nodes"`)
	call(grantA.Access, "alpha")
	call(grantA.Access, "tool call limit is 1 per rolling 60 seconds; try again in a minute")
	rotated := exchange(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {grantA.Refresh}})
	call(rotated.Access, "tool call limit is 1 per rolling 60 seconds")
	for range 3 {
		call(grantB.Access, "alpha")
	}
	call(grantB.Access, "tool call limit is 3 per rolling 60 seconds")
	for range 2 {
		call(key, "alpha")
	}
	call(key, "tool call limit is 2 per rolling 60 seconds")
	for range 60 {
		call(legacy, "alpha")
	}
	call(legacy, "tool call limit is 60 per rolling 60 seconds")

	// 在线修改不清空 2 次历史。高于旧限额后，第 61 次能执行，命令子限额仍有效。
	if n, err := q.UpdateAccessTokenRate(ctx, keyID, 1, 80); err != nil || n != 1 {
		t.Fatalf("update rate: %d, %v", n, err)
	}
	for range 59 {
		call(key, "alpha")
	}
	for range 10 {
		check(post(key, "tools/call", `{"name":"exec","arguments":{"project":"p1","container":"web","command":" "}}`), `command is empty`)
	}
	check(post(key, "tools/call", `{"name":"node_exec","arguments":{"node":"n1","command":"true","reason":"test"}}`), `share a limit of 10 calls per rolling 60 seconds`)
	for range 9 {
		call(key, "alpha")
	}
	call(key, "tool call limit is 80 per rolling 60 seconds")
}
