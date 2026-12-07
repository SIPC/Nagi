package spec

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/compose-spec/compose-go/v2/types"
)

func TestValidateDoesNotReadLabelFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "labels"), []byte("secret/key+value="), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"./labels", "./missing"} {
		cfg := &nagiv1.ContainerConfig{Compose: "services:\n  app:\n    image: alpine\n    label_file: " + path + "\n"}
		if _, err := Validate(context.Background(), cfg, "app", nil, dir, "nagi-test"); err != nil {
			t.Fatalf("validation must leave label files to deployment: %v", err)
		}
	}
}

func TestFormCompose(t *testing.T) {
	text, err := formCompose(&nagiv1.ImageForm{
		Image:   "redis:7",
		Command: "redis-server --save 60 1",
		Ports:   []*nagiv1.PortMapping{{Published: 6380, Target: 6379}},
		Volumes: []string{"/data", "/var/lib/x"},
		Workdir: "/app",
	}, "cache")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := LoadCompose(context.Background(), text, nil, t.TempDir(), "nagi-test")
	if err != nil {
		t.Fatalf("generated compose does not load: %v\n%s", err, text)
	}
	svc := proj.Services["cache"]
	if svc.Image != "redis:7" || svc.WorkingDir != "/app" {
		t.Fatalf("unexpected service: %+v", svc)
	}
	if len(svc.Ports) != 1 || svc.Ports[0].Target != 6379 || svc.Ports[0].Published != "6380" {
		t.Fatalf("ports: %+v", svc.Ports)
	}
	if _, ok := proj.Volumes["data"]; !ok {
		t.Fatalf("volumes: %v\n%s", proj.Volumes, text)
	}
	if _, ok := proj.Volumes["var_lib_x"]; !ok {
		t.Fatalf("volumes: %v\n%s", proj.Volumes, text)
	}
}

func TestValidate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	ok := &nagiv1.ContainerConfig{
		Compose: "services:\n  web:\n    image: nginx:${TAG}\n",
		Env:     []*nagiv1.EnvVar{{Key: "TAG", Value: "alpine"}},
		ServiceEnv: map[string]*nagiv1.EnvList{
			"web": {Vars: []*nagiv1.EnvVar{{Key: "A", Value: "1"}}},
		},
	}
	proj, err := Validate(ctx, ok, "web", nil, dir, "nagi-test")
	if err != nil {
		t.Fatal(err)
	}
	if proj.Services["web"].Image != "nginx:alpine" {
		t.Fatalf("interpolation: %q", proj.Services["web"].Image)
	}

	cases := map[string]*nagiv1.ContainerConfig{
		"empty":         {Compose: "  "},
		"bad yaml":      {Compose: "services: ["},
		"bad key":       {Compose: ok.Compose, Env: []*nagiv1.EnvVar{{Key: "1BAD"}}},
		"dup key":       {Compose: ok.Compose, Env: []*nagiv1.EnvVar{{Key: "A"}, {Key: "A"}}},
		"unknown svc":   {Compose: ok.Compose, ServiceEnv: map[string]*nagiv1.EnvList{"db": {Vars: []*nagiv1.EnvVar{{Key: "A"}}}}},
		"form no image": {Form: &nagiv1.ImageForm{}},
		"self depend":   {Compose: ok.Compose, DependsOn: []string{"web"}},
		"bad depend":    {Compose: ok.Compose, DependsOn: []string{"Bad_Name"}},
		"local git":     {Compose: ok.Compose, Source: &nagiv1.Source{GitUrl: "/srv/repo@x:y"}},
		"git token":     {Compose: ok.Compose, Source: &nagiv1.Source{GitUrl: "https://ghp_x@github.com/a/b.git"}},
		"git password":  {Compose: ok.Compose, Source: &nagiv1.Source{GitUrl: "http://u:p@git.example.com/a/b.git"}},
		"git loopback":  {Compose: ok.Compose, Source: &nagiv1.Source{GitUrl: "http://127.0.0.1:8080/a.git"}},
		"git localhost": {Compose: ok.Compose, Source: &nagiv1.Source{GitUrl: "git@localhost:a.git"}},
		"dash service":  {Compose: "services:\n  -pother:\n    image: nginx\n"},
	}
	for name, cfg := range cases {
		if _, err := Validate(ctx, cfg, "web", nil, dir, "nagi-test"); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	// compose 自己接受以 - 开头的服务名（Load 读取已保存的配置时照常），只是 Validate 不让保存。
	if _, err := LoadCompose(ctx, cases["dash service"].GetCompose(), nil, dir, "nagi-test"); err != nil {
		t.Errorf("LoadCompose: %v", err)
	}
	if _, err := Validate(ctx, &nagiv1.ContainerConfig{Compose: "services:\n  web-1:\n    image: nginx\n"}, "web", nil, dir, "nagi-test"); err != nil {
		t.Errorf("服务名中间的 - 照常: %v", err)
	}
}

