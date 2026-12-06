//go:build windows

package live

import "os"

// DetectHarnessProc returns the parent PID on Windows.
func DetectHarnessProc() ProcInfo {
	return ProcInfo{PID: os.Getppid()}
}

// IsAlive falls back to false on Windows where /proc and POSIX signals are absent.
func IsAlive(int, uint64) bool { return false }
