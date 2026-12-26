package main

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	if err := runService("restart", "--force"); err != nil {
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

// 停止和重启节点（面板自带的也一样）前先问运行中的节点：持有顶替容器的租约时、问不到时都拒绝，--force 才继续；
// 节点同意时，连接要保持到 systemctl 做完，这期间节点不会再去顶替。
func TestStopAsksRunningNode(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("需要 root")
	}
	for _, action := range []string{"stop", "restart"} {
		t.Run(action, func(t *testing.T) {
			dataDir := t.TempDir()
			node := filepath.Join(dataDir, "agent")
			for _, d := range []string{"identity", "control"} {
				if err := os.MkdirAll(filepath.Join(node, d), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			calls := fakeSystemd(t, map[string]string{"nagi-server": "/usr/local/bin/nagi server --data-dir " + dataDir + " --port 28443"})
			if err := runService(action); err == nil || calls() != "" {
				t.Fatalf("问不到节点时应该拒绝：%v，%q", err, calls())
			}

			ln, err := net.Listen("unix", filepath.Join(node, "control", "stop.sock"))
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			reply := `{"held":["商店 / db"]}`
			released := make(chan string, 1) // 连接断开时 systemctl 已经收到的动作
			go func() {
				for {
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					_, _ = conn.Write([]byte(reply + "\n"))
					_, _ = io.Copy(io.Discard, conn)
					conn.Close()
					released <- calls()
				}
			}()
			if err := runService(action); err == nil || !strings.Contains(err.Error(), "商店 / db") || calls() != "" {
				t.Fatalf("持有租约时应该拒绝：%v，%q", err, calls())
			}
			<-released
			reply = `{}`
			if err := runService(action); err != nil {
				t.Fatal(err)
			}
			if got := <-released; got != action+" nagi-server" {
				t.Fatalf("systemctl 做完之前就放开了节点：%q", got)
			}
			ln.Close()
			if err := runService(action, "--force"); err != nil || calls() != action+" nagi-server\n"+action+" nagi-server" {
				t.Fatalf("加了 --force 应该直接执行：%v，%q", err, calls())
			}
		})
	}
}