func TestLocalGitHost(t *testing.T) {
	for _, u := range []string{
		"http://127.0.0.1/a.git", "https://localhost:3000/a.git", "https://LOCALHOST./a", "http://x.localhost/a",
		"ssh://git@[::1]:22/a.git", "ssh://git@127.1.2.3/a", "git@localhost:a.git", "git@127.0.0.1:a.git",
		"http://0.0.0.0/a", "http://169.254.169.254/latest", "https://[fe80::1]/a", "http://[::ffff:127.0.0.1]/a",
		"http://224.0.0.1/a",
	} {
		if !localGitHost(u) {
			t.Errorf("%s 应该被拒绝", u)
		}
	}
	for _, u := range []string{
		"https://github.com/a/b.git", "git@github.com:a/b.git", "ssh://git@10.0.0.5:2222/a.git",
		"http://192.168.1.10/a.git", "https://[2001:db8::1]/a", "https://localhost.example.com/a",
	} {
		if localGitHost(u) {
			t.Errorf("%s 不应该被拒绝", u)
		}
	}
}

func TestRedactGitURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/a/b.git":           "https://github.com/a/b.git",
		"https://ghp_x@github.com/a/b.git":     "https://github.com/a/b.git",
		"https://u:p@git.example.com:8443/a/b": "https://git.example.com:8443/a/b",
		"http://u:p@host":                      "http://host",
		"https://github.com/a/b@c":             "https://github.com/a/b@c",
		"ssh://git@github.com/a/b.git":         "ssh://git@github.com/a/b.git",
		"ssh://git:secret@github.com/a/b.git":  "ssh://git@github.com/a/b.git",
		"git@github.com:a/b.git":               "git@github.com:a/b.git",
	} {
		if got := RedactGitURL(in); got != want {
			t.Errorf("%q = %q，应为 %q", in, got, want)
		}
	}
}

// 共享变量可以在 compose 里引用，同名时以容器自己的变量为准。
func TestSharedEnv(t *testing.T) {
	ctx := context.Background()
	shared := []*nagiv1.EnvVar{{Key: "TAG", Value: "1"}, {Key: "DB_PASS", Value: "x"}}
	cfg := &nagiv1.ContainerConfig{Compose: "services:\n  api:\n    image: app:${TAG}\n    environment:\n      P: ${DB_PASS}\n"}
	proj, err := Validate(ctx, cfg, "api", shared, t.TempDir(), "nagi-test")
	if err != nil {
		t.Fatal(err)
	}
	if proj.Services["api"].Image != "app:1" {
		t.Fatalf("shared: %q", proj.Services["api"].Image)
	}
	cfg.Env = []*nagiv1.EnvVar{{Key: "TAG", Value: "2"}}
	if proj, _ = Validate(ctx, cfg, "api", shared, t.TempDir(), "nagi-test"); proj.Services["api"].Image != "app:2" {
		t.Fatalf("container should win: %q", proj.Services["api"].Image)
	}
	// TAG 被容器自己的变量覆盖，改共享的 TAG 不影响它；改 DB_PASS 影响。
	changedTag := []*nagiv1.EnvVar{{Key: "TAG", Value: "9"}, {Key: "DB_PASS", Value: "x"}}
	changedPass := []*nagiv1.EnvVar{{Key: "TAG", Value: "1"}, {Key: "DB_PASS", Value: "y"}}
	if SharedEnvChanged(cfg, "api", shared, changedTag) {
		t.Fatal("TAG is overridden by the container")
	}
	if !SharedEnvChanged(cfg, "api", shared, changedPass) {
		t.Fatal("DB_PASS change should be noticed")
	}
	other := &nagiv1.ContainerConfig{Compose: "services:\n  web:\n    image: nginx\n"}
	if SharedEnvChanged(other, "web", shared, changedPass) {
		t.Fatal("web does not reference DB_PASS")
	}
}

