package release

import (
	"errors"
	"sync"
)

var (
	execMu      sync.Mutex
	execBlocked bool
)

// BlockReexec 之后 Reexec 只返回错误：进程已经答应退出（见 nagi stop），不能再换成新程序继续运行。
// 只拦原地重启，不拦替换磁盘上的文件：升级已经换好文件时，下次启动就是新版本。
func BlockReexec() {
	execMu.Lock()
	execBlocked = true
	execMu.Unlock()
}

// Reexec 用新的可执行文件替换当前进程（进程号不变，systemd 和容器里都适用）。
func Reexec(exe string) error {
	execMu.Lock()
	defer execMu.Unlock()
	if execBlocked {
		return errors.New("nagi 正在停止，下次启动时使用新版本")
	}
	return replaceProcess(exe)
}
