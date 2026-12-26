//go:build unix

package release

import (
	"os"
	"syscall"
)

func replaceProcess(exe string) error {
	return syscall.Exec(exe, os.Args, os.Environ())
}
