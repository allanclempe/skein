package cli

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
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

// age makes every file under dir an hour old, so scan sees its sessions as
// idle and summarizes them.
func age(t *testing.T, dir string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		return os.Chtimes(p, old, old)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestScanClaudeTranscripts(t *testing.T) {
	home := initHome(t)
	// Copied, so the scan cache sees files it can change.
	dir := filepath.Join(t.TempDir(), "projects")
	if err := os.CopyFS(dir, os.DirFS("../scanner/claude/testdata/projects")); err != nil {
		t.Fatal(err)
	}
	age(t, dir)
	res := decodeJSON[scanner.Result](t, mustRun(t, home, "scan", "--source", "claude", "--path", dir, "--json"))
	// multi, forked, parent (with its two agent files) and stale; ghost
	// has no conversation. One thread.seen and, as they are idle, one
	// summary.written per session.
	if len(res.Sources) != 1 || res.Sources[0].FilesParsed != 7 || res.Sources[0].Sessions != 4 ||
		res.Sources[0].ThreadsSeen != 4 || res.Sources[0].UsageReported != 8 || res.Sources[0].SummaryWritten != 4 ||
		res.Events != 16 {
		t.Fatalf("scan = %+v", res)
	}
	if out := mustRun(t, home, "scan", "--source", "claude", "--path", dir, "--full"); !strings.Contains(out, "Nothing new to record.") {
		t.Errorf("full rescan = %q", out)
	}

	// A subagent that grows re-parses its whole session, and only it.
	agent := filepath.Join(dir, "-work-app", "parent", "subagents", "agent-a1.jsonl")
	f, err := os.OpenFile(agent, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"type":"assistant","message":{"model":"claude-sonnet-4-5","id":"msg_x3","usage":{"input_tokens":1,"output_tokens":1}},"timestamp":"2026-11-22T12:00:40.000Z","cwd":"/work/app-wt","sessionId":"parent"}` + "\n")
	if cerr := f.Close(); err != nil || cerr != nil {
		t.Fatal(err, cerr)
	}
	res = decodeJSON[scanner.Result](t, mustRun(t, home, "scan", "--source", "claude", "--path", dir, "--json"))
	// Sonnet's totals change and its cost-state is now stale.
	if s := res.Sources[0]; s.FilesParsed != 3 || s.FilesUnchanged != 4 || s.Sessions != 1 || s.ThreadsSeen != 0 ||
		s.UsageReported != 1 {
		t.Errorf("rescan = %+v", res)
	}
}

func TestScanCodexRollouts(t *testing.T) {
	home := initHome(t)
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS("../scanner/codex/testdata")); err != nil {
		t.Fatal(err)
	}
	age(t, dir)
	sessions, archived := filepath.Join(dir, "sessions"), filepath.Join(dir, "archived_sessions")
	scan := func() scanner.SourceResult {
		t.Helper()
		res := decodeJSON[scanner.Result](t, mustRun(t, home, "scan", "--source", "codex",
			"--path", sessions, "--path", archived, "--json"))
		if len(res.Sources) != 1 {
			t.Fatalf("scan = %+v", res)
		}
		return res.Sources[0]
	}
	// dual, legacy, parent (with its child and grandchild) and arch; ghost
	// has no conversation. Usage per model: 2 + 1 + 2 + 1.
	if s := scan(); s.FilesParsed != 7 || s.Sessions != 4 || s.ThreadsSeen != 4 || s.UsageReported != 6 {
		t.Fatalf("scan = %+v", s)
	}

	// Archiving a rollout moves it: its thread's path changes, its usage
	// does not, and a rescan records nothing.
	name := "rollout-2026-11-20T10-00-00-dual.jsonl"
	if err := os.Rename(filepath.Join(sessions, "2026", "11", "20", name), filepath.Join(archived, name)); err != nil {
		t.Fatal(err)
	}
	if s := scan(); s.FilesParsed != 1 || s.Sessions != 1 || s.ThreadsSeen != 1 || s.UsageReported != 0 {
		t.Errorf("after archiving = %+v", s)
	}
	if s := scan(); s.FilesParsed != 0 || s.ThreadsSeen != 0 || s.UsageReported != 0 {
		t.Errorf("rescan = %+v", s)
	}

	// A partial copy of an archived rollout left in sessions/ counts once.
	arch, err := os.ReadFile(filepath.Join(archived, "rollout-2026-11-19T08-00-00-arch.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(arch), "\n")
	if err := os.WriteFile(filepath.Join(sessions, "rollout-2026-11-19T08-00-00-arch.jsonl"),
		[]byte(strings.Join(lines[:3], "")), 0o600); err != nil {
		t.Fatal(err)
	}
	if s := scan(); s.FilesParsed != 2 || s.Sessions != 1 || s.ThreadsSeen != 0 || s.UsageReported != 0 {
		t.Errorf("with a copy = %+v", s)
	}
}

func TestScanSummarizesIdleSessions(t *testing.T) {
	home := initHome(t)
	dir := filepath.Join(t.TempDir(), "projects")
	if err := os.CopyFS(dir, os.DirFS("../scanner/claude/testdata/projects")); err != nil {
		t.Fatal(err)
	}
	scan := func(args ...string) scanner.SourceResult {
		t.Helper()
		res := decodeJSON[scanner.Result](t, mustRun(t, home, append([]string{"scan", "--source", "claude", "--path", dir, "--json"}, args...)...))
		return res.Sources[0]
	}
	// Just written: active, so not summarized, and read again next time
	// (all but ghost.jsonl, which holds no session).
	if s := scan(); s.SummaryWritten != 0 || s.FilesParsed != 7 {
		t.Fatalf("active = %+v", s)
	}
	if s := scan(); s.SummaryWritten != 0 || s.FilesParsed != 6 || s.UsageReported != 0 {
		t.Fatalf("still active = %+v", s)
	}
	// Idle: summarized once.
	age(t, dir)
	if s := scan(); s.SummaryWritten != 4 || s.FilesParsed != 7 {
		t.Fatalf("idle = %+v", s)
	}
	if s := scan(); s.SummaryWritten != 0 || s.FilesParsed != 0 {
		t.Errorf("rescan = %+v", s)
	}
	if s := scan("--full"); s.SummaryWritten != 0 || s.FilesParsed != 7 {
		t.Errorf("full rescan = %+v", s)
	}
	if out := mustRun(t, home, "scan", "--source", "claude", "--path", dir); !strings.Contains(out, "0 summary.written") {
		t.Errorf("scan = %q", out)
	}

	// summary mode off writes none.
	home2 := initHome(t)
	cfg, err := config.Load(home2)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Summary.Mode = config.SummaryOff
	if err := config.Save(home2, cfg); err != nil {
		t.Fatal(err)
	}
	res := decodeJSON[scanner.Result](t, mustRun(t, home2, "scan", "--source", "claude", "--path", dir, "--json"))
	if res.Sources[0].SummaryWritten != 0 || res.Sources[0].ThreadsSeen != 4 {
		t.Errorf("mode off = %+v", res)
	}
}