func TestContainerName(t *testing.T) {
	for _, ok := range []string{"web", "api-v2", "a", "db1"} {
		if CheckContainerName(ok) != nil {
			t.Errorf("%s should be valid", ok)
		}
	}
	for _, bad := range []string{"", "Web", "-web", "web-", "a_b", "a.b", "abcdefghijabcdefghijabcdefghijabc"} {
		if CheckContainerName(bad) == nil {
			t.Errorf("%q should be invalid", bad)
		}
	}
}

func TestUnmanagedVolumes(t *testing.T) {
	text := `services:
  app:
    image: nginx
    network_mode: host
    volumes: [data:/a, ext:/b, nfs:/c]
  db:
    image: postgres
volumes:
  data: {}
  ext:
    external: true
  nfs:
    driver_opts: {type: nfs, o: "addr=10.0.0.1", device: ":/x"}
`
	cp, err := LoadCompose(context.Background(), text, nil, t.TempDir(), "nagi-p-m")
	if err != nil {
		t.Fatal(err)
	}
	if got := UnmanagedVolumes(cp); len(got) != 2 || got[0] != "ext" || got[1] != "nfs" {
		t.Fatalf("unmanaged volumes: %v", got)
	}
	if got := HostNetworkServices(cp); len(got) != 1 || got[0] != "app" {
		t.Fatalf("host network services: %v", got)
	}
}

// 表单里的命令原样交给容器里的 shell，$ 不能被 compose 当成变量替换掉。
func TestFormCommandKeepsDollar(t *testing.T) {
	cfg := &nagiv1.ContainerConfig{Form: &nagiv1.ImageForm{Image: "alpine", Command: `sh -c 'echo $HOME ${USER}'`, HealthCommand: "test -n $HOME"}}
	cp, err := Load(context.Background(), cfg, "app", nil, t.TempDir(), "test")
	if err != nil {
		t.Fatal(err)
	}
	svc := cp.Services["app"]
	if got := strings.Join(svc.Command, " "); !strings.Contains(got, "echo $HOME ${USER}") {
		t.Fatalf("command = %q", got)
	}
	if got := strings.Join(svc.HealthCheck.Test, " "); !strings.Contains(got, "test -n $HOME") {
		t.Fatalf("healthcheck = %q", got)
	}
}

func TestFormLimitsAndHealth(t *testing.T) {
	cfg := &nagiv1.ContainerConfig{Form: &nagiv1.ImageForm{
		Image: "nginx:alpine", MemoryMb: 256, Cpus: 0.5, HealthCommand: "wget -qO- localhost", HealthIntervalSeconds: 15,
	}}
	proj, err := Validate(context.Background(), cfg, "app", nil, t.TempDir(), "nagi-test")
	if err != nil {
		t.Fatal(err)
	}
	svc := proj.Services["app"]
	if svc.MemLimit != 256<<20 || svc.CPUS != 0.5 {
		t.Fatalf("资源限制不对：mem=%d cpus=%v", svc.MemLimit, svc.CPUS)
	}
	if svc.HealthCheck == nil || len(svc.HealthCheck.Test) != 2 || svc.HealthCheck.Test[1] != "wget -qO- localhost" ||
		svc.HealthCheck.Interval == nil || time.Duration(*svc.HealthCheck.Interval) != 15*time.Second {
		t.Fatalf("健康检查不对：%+v", svc.HealthCheck)
	}
}

