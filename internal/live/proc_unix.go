//go:build unix && !linux

package live

import (
	"os"
	"syscall"
)

// DetectHarnessProc returns the parent PID on non-Linux Unix systems without cgo.
func DetectHarnessProc() ProcInfo {
	return ProcInfo{PID: os.Getppid()}
}

// IsAlive reports whether pid exists on this host (signal 0).
func IsAlive(pid int, _ uint64) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
