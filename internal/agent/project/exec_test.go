package project_test

import (
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/SIPC/nagi/internal/agent/docker"
	"github.com/SIPC/nagi/internal/agent/project"
	"github.com/SIPC/nagi/internal/agent/store/nodestore"
	"github.com/SIPC/nagi/internal/pkg/db"
	"github.com/SIPC/nagi/internal/pkg/i18n"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"google.golang.org/protobuf/proto"
)

// 打开终端时容器里没有 /bin/sh（distroless、scratch）：说明镜像不带 shell，不去执行它；
// 指定了命令（MCP 的 exec）时不查 /bin/sh，命令照常交给 Docker。
func TestExecWithoutShell(t *testing.T) {
	var execs atomic.Int32
	var stats atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			io.WriteString(w, `[{"Id":"app","State":"running","Labels":{"com.docker.compose.service":"web"}}]`)
		case strings.HasSuffix(r.URL.Path, "/archive") && r.Method == http.MethodHead:
			stats.Add(1)
			if r.URL.Query().Get("path") != "/bin/sh" {
				t.Errorf("stat path %q", r.URL.Query().Get("path"))
			}
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/exec"):
			execs.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"message":"exec refused in test"}`)
		default:
			t.Errorf("unexpected endpoint %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_API_VERSION", "1.56")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	dc, err := docker.New()
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close()
	d, err := db.OpenMigrated(t.Context(), filepath.Join(t.TempDir(), "node.db"), nodestore.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	m, err := project.NewManager(d, dc, project.DefaultSubnetPool, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const pid = "0123456789abcdef"
	sp := &nagiv1.ContainerSpec{ProjectId: pid, Name: "web", Dir: t.TempDir(), Config: &nagiv1.ContainerConfig{Form: &nagiv1.ImageForm{Image: "gcr.io/distroless/static"}}}
	b, err := proto.Marshal(sp)
	if err != nil {
		t.Fatal(err)
	}
	if err := nodestore.New(d).UpsertContainer(t.Context(), nodestore.UpsertContainerParams{ProjectID: pid, Name: sp.Name, Dir: sp.Dir, Spec: b}); err != nil {
		t.Fatal(err)
	}

	_, err = m.Exec(t.Context(), pid, "web", "", nil, 80, 24)
	if err == nil || !strings.Contains(err.Error(), "没有 /bin/sh") || stats.Load() != 1 || execs.Load() != 0 {
		t.Fatalf("shell: err=%v stats=%d execs=%d", err, stats.Load(), execs.Load())
	}
	if en := i18n.Localize(i18n.En, err); !strings.Contains(en, "no /bin/sh") {
		t.Fatalf("English text: %q", en)
	}

	_, err = m.Exec(t.Context(), pid, "web", "", []string{"/app", "--version"}, 80, 24)
	if err == nil || !strings.Contains(err.Error(), "exec refused in test") || stats.Load() != 1 || execs.Load() != 1 {
		t.Fatalf("command: err=%v stats=%d execs=%d", err, stats.Load(), execs.Load())
	}
}

// 有 /bin/sh（这里是 busybox 的符号链接）时照常打开 shell。
func TestExecWithShellStillStarts(t *testing.T) {
	var created atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			io.WriteString(w, `[{"Id":"app","State":"running","Labels":{"com.docker.compose.service":"web"}}]`)
		case strings.HasSuffix(r.URL.Path, "/archive") && r.Method == http.MethodHead:
			w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString([]byte(`{"name":"sh","size":12,"mode":134218239,"linkTarget":"/bin/busybox"}`)))
		case strings.HasSuffix(r.URL.Path, "/exec"):
			body, _ := io.ReadAll(r.Body)
			created.Store(string(body))
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"message":"stop after create in test"}`)
		default:
			t.Errorf("unexpected endpoint %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_API_VERSION", "1.56")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	dc, err := docker.New()
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close()
	d, err := db.OpenMigrated(t.Context(), filepath.Join(t.TempDir(), "node.db"), nodestore.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	m, err := project.NewManager(d, dc, project.DefaultSubnetPool, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const pid = "0123456789abcdef"
	sp := &nagiv1.ContainerSpec{ProjectId: pid, Name: "web", Dir: t.TempDir(), Config: &nagiv1.ContainerConfig{Form: &nagiv1.ImageForm{Image: "alpine"}}}
	b, _ := proto.Marshal(sp)
	if err := nodestore.New(d).UpsertContainer(t.Context(), nodestore.UpsertContainerParams{ProjectID: pid, Name: sp.Name, Dir: sp.Dir, Spec: b}); err != nil {
		t.Fatal(err)
	}
	_, err = m.Exec(t.Context(), pid, "web", "", nil, 80, 24)
	body, _ := created.Load().(string)
	if err == nil || !strings.Contains(err.Error(), "stop after create") || !strings.Contains(body, `"/bin/sh"`) {
		t.Fatalf("err=%v create=%s", err, body)
	}
}