// 没有 health_mode 的旧配置生成的 compose 和 v0.37.6 一字不差（期望值由 v0.37.6 的 formCompose 生成）：
// 升级后重新部署，compose 不会因为健康检查变了就重建已有的容器，旧的命令仍用 sh -c 执行，空的仍沿用镜像的。
func TestLegacyHealthCommandUnchanged(t *testing.T) {
	for _, c := range []struct {
		form *nagiv1.ImageForm
		want string
	}{
		{&nagiv1.ImageForm{Image: "nginx:alpine", HealthCommand: "wget -qO- http://localhost/$PATH || exit 1", HealthIntervalSeconds: 15},
			"# 由镜像表单生成\nservices:\n    web:\n        healthcheck:\n            interval: 15s\n            retries: 3\n            start_period: 15s\n            test:\n                - CMD-SHELL\n                - wget -qO- http://localhost/$$PATH || exit 1\n            timeout: 10s\n        image: nginx:alpine\n"},
		{&nagiv1.ImageForm{Image: "nginx:alpine", HealthCommand: "true"},
			"# 由镜像表单生成\nservices:\n    web:\n        healthcheck:\n            interval: 30s\n            retries: 3\n            start_period: 30s\n            test:\n                - CMD-SHELL\n                - \"true\"\n            timeout: 10s\n        image: nginx:alpine\n"},
		// 旧配置没填命令时只写了间隔也不生成健康检查（v0.37.6 就是这样），沿用镜像的。
		{&nagiv1.ImageForm{Image: "nginx:alpine", HealthIntervalSeconds: 5}, "# 由镜像表单生成\nservices:\n    web:\n        image: nginx:alpine\n"},
	} {
		got, err := formCompose(c.form, "web")
		if err != nil || got != c.want {
			t.Errorf("%v：\n%s\n应为\n%s（err %v）", c.form, got, c.want, err)
		}
		if NeedsHealthModes(c.form) {
			t.Errorf("%v：旧写法不需要节点支持新的健康检查方式", c.form)
		}
	}
}

