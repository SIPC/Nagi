package i18n

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestParse(t *testing.T) {
	cases := map[string]Lang{
		"":                        Zh,
		"en":                      En,
		"en-US,en;q=0.9":          En,
		"zh-CN,zh;q=0.9,en;q=0.8": Zh,
		"fr-FR,en;q=0.5,zh;q=0.4": En,
		"zh;q=0.3,en-GB;q=0.7":    En,
		"de, ja":                  Zh,
		"zh-Hant-TW":              Zh,
		"en;q=0, zh-TW;q=0.5":     Zh,
		" EN-us ; q=1 ":           En,
		"*":                       Zh,
	}
	for in, want := range cases {
		if got := Parse(in); got != want {
			t.Errorf("Parse(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestContext(t *testing.T) {
	if FromContext(context.Background()) != Zh {
		t.Fatal("默认应该是中文")
	}
	if FromContext(WithLang(context.Background(), En)) != En {
		t.Fatal("没有取到 ctx 里的语言")
	}
}

func withCatalog(t *testing.T, entries map[string]string) {
	t.Helper()
	old := catalogs[En]
	m := map[string]string{}
	for k, v := range old {
		m[k] = v
	}
	for k, v := range entries {
		m[k] = v
	}
	catalogs[En] = m
	t.Cleanup(func() { catalogs[En] = old })
}

type wrapper struct{ err error }

func (w wrapper) Error() string { return w.err.Error() }
func (w wrapper) Unwrap() error { return w.err }

func TestLocalize(t *testing.T) {
	withCatalog(t, map[string]string{
		"节点 %s 不在线":       "Node %s is offline",
		"部署失败：%w":         "Deploy failed: %w",
		"未登录":             "Not signed in",
		"%[1]s 有 %[2]d 个": "%[2]d in %[1]s",
	})
	base := errors.New("底层错误")
	offline := Errorf("节点 %s 不在线", "n1")
	wrapped := Errorf("部署失败：%w", offline)

	if got := offline.Error(); got != "节点 n1 不在线" {
		t.Errorf("Error() = %q", got)
	}
	if got := Localize(En, offline); got != "Node n1 is offline" {
		t.Errorf("Localize = %q", got)
	}
	if got := Localize(Zh, offline); got != "节点 n1 不在线" {
		t.Errorf("Localize(Zh) = %q", got)
	}
	// 被包着的错误也换成译文，errors.Is 照常可用。
	if got := Localize(En, wrapped); got != "Deploy failed: Node n1 is offline" {
		t.Errorf("嵌套 = %q", got)
	}
	if got := wrapped.Error(); got != "部署失败：节点 n1 不在线" {
		t.Errorf("嵌套 Error() = %q", got)
	}
	if !errors.Is(wrapped, offline) {
		t.Error("errors.Is 应该能找到被包着的错误")
	}
	inner := Errorf("部署失败：%w", base)
	if !errors.Is(inner, base) {
		t.Error("errors.Is 应该能找到 %w 包着的普通错误")
	}
	if got := Localize(En, inner); got != "Deploy failed: 底层错误" {
		t.Errorf("没有译文的参数应原样显示，got %q", got)
	}
	// 文字相同的包装（例如参数错误类型）穿透；文字不同的包装不穿透。
	if got := Localize(En, wrapper{offline}); got != "Node n1 is offline" {
		t.Errorf("透明包装 = %q", got)
	}
	if got := Localize(En, fmt.Errorf("外层：%w", offline)); got != "外层：节点 n1 不在线" {
		t.Errorf("普通包装 = %q", got)
	}
	// New 不按格式串解释；普通错误整条文字有译文时也换。
	if got := Localize(En, New("未登录")); got != "Not signed in" {
		t.Errorf("New = %q", got)
	}
	if got := Localize(En, New("100% 完成")); got != "100% 完成" {
		t.Errorf("New 带 %% = %q", got)
	}
	if got := Localize(En, errors.New("未登录")); got != "Not signed in" {
		t.Errorf("整条匹配 = %q", got)
	}
	if got := Sprintf(En, "%[1]s 有 %[2]d 个", "a", 3); got != "3 in a" {
		t.Errorf("调整顺序 = %q", got)
	}
	if got := T(WithLang(context.Background(), En), "节点 %s 不在线", "n2"); got != "Node n2 is offline" {
		t.Errorf("T = %q", got)
	}
	if Localize(En, nil) != "" {
		t.Error("nil 应返回空")
	}
}

// 节点返回的消息只有文字：按格式串反推参数再翻译，参数本身也翻译。
func TestText(t *testing.T) {
	withCatalog(t, map[string]string{
		"节点 %s 不在线":       "Node %s is offline",
		"%[1]s 有 %[2]d 个": "%[2]d in %[1]s",
		"容器 %s 未能部署：%v":   "Container %s couldn't deploy: %v",
		"磁盘已满":            "The disk is full",
		"进度 100%% 完成：%s":  "100%% done: %s",
		"版本 %d 不存在":       "Version %d not found",
	})
	cases := map[string]string{
		"节点 n1 不在线":        "Node n1 is offline",
		"web 有 3 个":        "3 in web",
		"容器 web 未能部署：磁盘已满": "Container web couldn't deploy: The disk is full",
		"容器 web 未能部署：底层错误": "Container web couldn't deploy: 底层错误",
		"进度 100% 完成：好了":    "100% done: 好了",
		"版本 abc 不存在":       "版本 abc 不存在", // %d 只对上数字
		"外层：节点 n1 不在线":     "外层：节点 n1 不在线",
		"没有译文":             "没有译文",
	}
	for in, want := range cases {
		if got := Text(En, in); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
		if got := Text(Zh, in); got != in {
			t.Errorf("Text(Zh, %q) = %q", in, got)
		}
	}
	if got := Localize(En, errors.New("节点 n2 不在线")); got != "Node n2 is offline" {
		t.Errorf("普通错误按格式串翻译 = %q", got)
	}
}

func TestDetail(t *testing.T) {
	withCatalog(t, map[string]string{"无法连接 GitHub": "Can't reach GitHub"})
	cause := errors.New("dial tcp: i/o timeout")
	err := Detail(New("无法连接 GitHub"), cause)
	if got := Localize(En, err); got != "Can't reach GitHub" {
		t.Errorf("Localize(En) = %q", got)
	}
	if got := Localize(Zh, err); got != "无法连接 GitHub" {
		t.Errorf("Localize(Zh) = %q", got)
	}
	if got := err.Error(); got != "无法连接 GitHub（dial tcp: i/o timeout）" {
		t.Errorf("Error() = %q", got)
	}
	if !errors.Is(err, cause) {
		t.Error("errors.Is 应该能找到底层原因")
	}
	if Detail(New("x"), nil).Error() != "x" {
		t.Error("没有原因时就是原来的错误")
	}
}

// 命令行的语言：NAGI_LANG → 系统语言 → 安装时记下的 → 中文；中文以外的语言用英文。
func TestFromEnv(t *testing.T) {
	old := langFile
	defer func() { langFile = old }()
	langFile = filepath.Join(t.TempDir(), "lang")
	for _, k := range []string{"NAGI_LANG", "LC_ALL", "LC_MESSAGES", "LANG"} {
		t.Setenv(k, "")
	}
	check := func(name string, want Lang) {
		t.Helper()
		if got := FromEnv(); got != want {
			t.Errorf("%s：%s，应为 %s", name, got, want)
		}
	}
	check("都没有", Zh)
	t.Setenv("LANG", "C.UTF-8")
	check("C.UTF-8", Zh)
	if err := os.WriteFile(langFile, []byte("en\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	check("安装时选了英文", En)
	t.Setenv("LANG", "zh_CN.UTF-8")
	check("系统语言优先于安装时记下的", Zh)
	t.Setenv("LANG", "de_DE.UTF-8")
	check("其他语言", En)
	t.Setenv("NAGI_LANG", "zh-CN")
	check("NAGI_LANG 优先", Zh)
}
