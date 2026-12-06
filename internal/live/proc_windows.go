//go:build windows

package live

// DetectHarnessProc returns an empty ProcInfo on Windows so DeriveState
// degrades to StaleNoPIDWindow (ADR 0034) instead of checking an unsupported
// PID liveness probe.
func DetectHarnessProc() ProcInfo {
	return ProcInfo{}
}

// IsAlive falls back to false on Windows where /proc and POSIX signals are absent.
func IsAlive(int, uint64) bool { return false }