// 四种方式和时间参数按 compose 解析后的结果核对（Docker 拿到的就是这些）。
func TestHealthModes(t *testing.T) {
	load := func(f *nagiv1.ImageForm) *types.HealthCheckConfig {
		t.Helper()
		f.Image = "gcr.io/distroless/static"
		cp, err := Validate(context.Background(), &nagiv1.ContainerConfig{Form: f}, "app", nil, t.TempDir(), "nagi-test")
		if err != nil {
			t.Fatalf("%v: %v", f, err)
		}
		return cp.Services["app"].HealthCheck
	}
	dur := func(d *types.Duration) time.Duration {
		if d == nil {
			return -1
		}
		return time.Duration(*d)
	}
	cmd := load(&nagiv1.ImageForm{HealthMode: nagiv1.HealthMode_HEALTH_MODE_CMD, HealthArgs: []string{"/healthcheck", "--url", "http://localhost/$x"},
		HealthIntervalSeconds: 7, HealthTimeoutSeconds: 4, HealthRetries: 5, HealthStartPeriodSeconds: 60})
	if strings.Join(cmd.Test, "|") != "CMD|/healthcheck|--url|http://localhost/$x" || dur(cmd.Interval) != 7*time.Second ||
		dur(cmd.Timeout) != 4*time.Second || cmd.Retries == nil || *cmd.Retries != 5 || dur(cmd.StartPeriod) != time.Minute {
		t.Fatalf("CMD：%+v", cmd)
	}
	sh := load(&nagiv1.ImageForm{HealthMode: nagiv1.HealthMode_HEALTH_MODE_CMD_SHELL, HealthCommand: "test -f /ok", HealthIntervalSeconds: 20})
	if strings.Join(sh.Test, "|") != "CMD-SHELL|test -f /ok" || dur(sh.Interval) != 20*time.Second || dur(sh.Timeout) != 10*time.Second ||
		*sh.Retries != 3 || dur(sh.StartPeriod) != 20*time.Second {
		t.Fatalf("CMD-SHELL 的默认值：%+v", sh)
	}
	if off := load(&nagiv1.ImageForm{HealthMode: nagiv1.HealthMode_HEALTH_MODE_DISABLED, HealthCommand: "ignored"}); off == nil || !off.Disable {
		t.Fatalf("关闭应写 disable：%+v", off)
	}
	if inh := load(&nagiv1.ImageForm{HealthMode: nagiv1.HealthMode_HEALTH_MODE_INHERIT, HealthCommand: "ignored"}); inh != nil {
		t.Fatalf("继承且没改时间参数时不写健康检查：%+v", inh)
	}
	// 继承时只改填了的时间参数，test 留空（Docker 沿用镜像的 test 和没填的参数）。
	inh := load(&nagiv1.ImageForm{HealthMode: nagiv1.HealthMode_HEALTH_MODE_INHERIT, HealthRetries: 2, HealthStartPeriodSeconds: 90})
	if inh == nil || len(inh.Test) != 0 || inh.Interval != nil || inh.Timeout != nil || *inh.Retries != 2 || dur(inh.StartPeriod) != 90*time.Second {
		t.Fatalf("继承的时间参数：%+v", inh)
	}

	for _, f := range []*nagiv1.ImageForm{
		{Image: "x", HealthMode: nagiv1.HealthMode_HEALTH_MODE_CMD},
		{Image: "x", HealthMode: nagiv1.HealthMode_HEALTH_MODE_CMD, HealthArgs: []string{" "}},
		{Image: "x", HealthMode: nagiv1.HealthMode_HEALTH_MODE_CMD_SHELL},
		{Image: "x", HealthMode: nagiv1.HealthMode_HEALTH_MODE_CMD_SHELL, HealthCommand: "true", HealthIntervalSeconds: 86401},
		{Image: "x", HealthMode: nagiv1.HealthMode_HEALTH_MODE_INHERIT, HealthRetries: 101},
		{Image: "x", HealthMode: 99},
	} {
		if _, err := formCompose(f, "app"); err == nil {
			t.Errorf("%v 应该被拒绝", f)
		}
	}

	// 旧版本的节点只认 health_command 和间隔：生成的健康检查和旧写法不一样时才要求节点支持。
	for _, c := range []struct {
		f    *nagiv1.ImageForm
		need bool
	}{
		{&nagiv1.ImageForm{HealthMode: nagiv1.HealthMode_HEALTH_MODE_CMD_SHELL, HealthCommand: "true", HealthIntervalSeconds: 15}, false},
		{&nagiv1.ImageForm{HealthMode: nagiv1.HealthMode_HEALTH_MODE_INHERIT}, false},
		{&nagiv1.ImageForm{HealthMode: nagiv1.HealthMode_HEALTH_MODE_CMD_SHELL, HealthCommand: "true", HealthRetries: 5}, true},
		{&nagiv1.ImageForm{HealthMode: nagiv1.HealthMode_HEALTH_MODE_CMD, HealthArgs: []string{"/probe"}}, true},
		{&nagiv1.ImageForm{HealthMode: nagiv1.HealthMode_HEALTH_MODE_DISABLED}, true},
		{&nagiv1.ImageForm{HealthMode: nagiv1.HealthMode_HEALTH_MODE_INHERIT, HealthCommand: "old"}, true},
		{&nagiv1.ImageForm{HealthMode: nagiv1.HealthMode_HEALTH_MODE_INHERIT, HealthIntervalSeconds: 5}, true},
	} {
		if got := NeedsHealthModes(c.f); got != c.need {
			t.Errorf("NeedsHealthModes(%v) = %v，应为 %v", c.f, got, c.need)
		}
	}
}

