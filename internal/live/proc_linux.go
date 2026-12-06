//go:build linux

package live

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var shellComms = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "fish": true,
	"dash": true, "ash": true, "ksh": true, "mksh": true,
}

// DetectHarnessProc walks up /proc from os.Getppid() to find the nearest
// non-shell ancestor process (skipping `sh -c` wrappers hooks run inside)
// and records its PID, start ticks (field 22 of /proc/<pid>/stat), and tty.
func DetectHarnessProc() ProcInfo {
	pid := os.Getppid()
	var fallback ProcInfo
	for depth := 0; depth < 8 && pid > 1; depth++ {
		st, ok := readProcStat(pid)
		if !ok {
			break
		}
		info := ProcInfo{PID: pid, StartTicks: st.startTicks, TTY: readProcTTY(pid)}
		if fallback.PID == 0 {
			fallback = info
		}
		if !shellComms[st.comm] {
			return info
		}
		if st.ppid <= 1 || st.ppid == pid {
			break
		}
		pid = st.ppid
	}
	return fallback
}

// IsAlive reports whether pid is running on this host and (when startTicks
// is non-zero) still has the same /proc/<pid>/stat start time, preventing
// false positives after PID reuse.
func IsAlive(pid int, startTicks uint64) bool {
	if pid <= 0 {
		return false
	}
	st, ok := readProcStat(pid)
	if !ok || st.state == 'Z' || st.state == 'X' {
		return false
	}
	if startTicks > 0 && st.startTicks != startTicks {
		return false
	}
	return true
}

type procStat struct {
	comm       string
	state      byte
	ppid       int
	startTicks uint64
}

// readProcStat parses /proc/<pid>/stat safely even when comm holds spaces
// or parentheses. After the last ')', fields start at index 0 = state (3),
// 1 = ppid (4), ..., 19 = starttime (22).
func readProcStat(pid int) (procStat, bool) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return procStat{}, false
	}
	s := string(raw)
	open := strings.IndexByte(s, '(')
	closeIdx := strings.LastIndexByte(s, ')')
	if open < 0 || closeIdx <= open || closeIdx+2 >= len(s) {
		return procStat{}, false
	}
	comm := s[open+1 : closeIdx]
	fields := strings.Fields(s[closeIdx+2:])
	if len(fields) < 20 {
		return procStat{}, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return procStat{}, false
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return procStat{}, false
	}
	return procStat{
		comm:       comm,
		state:      fields[0][0],
		ppid:       ppid,
		startTicks: ticks,
	}, true
}

func readProcTTY(pid int) string {
	for _, fd := range []string{"0", "1", "2"} {
		target, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "fd", fd))
		if err != nil {
			continue
		}
		if strings.HasPrefix(target, "/dev/pts/") || strings.HasPrefix(target, "/dev/tty") {
			return strings.TrimPrefix(target, "/dev/")
		}
	}
	return ""
}
