package api

import (
	"strings"
	"testing"

	nagiv1 "github.com/SIPC/nagi/internal/proto/nagi/v1"
	"github.com/SIPC/nagi/internal/server/auth"
)

// 节点终端的登录用户（见 docs/node-access.md#终端）：root 照旧；旧版本的节点（v0.37.7、v0.37.6 不报 shell_user）不认识
// NodeShellStart.user，发过去会悄悄以 root 登录，所以面板直接拒绝，界面退回 root；不合规的用户名面板先拦下。
func TestNodeShellUser(t *testing.T) {
	newNode := &nagiv1.NodeInfo{ShellUser: true, ShellUsers: []string{"ink"}}
	oldNode := &nagiv1.NodeInfo{NodeAccess: true}
	noLogin := &nagiv1.NodeInfo{NodeAccess: true, ShellUserError: "系统里没有 login 程序"}
	for _, info := range []*nagiv1.NodeInfo{newNode, oldNode, noLogin, nil} {
		for _, root := range []string{"", "root"} {
			if got, err := nodeShellUser(info, root); err != nil || got != "" {
				t.Errorf("%v %q：root 总是可以，得到 %q %v", info, root, got, err)
			}
		}
	}
	if got, err := nodeShellUser(newNode, "ink"); err != nil || got != "ink" {
		t.Errorf("新节点：%q %v", got, err)
	}
	// 不在上报列表里的用户也可以（手动输入），由节点核对是否存在。
	if got, err := nodeShellUser(newNode, "deploy"); err != nil || got != "deploy" {
		t.Errorf("手动输入：%q %v", got, err)
	}
	for info, want := range map[*nagiv1.NodeInfo]string{oldNode: "节点版本过低，升级后才能选择登录用户", noLogin: "节点不能以其他用户登录：系统里没有 login 程序"} {
		if _, err := nodeShellUser(info, "ink"); err == nil || err.Error() != want {
			t.Errorf("%v：应该拒绝「%s」，得到 %v", info, want, err)
		}
	}
	if _, err := nodeShellUser(nil, "ink"); err == nil {
		t.Error("没有上报时不能发非 root 的用户")
	}
	for _, bad := range []string{"-froot", "-f root", ".x", "ink;id", "a b", "ink\n", "x\x00", strings.Repeat("a", 33)} {
		if _, err := nodeShellUser(newNode, bad); err == nil || !strings.Contains(err.Error(), "用户名只能用") {
			t.Errorf("%q：应该拒绝，得到 %v", bad, err)
		}
	}
}

// 节点上的用户名只给能打开节点终端的人。
func TestNodeShellUsersHidden(t *testing.T) {
	n := &nagiv1.Node{Info: &nagiv1.NodeInfo{ShellUser: true, ShellUsers: []string{"ink"}}}
	cleanNodeInfo(memberAccess(auth.PresetOperator), n)
	if len(n.Info.ShellUsers) != 0 || !n.Info.ShellUser {
		t.Errorf("没有节点终端权限时不该看到用户名：%v", n.Info)
	}
	n = &nagiv1.Node{Info: &nagiv1.NodeInfo{ShellUser: true, ShellUsers: []string{"ink"}}}
	cleanNodeInfo(memberAccess(auth.PermsOf(auth.PermNodeView, auth.PermNodeRoot)), n)
	if len(n.Info.ShellUsers) != 1 {
		t.Errorf("有节点终端权限时应该看到用户名：%v", n.Info)
	}
}
