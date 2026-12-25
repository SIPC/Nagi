package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SIPC/nagi/internal/agent"
)

// fakeSystemd 准备一个假的 systemctl（把动作记到文件里，服务都在运行）和服务配置，返回读取动作的函数。
func fakeSystemd(t *testing.T, units map[string]string) func() string {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	script := "#!/bin/sh\nif [ \"$1\" = is-active ]; then echo active; else echo \"$@\" >> " + calls + "; fi\n"
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, exec := range units {
		if err := os.WriteFile(filepath.Join(dir, name+".service"), []byte("[Service]\nExecStart="+exec+"\nRestart=always\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	oldUnit, oldSystemd, oldSettle := unitDir, systemdDir, settle
	unitDir, systemdDir, settle = dir, dir, 0
	t.Cleanup(func() { unitDir, systemdDir, settle = oldUnit, oldSystemd, oldSettle })
	return func() string {
		b, _ := os.ReadFile(calls)
		return strings.TrimSpace(string(b))
	}
}

func runService(args ...string) error {
	for _, c := range serviceCmds() {
		if c.Name() == args[0] {
			c.SetArgs(args[1:])
			c.SilenceUsage, c.SilenceErrors = true, true
			return c.Execute()
		}
	}
	panic(args[0])
}

// 默认操作装好的全部服务，写了 server 或 agent 时只操作那一个；没装的报错，不去碰别的服务。
func TestServiceSelection(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("需要 root")
	}
	calls := fakeSystemd(t, map[string]string{
		"nagi-server": "/usr/local/bin/nagi server --no-agent --data-dir /nonexistent/panel",
		"nagi-agent":  "/usr/local/bin/nagi agent --data-dir /nonexistent/node",
	})
	if err := runService("restart"); err != nil {
		t.Fatal(err)
	}
	if err := runService("start", "agent"); err != nil {
		t.Fatal(err)
	}
	if got, want := calls(), "restart nagi-server nagi-agent\nstart nagi-agent"; got != want {
		t.Errorf("systemctl 收到 %q，应该是 %q", got, want)
	}

	calls = fakeSystemd(t, map[string]string{"nagi-agent": "/usr/local/bin/nagi agent"})
	if err := runService("stop", "server"); err == nil || calls() != "" {
		t.Errorf("没有安装面板时应该报错、什么都不做：%v，%q", err, calls())
	}
}

// 持有顶替容器的租约时拒绝停止（面板自带的节点也一样），--force 才停；租约在另一个节点上时照常停止。
func TestStopRefusesHeldFailover(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("需要 root")
	}
	dataDir := t.TempDir()
	node := filepath.Join(dataDir, "agent")
	calls := fakeSystemd(t, map[string]string{"nagi-server": "/usr/local/bin/nagi server --data-dir " + dataDir + " --port 28443"})
	// 固定的 WireGuard 私钥和对应的公钥（RFC 7748 第 6.1 节的 Alice）。
	const private, public = "dwdtCnMYpX08FsFyUbJmRd9ML4frwJkqsXf7pR25LCo=", "hSDwCYkwp1R0i33ctD73Wg2/Og0mOBr066SpjqqbTmo="
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(node, "identity", "wireguard.key"), private)
	const other = "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	hold := func(holder string) {
		write(filepath.Join(node, "failover", "p1-db.json"),
			`{"config":{"projectId":"p1","projectName":"商店","container":"db"},"holder":"`+holder+`","epoch":3}`)
	}

	hold(public)
	if held, err := agent.HeldContainers(node); err != nil || len(held) != 1 || held[0] != "商店 / db" {
		t.Fatalf("应该列出持有的容器：%v，%v", held, err)
	}
	if err := runService("stop"); err == nil || !strings.Contains(err.Error(), "商店 / db") || calls() != "" {
		t.Fatalf("持有租约时应该拒绝停止：%v，%q", err, calls())
	}
	if err := runService("stop", "--force"); err != nil || calls() != "stop nagi-server" {
		t.Fatalf("加了 --force 应该停止：%v，%q", err, calls())
	}
	hold(other)
	if err := runService("stop"); err != nil {
		t.Fatalf("租约在另一个节点上时应该能停止：%v", err)
	}
}
