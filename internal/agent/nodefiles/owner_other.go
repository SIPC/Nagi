//go:build !linux

package nodefiles

import (
	"io/fs"
	"syscall"
)

func changeTime(*syscall.Stat_t) int64 { return 0 }

func fileOwner(fs.FileInfo) (uid, gid int) { return -1, -1 }
