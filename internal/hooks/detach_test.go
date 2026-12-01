package hooks

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const helperEnv = "SKEIN_HOOKS_TEST_HELPER"

// TestHelperProcess is not a test: the detach tests run the test binary
// as a hook (parent) that spawns a worker (child).
func TestHelperProcess(t *testing.T) {
	switch os.Getenv(helperEnv) {
	case "parent":
		env := append(os.Environ(), helperEnv+"=child")
		if _, err := SpawnDetached(os.Args[0], []string{"-test.run=^TestHelperProcess$"}, "", env); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("spawned")
		os.Exit(0)
	case "child":
		null, _ := os.Stat(os.DevNull)
		var report []string
		for _, f := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
			info, err := f.Stat()
			report = append(report, fmt.Sprint(err == nil && null != nil && os.SameFile(info, null)))
		}
		_ = os.WriteFile(os.Getenv("SKEIN_HOOKS_TEST_OUT"), []byte(strings.Join(report, " ")), 0o600)
		// Outlive the hook, holding whatever stdio it was given.
		time.Sleep(5 * time.Second)
		os.Exit(0)
	}
}

func TestSpawnDetached(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
	cmd.Env = append(os.Environ(), helperEnv+"=parent", "SKEIN_HOOKS_TEST_OUT="+report)
	start := time.Now()
	// Output waits for EOF on the hook's stdout pipe, as a harness does: a
	// worker holding the pipe would keep it waiting for its whole life.
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("hook: %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("the hook's output closed after %s: the worker held it open", d)
	}
	if strings.TrimSpace(string(out)) != "spawned" {
		t.Errorf("hook stdout = %q", out)
	}
	var got []byte
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if got, err = os.ReadFile(report); err == nil && len(got) > 0 {
			break
		}
	}
	if len(got) == 0 {
		t.Fatal("the worker never ran")
	}
	if runtime.GOOS != "windows" && string(got) != "true true true" {
		t.Errorf("worker stdin, stdout, stderr on %s: %s", os.DevNull, got)
	}
}

func TestSpawnDetachedMissingBinary(t *testing.T) {
	if _, err := SpawnDetached(filepath.Join(t.TempDir(), "nope"), nil, "", nil); err == nil {
		t.Error("spawning a missing binary succeeded")
	}
}
