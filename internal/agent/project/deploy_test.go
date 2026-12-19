package project

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SIPC/nagi/internal/agent/docker"
	"github.com/SIPC/nagi/internal/agent/metrics"
	"github.com/SIPC/nagi/internal/agent/store/nodestore"
	"github.com/SIPC/nagi/internal/pkg/db"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/compose-spec/compose-go/v2/types"
)

func deployDocker(t *testing.T, handler http.HandlerFunc) *docker.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("DOCKER_API_VERSION", "1.56")
	t.Setenv("DOCKER_TLS_VERIFY", "")
	dc, err := docker.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dc.Close() })
	return dc
}

func TestDeployImplicitPull(t *testing.T) {
	m := Manager{docker: deployDocker(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/images/nginx:1/json") {
			w.Write([]byte(`{"Id":"cached"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})}
	for _, tc := range []struct {
		ref, policy, pin string
		want             bool
	}{
		{"nginx:1", "", "", false}, {"nginx:2", "", "", true}, {"nginx:latest", "", "nginx:1", false},
		{"nginx:1", "always", "", true}, {"nginx:2", "never", "", false}, {"registry:5000/nginx", "", "", true},
	} {
		var svc types.ServiceConfig
		svc.Image, svc.PullPolicy = tc.ref, tc.policy
		cp := &types.Project{Services: types.Services{"web": svc}}
		if got := m.mayPull(t.Context(), cp, map[string]string{"web": tc.pin}); got != tc.want {
			t.Errorf("%+v: mayPull=%t", tc, got)
		}
	}
}

func TestUnfenceImplicitPullLowSpace(t *testing.T) {
	if metrics.CheckBulk("/dev", 0) == nil {
		t.Skip("no small devtmpfs")
	}
	dc := deployDocker(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"DockerRootDir":"/dev"}`))
	})
	ctx := t.Context()
	d, err := db.OpenMigrated(ctx, filepath.Join(t.TempDir(), "node.db"), nodestore.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	m, err := NewManager(d, dc, DefaultSubnetPool, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &nagiv1.ContainerSpec{ProjectId: "0123456789abcdef", Name: "web", Dir: t.TempDir(), Version: 1, Config: &nagiv1.ContainerConfig{Form: &nagiv1.ImageForm{Image: "nginx:latest"}}}
	if err := m.store(ctx, s); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	var low *metrics.LowDiskError
	if err := m.Unfence(ctx, s.ProjectId, s.Name, func(string) {}); !errors.As(err, &low) {
		t.Fatalf("unguarded compose up: %v", err)
	}
}

func TestDeployRequiresRecoveryPoint(t *testing.T) {
	ctx := t.Context()
	dc := deployDocker(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"message":"no space left on device"}`))
	})
	d, err := db.OpenMigrated(ctx, filepath.Join(t.TempDir(), "node.db"), nodestore.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	m, err := NewManager(d, dc, DefaultSubnetPool, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := &nagiv1.ContainerSpec{ProjectId: "0123456789abcdef", Name: "web", Dir: t.TempDir(), Version: 1, BackupPassword: "password", Config: &nagiv1.ContainerConfig{Form: &nagiv1.ImageForm{Image: "nginx"}, Stateful: nagiv1.Stateful_STATEFUL_YES}}
	if err := m.store(ctx, s); err != nil {
		t.Fatal(err)
	}
	p := containerPaths{root: s.Dir}
	for dir, value := range map[string]string{p.dataDir(): "before", p.uploadFiles(): "after"} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	s.Version++
	_, err = m.Deploy(ctx, s, DeployOptions{Previous: 1, Upload: true}, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "部署前数据快照失败") || !strings.Contains(err.Error(), "no space") {
		t.Fatalf("unexpected failure: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(p.dataDir(), "file")); err != nil || string(b) != "before" {
		t.Fatalf("overwrote data: %q %v", b, err)
	}
}
