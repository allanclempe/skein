//go:build windows

package hooks

import "syscall"

// detachedProcess is DETACHED_PROCESS (winbase.h), which syscall does not
// name.
const detachedProcess = 0x00000008

// detachAttr starts the child without a console and in a process group of
// its own, so closing the harness's console or Ctrl-C does not end it.
func detachAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		CreationFlags: detachedProcess | syscall.CREATE_NEW_PROCESS_GROUP,
		HideWindow:    true,
	}
}
