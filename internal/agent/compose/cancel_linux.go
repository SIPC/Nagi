package compose

import (
	"os/exec"
	"syscall"
)

// docker 会另起 compose 插件。只停父进程时插件还会继续拉取并持有输出管道。
func cancelWithPlugin(cmd *exec.Cmd) {
	if cmd.Cancel == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
