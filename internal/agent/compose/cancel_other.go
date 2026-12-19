//go:build !linux

package compose

import "os/exec"

func cancelWithPlugin(*exec.Cmd) {}