func TestInternalPorts(t *testing.T) {
	got, err := CleanInternalPorts([]string{" pg:5432 ", "db.umami:3306", "pg:5432", ""})
	if err != nil || strings.Join(got, ",") != "pg:5432,db.umami:3306" {
		t.Fatalf("clean: %v %v", got, err)
	}
	for _, bad := range []string{"pg", "pg:0", "pg:70000", "PG:1", "a.b.c:1", "dns:53/sctp", "dns:53/"} {
		if _, err := CleanInternalPorts([]string{bad}); err == nil {
			t.Errorf("%q should be invalid", bad)
		}
	}
	if m := InternalPortMap(got); len(m["pg"]) != 1 || m["db.umami"][0] != 3306 {
		t.Fatalf("map: %v", m)
	}

	// UDP 加 /udp；/tcp 去掉，和不带后缀的算同一个。
	got, err = CleanInternalPorts([]string{"dns:53/udp", "dns:53", "dns:53/tcp", "vpn.wg:51820/udp"})
	if err != nil || strings.Join(got, ",") != "dns:53/udp,dns:53,vpn.wg:51820/udp" {
		t.Fatalf("clean udp: %v %v", got, err)
	}
	tcp, udp := InternalPortMap(got), InternalUDPPortMap(got)
	if len(tcp) != 1 || len(tcp["dns"]) != 1 || tcp["dns"][0] != 53 {
		t.Fatalf("tcp map: %v", tcp)
	}
	if len(udp["dns"]) != 1 || udp["dns"][0] != 53 || udp["vpn.wg"][0] != 51820 {
		t.Fatalf("udp map: %v", udp)
	}
}

// compose 里的端口：网站端口按 http，其余原样；没写对外端口的跳过。
func TestComposePorts(t *testing.T) {
	cp, err := LoadCompose(context.Background(),
		"services:\n  web:\n    image: x\n    ports: [\"38080:80\", \"35353:53/udp\", \"9000\"]\n  db:\n    image: y\n    network_mode: host\n    ports: [\"5432:5432\"]\n",
		nil, t.TempDir(), "nagi-p-web")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]ComposePort{}
	for _, p := range ComposePorts("web", cp) {
		got[p.Key] = p
	}
	if len(got) != 3 {
		t.Fatalf("ports: %v", got)
	}
	if p := got["web/80/tcp"]; p.Skip != nil || p.Route.GetProtocol() != ProtoHTTP || !p.Guessed || p.Route.GetPublished() != 38080 {
		t.Fatalf("http: %+v", p)
	}
	if p := got["web/53/udp"]; p.Skip != nil || p.Route.GetProtocol() != ProtoUDP {
		t.Fatalf("udp: %+v", p)
	}
	if p := got["web/9000/tcp"]; p.Skip == nil {
		t.Fatalf("no published port should be skipped: %+v", p)
	}
	if NewRouteName(got["web/80/tcp"].Route, map[string]bool{"web-80": true}) != "web-80-2" {
		t.Fatal("route name")
	}
}

// 只绑定在本机地址的端口不导入（Caddy 不认 host_ip，导入就会对外开放），其他地址照常导入。
func TestComposePortsLoopback(t *testing.T) {
	cp, err := LoadCompose(context.Background(),
		"services:\n  db:\n    image: y\n    ports: [\"127.0.0.1:5432:5432\", \"[::1]:6379:6379\", \"0.0.0.0:8080:80\"]\n  cache:\n    image: z\n    ports:\n      - target: 11211\n        published: \"11211\"\n        host_ip: 127.0.0.2\n",
		nil, t.TempDir(), "nagi-p-db")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]ComposePort{}
	for _, p := range ComposePorts("db", cp) {
		got[p.Key] = p
	}
	for _, k := range []string{"db/5432/tcp", "db/6379/tcp", "cache/11211/tcp"} {
		if p, ok := got[k]; !ok || p.Skip == nil || p.Route != nil {
			t.Errorf("%s 只绑定在本机地址，不应导入：%+v", k, p)
		}
	}
	if p := got["db/80/tcp"]; p.Skip != nil || p.Route.GetPublished() != 8080 {
		t.Errorf("0.0.0.0 的端口应照常导入：%+v", p)
	}
	for host, want := range map[string]bool{"127.0.0.1": true, "127.1.2.3": true, "::1": true, "[::1]": true, "localhost": true,
		"0.0.0.0": false, "": false, "192.168.1.2": false, "::ffff:127.0.0.1": true} {
		if LoopbackHost(host) != want {
			t.Errorf("LoopbackHost(%q) 应为 %v", host, want)
		}
	}
}
