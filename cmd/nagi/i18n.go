package main

import (
	"fmt"
	"regexp"

	"github.com/SIPC/nagi/internal/pkg/i18n"
	"github.com/spf13/cobra"
)

// lang 是命令行输出的语言：环境变量 NAGI_LANG 优先，其次是系统语言（见 docs/ui.md#多语言）。日志不翻译。
var lang = i18n.FromEnv()

// tr 按命令行的语言拼出文字，译文登记在 internal/pkg/i18n/en.go。
func tr(text string, args ...any) string { return i18n.Sprintf(lang, text, args...) }

// say 输出一行结果。
func say(text string, args ...any) { fmt.Println(tr(text, args...)) }

// usageZh 是 cobra 默认用法模板（只留本程序用得到的部分）的中文。
const usageZh = `用法：{{if .Runnable}}
  {{.UseLine}}{{end}}{{if .HasAvailableSubCommands}}
  {{.CommandPath}} [命令]

可用命令：{{range .Commands}}{{if (or .IsAvailableCommand (eq .Name "help"))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{if .HasAvailableLocalFlags}}

选项：
{{.LocalFlags.FlagUsages | trimTrailingWhitespaces | flagDefaultsZh}}{{end}}{{if .HasAvailableInheritedFlags}}

通用选项：
{{.InheritedFlags.FlagUsages | trimTrailingWhitespaces | flagDefaultsZh}}{{end}}{{if .HasAvailableSubCommands}}

用「{{.CommandPath}} [命令] --help」查看某个命令的说明。{{end}}
`

// flagDefault 是 pflag 在选项说明后面加的默认值。
var flagDefault = regexp.MustCompile(`(?m) \(default (.*)\)$`)

// localizeCobra 把 cobra 自带的文字（用法、help 和 completion 命令、--help 的说明）换成中文；英文就是 cobra 原来的文字。
// 要在所有命令都加好以后调用。
func localizeCobra(root *cobra.Command) {
	if lang != i18n.Zh {
		return
	}
	cobra.AddTemplateFunc("flagDefaultsZh", func(s string) string { return flagDefault.ReplaceAllString(s, "（默认 $1）") })
	root.SetUsageTemplate(usageZh)
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	for _, c := range root.Commands() {
		switch c.Name() {
		case "help":
			c.Short, c.Long = "查看命令的说明", "查看命令的说明，例如 nagi help panel add。"
		case "completion":
			c.Short, c.Long = "生成命令补全脚本", "生成指定 shell 的 nagi 命令补全脚本。"
			for _, s := range c.Commands() {
				s.Short = "生成 " + s.Name() + " 的命令补全脚本"
				s.Long = s.Short + "。"
				if f := s.Flags().Lookup("no-descriptions"); f != nil {
					f.Usage = "补全时不显示说明"
				}
			}
		}
	}
	localizeHelpFlag(root)
}

func localizeHelpFlag(c *cobra.Command) {
	c.InitDefaultHelpFlag()
	c.Flags().Lookup("help").Usage = "查看说明"
	for _, s := range c.Commands() {
		localizeHelpFlag(s)
	}
}

// cobraErrors 是 cobra 和 pflag 的参数错误（只有英文）对应的中文。
var cobraErrors = []struct {
	re *regexp.Regexp
	zh string
}{
	{regexp.MustCompile(`(?s)^unknown command (".*?") for "(.*?)".*$`), "未知命令 $1（$2 --help 查看用法）"},
	{regexp.MustCompile(`^unknown flag: (.*)$`), "未知选项 $1"},
	{regexp.MustCompile(`^unknown shorthand flag: '(.*)' in (.*)$`), "未知选项 -$1（$2）"},
	{regexp.MustCompile(`^flag needs an argument: ('.' in )?(-.*)$`), "选项 $2 需要一个值"},
	{regexp.MustCompile(`^invalid argument (".*") for "(.*)" flag: .*$`), "选项 $2 的值不正确：$1"},
	{regexp.MustCompile(`(?s)^invalid argument (".*?") for "(.*?)".*$`), "参数不正确：$1（$2 --help 查看用法）"},
	{regexp.MustCompile(`^bad flag syntax: (.*)$`), "选项的写法不正确：$1"},
	{regexp.MustCompile(`^accepts (\d+) arg\(s\), received (\d+)$`), "需要 $1 个参数，实际有 $2 个"},
	{regexp.MustCompile(`^accepts at most (\d+) arg\(s\), received (\d+)$`), "最多 $1 个参数，实际有 $2 个"},
}

// errText 返回错误在命令行语言下的文字。
func errText(err error) string {
	msg := i18n.Localize(lang, err)
	if lang == i18n.Zh {
		for _, e := range cobraErrors {
			if e.re.MatchString(msg) {
				return e.re.ReplaceAllString(msg, e.zh)
			}
		}
	}
	return msg
}
