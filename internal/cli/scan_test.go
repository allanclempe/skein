package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/scanner"
)

// dirSource reports one session per .jsonl file under its roots.
type dirSource struct{}

func (dirSource) Name() string           { return "test" }
func (dirSource) DefaultRoots() []string { return nil }

func (dirSource) Scan(ctx context.Context, sc *scanner.Scope) error {
	return scanner.WalkFiles(ctx, sc, 1, func(p string) bool { return strings.HasSuffix(p, ".jsonl") },
		func(p string) ([]scanner.SessionReport, error) {
			at := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
			return []scanner.SessionReport{{
				Harness: event.HarnessClaude, Session: strings.TrimSuffix(filepath.Base(p), ".jsonl"),
				Cwd: filepath.Dir(p), StartedAt: at, Path: p,
				Usage: []scanner.UsagePoint{{At: at, Model: "opus", Input: 5, Output: 2}},
			}}, nil
		})
}

func useSources(t *testing.T, sources ...scanner.Source) {
	t.Helper()
	reg := &scanner.Registry{}
	for _, s := range sources {
		reg.Register(s)
	}
	prev := scanSources
	scanSources = reg
	t.Cleanup(func() { scanSources = prev })
}

func TestScanWithoutSources(t *testing.T) {
	home := initHome(t)
	useSources(t)
	if out := mustRun(t, home, "scan"); !strings.Contains(out, "No scan sources are registered") {
		t.Errorf("scan = %q", out)
	}
	r := run(t, home, "scan", "--json")
	if r.code != 0 || !strings.Contains(r.stderr, "No scan sources") {
		t.Errorf("scan --json = %+v", r)
	}
	if res := decodeJSON[scanner.Result](t, r.stdout); res.Events != 0 || res.Sources == nil {
		t.Errorf("scan --json = %+v", res)
	}
	if r := run(t, home, "scan", "--source", "claude"); r.code == 0 || !strings.Contains(r.stderr, "unknown source") {
		t.Errorf("scan --source claude = %+v", r)
	}
}

func TestScanCommand(t *testing.T) {
	home := initHome(t)
	useSources(t, dirSource{})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s1.jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if out := mustRun(t, home, "scan", "--path", dir, "--dry-run"); !strings.Contains(out, "would record 2 events") {
		t.Errorf("dry run = %q", out)
	}
	res := decodeJSON[scanner.Result](t, mustRun(t, home, "scan", "--source", "test", "--path", dir, "--json"))
	if res.Events != 2 || res.Commit == "" || len(res.Sources) != 1 || res.Sources[0].FilesParsed != 1 ||
		res.Sources[0].Roots[0] != dir {
		t.Errorf("scan = %+v", res)
	}
	out := mustRun(t, home, "scan", "--path", dir)
	if !strings.Contains(out, "test: 0 files parsed, 1 unchanged") || !strings.Contains(out, "Nothing new to record.") {
		t.Errorf("second scan = %q", out)
	}
	if out := mustRun(t, home, "scan", "--path", dir, "--full"); !strings.Contains(out, "1 files parsed") ||
		!strings.Contains(out, "Nothing new") {
		t.Errorf("full scan = %q", out)
	}
	if _, err := os.Stat(filepath.Join(home, scanner.StateFile)); err != nil {
		t.Errorf("no scan cache: %v", err)
	}
}

func TestScanNeedsInit(t *testing.T) {
	home := filepath.Join(t.TempDir(), "skein")
	if r := run(t, home, "scan"); r.code == 0 || !strings.Contains(r.stderr, "skein init") {
		t.Errorf("scan before init = %+v", r)
	}
}
