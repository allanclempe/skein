package cli

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/scanner"
)

// transcript writes a Claude Code transcript of session id under dir,
// last modified at mod.
func transcript(t *testing.T, dir, id, answer string, mod time.Time) string {
	t.Helper()
	cwd := filepath.Join(dir, "app")
	path := filepath.Join(dir, "proj", id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	ts := mod.UTC().Format("2006-01-02T15:04:05.000Z")
	var b strings.Builder
	fmt.Fprintf(&b, `{"type":"user","message":{"role":"user","content":"export invoices"},"uuid":"u0","timestamp":%q,"cwd":%q,"sessionId":%q}`+"\n", ts, cwd, id)
	fmt.Fprintf(&b, `{"type":"assistant","message":{"model":"claude-opus-4-5","id":"m1","role":"assistant","content":[{"type":"text","text":%q}],"usage":{"input_tokens":1,"output_tokens":1}},"uuid":"a1","timestamp":%q,"cwd":%q,"sessionId":%q}`+"\n", answer, ts, cwd, id)
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
	return path
}

// mockAnthropic is a Messages API answering every request with one
// summary, counting them.
func mockAnthropic(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "FAKE") {
			t.Errorf("unredacted request: %s", raw)
		}
		calls.Add(1)
		io.WriteString(w, `{"content":[{"type":"text","text":"LLM: pagination shipped, timezone bug open."}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func setSummary(t *testing.T, home string, s config.Summary) {
	t.Helper()
	cfg, err := config.Load(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Summary = s
	if err := config.Save(home, cfg); err != nil {
		t.Fatal(err)
	}
}

func summaryOf(t *testing.T, home, session string) index.Summary {
	t.Helper()
	ix, err := index.Open(context.Background(), index.Path(home))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	s, _, err := ix.Summary(context.Background(), "claude", session)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSummarizeCommand(t *testing.T) {
	home := initHome(t)
	var calls atomic.Int32
	srv := mockAnthropic(t, &calls)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-FAKE-api03-0123456789abcdefghijklmnop")
	dir := t.TempDir()
	now := time.Now()
	transcript(t, dir, "s1", "Pagination done with token ghp_FAKEabcdefghijklmnopqrstuvwxyz0123; timezone bug left.", now)
	transcript(t, dir, "s2", "Wrote the CSV exporter, tests pass and docs are updated.", now)
	gone := transcript(t, dir, "s3", "This transcript will be deleted before summarize.", now)
	// The sessions are active: the scan records them but defers their
	// summaries.
	if res := decodeJSON[scanner.Result](t, mustRun(t, home, "scan", "--source", "claude", "--path", dir, "--json")); res.Sources[0].SummaryWritten != 0 {
		t.Fatalf("scan = %+v", res)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	// Bad arguments.
	for _, args := range [][]string{{"summarize"}, {"summarize", "s1", "--missing"}, {"summarize", "nope"}, {"summarize", "s1", "--mode", "gpt"}} {
		if r := run(t, home, args...); r.code == 0 {
			t.Errorf("%v = %+v", args, r)
		}
	}

	// An API key alone: the heuristic backfills, the LLM is never called.
	res := decodeJSON[SummarizeResult](t, mustRun(t, home, "summarize", "--missing", "--json"))
	if res.Mode != "heuristic" || res.Written != 2 || res.Heuristic != 2 || res.Unreadable != 1 || res.Commit == "" || calls.Load() != 0 {
		t.Fatalf("heuristic backfill = %+v, %d calls", res, calls.Load())
	}
	if s := summaryOf(t, home, "s1"); s.Source != "heuristic" || strings.Contains(s.Text, "FAKE") {
		t.Errorf("s1 = %+v", s)
	}
	if out := mustRun(t, home, "summarize", "--missing"); !strings.Contains(out, "Nothing to summarize: 2 sessions up to date, 1 without a readable transcript.") {
		t.Errorf("again = %q", out)
	}

	// mode = "llm": --missing upgrades the heuristic summaries, once.
	setSummary(t, home, config.Summary{Mode: config.SummaryLLM, BaseURL: srv.URL})
	res = decodeJSON[SummarizeResult](t, mustRun(t, home, "summarize", "--missing", "--json"))
	if res.Mode != "llm" || res.Written != 2 || res.LLM != 2 || calls.Load() != 2 {
		t.Fatalf("llm upgrade = %+v, %d calls", res, calls.Load())
	}
	if s := summaryOf(t, home, "s2"); s.Source != "llm" || s.Text != "LLM: pagination shipped, timezone bug open." {
		t.Errorf("s2 = %+v", s)
	}
	if out := mustRun(t, home, "summarize", "--missing"); !strings.Contains(out, "Nothing to summarize") || calls.Load() != 2 {
		t.Errorf("up to date = %q, %d calls", out, calls.Load())
	}
	// The heuristic never replaces an LLM's summary.
	if out := mustRun(t, home, "summarize", "s1", "--mode", "heuristic"); !strings.Contains(out, "Nothing to summarize: 1 sessions up to date") {
		t.Errorf("heuristic over llm = %q", out)
	}

	// The LLM unreachable: the heuristic writes it, and the reason is
	// printed without the digest.
	setSummary(t, home, config.Summary{Mode: config.SummaryHeuristic, BaseURL: "http://127.0.0.1:1"})
	transcript(t, dir, "s4", "Started the PDF export of invoices, layout not done yet.", now)
	mustRun(t, home, "scan", "--source", "claude", "--path", dir)
	r := run(t, home, "summarize", "s4", "--mode", "llm")
	if r.code != 0 || !strings.Contains(r.stdout, "Wrote 1 summaries (0 by the LLM, 1 by the heuristic)") ||
		!strings.Contains(r.stderr, "llm failed") || strings.Contains(r.stderr, "PDF") {
		t.Errorf("unreachable = %+v", r)
	}
	if s := summaryOf(t, home, "s4"); s.Source != "heuristic" {
		t.Errorf("s4 = %+v", s)
	}
	log, _ := os.ReadFile(filepath.Join(home, "hook.log"))
	if !strings.Contains(string(log), "llm failed") || strings.Contains(string(log), "PDF") {
		t.Errorf("hook.log = %s", log)
	}
}

func TestScanLLMSummaries(t *testing.T) {
	home := initHome(t)
	var calls atomic.Int32
	srv := mockAnthropic(t, &calls)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-FAKE-api03-0123456789abcdefghijklmnop")
	dir := t.TempDir()
	transcript(t, dir, "idle", "Pagination done, the timezone bug is left for tomorrow.", time.Now().Add(-time.Hour))
	transcript(t, dir, "active", "Still working through the exporter and its tests.", time.Now())

	// Only an API key: the scan writes heuristic summaries.
	setSummary(t, home, config.Summary{BaseURL: srv.URL})
	mustRun(t, home, "scan", "--source", "claude", "--path", dir, "--dry-run")
	mustRun(t, home, "scan", "--source", "claude", "--path", dir)
	if s := summaryOf(t, home, "idle"); s.Source != "heuristic" || calls.Load() != 0 {
		t.Fatalf("heuristic scan = %+v, %d calls", s, calls.Load())
	}

	// mode = "llm": a dry run asks nothing; a full scan asks for the idle
	// session only, and once.
	setSummary(t, home, config.Summary{Mode: config.SummaryLLM, BaseURL: srv.URL})
	mustRun(t, home, "scan", "--source", "claude", "--path", dir, "--full", "--dry-run")
	if calls.Load() != 0 {
		t.Fatalf("dry run called the LLM %d times", calls.Load())
	}
	mustRun(t, home, "scan", "--source", "claude", "--path", dir, "--full")
	if s := summaryOf(t, home, "idle"); s.Source != "llm" || calls.Load() != 1 {
		t.Errorf("llm scan = %+v, %d calls", s, calls.Load())
	}
	if s := summaryOf(t, home, "active"); s.Text != "" {
		t.Errorf("active session summarized: %+v", s)
	}
	mustRun(t, home, "scan", "--source", "claude", "--path", dir, "--full")
	if calls.Load() != 1 {
		t.Errorf("rescan called the LLM again: %d", calls.Load())
	}
}
