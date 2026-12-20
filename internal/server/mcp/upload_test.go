package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/SIPC/nagi/internal/agent/project"
	"github.com/SIPC/nagi/internal/agent/store/nodestore"
	"github.com/SIPC/nagi/internal/pkg/db"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/proto/nagi/v1/nagiv1connect"
	"github.com/SIPC/nagi/internal/server/audit"
	"github.com/SIPC/nagi/internal/server/auth"
	"github.com/SIPC/nagi/internal/server/oauth"
	"github.com/SIPC/nagi/internal/server/store"
	"google.golang.org/protobuf/proto"
)

type uploadProjects struct {
	fakeProjectAdmin
	m *project.Manager
}

func (p *uploadProjects) ListVolumeFiles(ctx context.Context, req *connect.Request[nagiv1.VolumeFileRef]) (*connect.Response[nagiv1.ListVolumeFilesResponse], error) {
	list, err := p.m.ListVolumeFiles(ctx, req.Msg)
	return connect.NewResponse(list), err
}

// 从 HTTP tools/call 签发凭证，再经 PUT 写到实际的卷目录。这里直调节点，mesh 的关流语义另测。
func TestBinaryUpload(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	node, err := db.OpenMigrated(ctx, filepath.Join(dir, "node.db"), nodestore.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	m, err := project.NewManager(node, nil, project.DefaultSubnetPool, dir)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := proto.Marshal(&nagiv1.ContainerSpec{ProjectId: "p1", Name: "web", Dir: dir, Config: &nagiv1.ContainerConfig{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := nodestore.New(node).UpsertContainer(ctx, nodestore.UpsertContainerParams{ProjectID: "p1", Name: "web", Dir: dir, Spec: spec}); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "data"), 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "data", "release.bin")
	d, err := db.OpenMigrated(ctx, filepath.Join(dir, "panel.db"), store.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.ExecContext(ctx, `INSERT INTO users (id, username, password_hash, created_at, role) VALUES (1, 'admin', 'x', 0, 'admin')`); err != nil {
		t.Fatal(err)
	}
	q := store.New(d)
	secret := auth.NewSecret()
	id, err := q.InsertAccessToken(ctx, store.AccessToken{UserID: 1, Name: "test", Source: auth.TokenSourcePersonal, TokenHash: auth.HashToken(secret), AllowExec: true, AllowWrite: true, CreatedAt: 1})
	if err != nil {
		t.Fatal(err)
	}
	// 两种工具分别计每分钟调用次数，避免测试触发限流。
	inline := auth.NewSecret()
	inlineID, err := q.InsertAccessToken(ctx, store.AccessToken{UserID: 1, Name: "inline", Source: auth.TokenSourcePersonal, TokenHash: auth.HashToken(inline), AllowExec: true, AllowWrite: true, CreatedAt: 1})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mux := http.NewServeMux()
	mux.Handle(nagiv1connect.NewProjectServiceHandler(&uploadProjects{m: m}))
	files := FileAccess{
		Read: func(ctx context.Context, ref *nagiv1.VolumeFileRef, limit int64, dst io.Writer) error {
			if limit != 100<<20 {
				return fmt.Errorf("unexpected digest limit %d", limit)
			}
			return m.ReadVolumeFile(ctx, ref, func(chunk *nagiv1.VolumeFileChunk) error { _, err := dst.Write(chunk.GetData()); return err })
		},
		Write: func(ctx context.Context, ref *nagiv1.VolumeFileRef, data io.Reader, expected string, create bool) error {
			if token := auth.CurrentUser(ctx).TokenID; token != id && token != inlineID {
				return fmt.Errorf("missing upload identity")
			}
			_, err := m.UploadVolumeFile(ctx, ref, data, project.UploadCheck{ExpectedSHA256: expected, CreateOnly: create}, func() error { return nil })
			return err
		},
	}
	events := make(chan audit.Event, 24)
	Mount(mux, Options{Handler: mux, Auth: auth.New(q, nil), OAuth: oauth.New(q, log), Log: log, Files: files,
		Audit: func(_ context.Context, _ auth.User, e audit.Event, _ string, _ *audit.Collector) { events <- e }})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	request := func(method, key string, data io.Reader, status int) string {
		t.Helper()
		r, err := http.NewRequest(method, srv.URL+"/mcp", data)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+key)
		if method == "POST" {
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Accept", "application/json, text/event-stream")
		}
		res, err := srv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != status {
			t.Fatalf("HTTP %d (want %d): %s %v", res.StatusCode, status, b, err)
		}
		return string(b)
	}
	for _, field := range []string{"content", "content_base64"} {
		data := bytes.Repeat([]byte{'\n'}, 5<<20)
		value := string(data)
		if field == "content_base64" {
			data[0] = 0xff
			value = base64.StdEncoding.EncodeToString(data)
		}
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"write_file","arguments":{"project":"shop","container":"web","volume":".data","path":%q,%q:%q}}}`, field, field, value)
		res := request("POST", inline, strings.NewReader(body), 200)
		if !strings.Contains(res, digest(data)) {
			t.Fatalf("%s: %.300s", field, res)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "data", field)); err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%s: %v", field, err)
		}
	}
	padding := strings.Repeat(" ", 4<<20)
	request("POST", inline, strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`+padding), 413)
	request("POST", inline, strings.NewReader(`[{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"write_file"}}]`+padding), 413)
	issue := func(sum, old string) string {
		t.Helper()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"upload_file","arguments":{"project":"shop","container":"web","volume":".data","path":"release.bin","upload_sha256":%q,"expected_sha256":%q}}}`, sum, old)
		res := request("POST", secret, strings.NewReader(body), 200)
		_, line, _ := strings.Cut(res, "data: ")
		var rpc struct {
			Result struct{ Content []struct{ Text string } }
		}
		var result struct {
			Token    string `json:"upload_token"`
			MaxBytes int    `json:"max_bytes"`
			URL      string
		}
		if json.Unmarshal([]byte(line), &rpc) != nil || len(rpc.Result.Content) != 1 || json.Unmarshal([]byte(rpc.Result.Content[0].Text), &result) != nil || result.Token == "" || result.URL != "https://"+strings.TrimPrefix(srv.URL, "http://")+"/mcp" {
			t.Fatalf("issue: %s", res)
		}
		if result.MaxBytes != 104857600 {
			t.Fatalf("max_bytes = %d", result.MaxBytes)
		}
		return result.Token
	}
	data := bytes.Repeat([]byte{0xff, 0, 1, 2}, (100<<20)/4+1)[:100<<20]
	sum := digest(data)
	key := issue(sum, "")
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("issuing ticket wrote the file")
	}
	res := request("PUT", key, bytes.NewReader(data), 200)
	if !strings.Contains(res, sum) || !strings.Contains(res, `"size_bytes":104857600`) {
		t.Fatal(res)
	}
	request("PUT", key, nil, 401)
	request("PUT", secret, nil, 401)
	read := request("POST", secret, strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read_file","arguments":{"project":"shop","container":"web","volume":".data","path":"release.bin","encoding":"sha256"}}}`), 200)
	if !strings.Contains(read, sum) || len(read) > 1024 {
		t.Fatal("expected only the digest and path")
	}
	request("PUT", issue(sum, sum), bytes.NewReader(append(data, 'x')), 413)
	request("PUT", issue(sum, sum), io.MultiReader(bytes.NewReader(data), strings.NewReader("x")), 413)
	request("PUT", issue(sum, sum), strings.NewReader("truncated"), 400)
	request("PUT", issue(digest(nil), digest(nil)), nil, 400)
	request("PUT", issue(digest(nil), ""), nil, 400)
	if b, err := os.ReadFile(file); err != nil || !bytes.Equal(b, data) {
		t.Fatalf("original file changed: %v", err)
	}
	request("PUT", issue(digest([]byte("new")), sum), strings.NewReader("new"), 200)
	revoked := issue(digest(nil), digest([]byte("new")))
	if _, err := q.DeleteAccessToken(ctx, id); err != nil {
		t.Fatal(err)
	}
	request("PUT", revoked, nil, 401)
	if b, err := os.ReadFile(file); err != nil || string(b) != "new" {
		t.Fatalf("overwrite: %v", err)
	}
	failed := 0
	for len(events) > 0 {
		e := <-events
		if strings.Contains(e.Params, key) || strings.Contains(e.Params, secret) || strings.Contains(e.Params, "truncated") {
			t.Fatal("upload leaked to audit")
		}
		if e.Result == audit.ResultFailed {
			if e.Action != "mcp:upload_file" {
				t.Fatalf("upload audit: %s", e.Action)
			}
			failed++
		}
	}
	if failed != 5 {
		t.Fatalf("recorded %d failed uploads", failed)
	}
}
