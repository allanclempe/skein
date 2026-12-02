package hooks

import (
	"os"
	"os/exec"
)

// SpawnDetached starts name with args in dir as a process of its own that
// outlives the hook, and returns as soon as it has started. The child's
// stdin, stdout and stderr are bound to os.DevNull, never to the hook's
// own, and the parent's handles on the null device are closed right after
// the start: a harness waiting for EOF on the hook's output pipes must
// never wait for the worker too. env nil inherits the environment.
func SpawnDetached(name string, args []string, dir string, env []string) (pid int, err error) {
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	defer null.Close()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = null, null, null
	cmd.SysProcAttr = detachAttr()
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid = cmd.Process.Pid
	// Nobody waits for the worker; releasing it frees the handle without
	// reaping, and the child is reparented when the hook exits.
	return pid, cmd.Process.Release()
}
