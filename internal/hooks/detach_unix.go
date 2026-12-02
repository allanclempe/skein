//go:build !windows

package hooks

import "syscall"

// detachAttr starts the child in a session of its own, without a
// controlling terminal, so signals sent to the harness's process group
// (Ctrl-C) do not reach it.
func detachAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }
