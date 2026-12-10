package project

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SIPC/nagi/internal/agent/docker"
	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
)

// unusedVolumeFixture：配置里有卷 db（有服务挂载）和 spare（声明了但没有服务挂载），节点上还有不再使用的 old。
func unusedVolumeFixture(t *testing.T) *volumeFixture {
	t.Helper()
	f := newVolumeFixture(t)
	if err := f.m.store(context.Background(), &nagiv1.ContainerSpec{ProjectId: "p1", Name: "web", Dir: f.dir, Config: &nagiv1.ContainerConfig{
		Compose: "services:\n  app:\n    image: nginx\n    volumes:\n      - db:/var/lib/db\nvolumes:\n  db: {}\n  spare: {}\n",
	}}); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"db", "spare", "old"} {
		if err := os.MkdirAll(filepath.Join(f.dir, "volumes", v, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.dir, "volumes", v, "sub", "f"), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *volumeFixture) deleteVolume(name string) error {
	return f.m.DeleteUnusedVolume(context.Background(), &nagiv1.VolumeFileRef{ProjectId: "p1", Container: "web", Volume: name})
}

func exists(t *testing.T, p string) bool {
	t.Helper()
	_, err := os.Lstat(p)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func TestDeleteUnusedVolume(t *testing.T) {
	f := unusedVolumeFixture(t)
	vols := filepath.Join(f.dir, "volumes")

	// 配置里还在的卷：有服务挂载的、只声明了没挂载的，都不能删；data/ 也不能删。
	for _, name := range []string{"db", "spare", DataVolume} {
		if err := f.deleteVolume(name); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("删除 %s 应该被拒绝：%v", name, err)
		}
	}
	if !exists(t, filepath.Join(vols, "db", "sub", "f")) || !exists(t, filepath.Join(vols, "spare", "sub", "f")) || !exists(t, filepath.Join(f.data)) {
		t.Fatal("被拒绝的删除不应该动目录")
	}

	// 卷名走不出 volumes/，也不能只删卷里的一部分。
	for _, name := range []string{"", ".", "..", "../data", "old/sub", `old\sub`, "../../etc"} {
		if err := f.deleteVolume(name); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("卷名 %q 应该被拒绝：%v", name, err)
		}
	}
	if err := f.m.DeleteUnusedVolume(context.Background(), &nagiv1.VolumeFileRef{ProjectId: "p1", Container: "web", Volume: "old", Path: "sub"}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("带路径的删除应该被拒绝：%v", err)
	}
	if err := f.deleteVolume("missing"); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("不存在的卷：%v", err)
	}
	if !exists(t, filepath.Join(vols, "old", "sub", "f")) || !exists(t, filepath.Join(f.dir, "data")) {
		t.Fatal("被拒绝的删除不应该动目录")
	}

	// 容器在部署、恢复时不能删。
	l := f.m.lock("p1", "web")
	l.Lock()
	if err := f.deleteVolume("old"); err == nil || !exists(t, filepath.Join(vols, "old")) {
		t.Errorf("容器的锁被占着时应该拒绝：%v", err)
	}
	l.Unlock()

	if err := f.deleteVolume("old"); err != nil {
		t.Fatal(err)
	}
	if exists(t, filepath.Join(vols, "old")) {
		t.Fatal("old 应该被删掉")
	}
	if !exists(t, filepath.Join(vols, "db", "sub", "f")) || !exists(t, filepath.Join(vols, "spare", "sub", "f")) {
		t.Fatal("别的卷不应该受影响")
	}
}

// 容器把不再使用的卷目录换成指向外面的符号链接：只删链接本身，链接指向的目录原样保留。
func TestDeleteUnusedVolumeSymlink(t *testing.T) {
	f := unusedVolumeFixture(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(f.dir, "volumes", "evil")
	if err := os.Symlink(outside, link); err != nil {
		t.Skip("不能创建符号链接：", err)
	}
	if err := f.deleteVolume("evil"); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("符号链接不是卷目录，应该拒绝：%v", err)
	}
	// old 里面的链接只删链接本身。
	if err := os.Symlink(outside, filepath.Join(f.dir, "volumes", "old", "out")); err != nil {
		t.Fatal(err)
	}
	if err := f.deleteVolume("old"); err != nil {
		t.Fatal(err)
	}
	if !exists(t, filepath.Join(outside, "keep")) {
		t.Fatal("链接指向的目录不应该被删")
	}
}

// Docker 里的卷对象：先删它。还有容器用着时 Docker 拒绝，返回用着它的容器名，目录原样保留；删掉了再删目录。
func TestDeleteUnusedVolumeDocker(t *testing.T) {
	var conflict bool
	removed := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/volumes"):
			if !strings.Contains(r.URL.Query().Get("filters"), "nagi-p1-web") {
				t.Errorf("卷要按 compose 项目过滤：%s", r.URL.RawQuery)
			}
			io.WriteString(w, `{"Volumes":[{"Name":"nagi-p1-web_old","Labels":{"com.docker.compose.project":"nagi-p1-web","com.docker.compose.volume":"old"}}]}`)
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/volumes/nagi-p1-web_old"):
			if conflict {
				w.WriteHeader(http.StatusConflict)
				io.WriteString(w, `{"message":"remove nagi-p1-web_old: volume is in use - [abc]"}`)
				return
			}
			removed = "nagi-p1-web_old"
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/containers/json"):
			io.WriteString(w, `[{"Id":"abc","Names":["/nagi-p1-web-app-1"]}]`)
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

	f := unusedVolumeFixture(t)
	f.m.docker = dc
	old := filepath.Join(f.dir, "volumes", "old")

	conflict = true
	err = f.deleteVolume("old")
	if !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "nagi-p1-web-app-1") || !strings.Contains(err.Error(), "nagi-p1-web_old") {
		t.Fatalf("Docker 拒绝时要说明哪个容器在用：%v", err)
	}
	if !exists(t, filepath.Join(old, "sub", "f")) {
		t.Fatal("Docker 拒绝时目录应该原样保留")
	}

	conflict = false
	if err := f.deleteVolume("old"); err != nil {
		t.Fatal(err)
	}
	if removed != "nagi-p1-web_old" || exists(t, old) {
		t.Fatalf("卷对象和目录都应该删掉：removed=%q", removed)
	}
}
