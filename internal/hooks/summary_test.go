package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
)

// chat writes the Claude Code transcript of session s1: one turn per
// answer, the prompt first.
func chat(t *testing.T, path, cwd, prompt string, answers ...string) {
	t.Helper()
	ts := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	var b strings.Builder
	fmt.Fprintf(&b, `{"type":"user","message":{"role":"user","content":%q},"uuid":"u0","timestamp":%q,"cwd":%q,"sessionId":"s1"}`+"\n", prompt, ts, cwd)
	fmt.Fprintf(&b, `{"type":"assistant","message":{"model":"claude-opus-4-5","id":"msg_e","role":"assistant","content":[{"type":"tool_use","name":"Edit","input":{"file_path":%q}}],"usage":{"input_tokens":1,"output_tokens":1}},"uuid":"ae","timestamp":%q,"cwd":%q,"sessionId":"s1"}`+"\n",
		filepath.Join(cwd, "internal", "export.go"), ts, cwd)
	for i, a := range answers {
		fmt.Fprintf(&b, `{"type":"assistant","message":{"model":"claude-opus-4-5","id":"msg_%d","role":"assistant","content":[{"type":"text","text":%q}],"usage":{"input_tokens":1,"output_tokens":1}},"uuid":"a%d","timestamp":%q,"cwd":%q,"sessionId":"s1"}`+"\n", i, a, i, ts, cwd)
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerWritesRedactedSummary(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()
	now := time.Now()
	f.capture.Now = func() time.Time { return now }
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	if _, err := f.capture.SessionStart(ctx, f.input(EventSessionStart, path)); err != nil {
		t.Fatal(err)
	}

	// The first Stop writes the summary; the fake token is redacted.
	chat(t, path, f.repo, "export invoices", "Pagination done with token ghp_FAKEabcdefghijklmnopqrstuvwxyz0123; timezone bug left.")
	res, err := f.capture.Work(ctx, f.input(EventStop, path))
	if err != nil || res.SummaryWritten != 1 || res.SummaryDeferred {
		t.Fatalf("Stop = %+v, %v", res, err)
	}
	s, ok, err := f.index.Summary(ctx, "claude", "s1")
	want := "Pagination done with token [REDACTED]; timezone bug left. · files: export.go"
	if err != nil || !ok || s.Text != want || s.Source != "heuristic" {
		t.Fatalf("summary = %+v, %v, %v", s, ok, err)
	}

	// A new turn within a minute: the Stop summary is debounced, and the
	// transcript is left out of the scan cache.
	chat(t, path, f.repo, "export invoices", "Pagination done.", "Timezone bug fixed too; the export handles every zone now.")
	if res, err := f.capture.Work(ctx, f.input(EventStop, path)); err != nil || res.SummaryWritten != 0 || !res.SummaryDeferred {
		t.Fatalf("debounced Stop = %+v, %v", res, err)
	}
	if res, err := f.capture.Work(ctx, f.input(EventStop, path)); err != nil || res.Unchanged {
		t.Errorf("after a deferral the transcript is read again: %+v, %v", res, err)
	}
	// SessionEnd writes it.
	res, err = f.capture.Work(ctx, f.input(EventSessionEnd, path))
	if err != nil || res.SummaryWritten != 1 {
		t.Fatalf("SessionEnd = %+v, %v", res, err)
	}
	s, _, _ = f.index.Summary(ctx, "claude", "s1")
	if !strings.HasPrefix(s.Text, "Timezone bug fixed too") || utf8.RuneCountInString(s.Text) > 320 {
		t.Errorf("summary = %q", s.Text)
	}
	// Nothing changed since: nothing more.
	if res, err := f.capture.Work(ctx, f.input(EventSessionEnd, path)); err != nil || !res.Unchanged {
		t.Errorf("SessionEnd again = %+v, %v", res, err)
	}

	// One summary.written per write, with no task in its envelope, and no
	// prompt or secret anywhere in the log or the hook log.
	read, err := f.store.ReadAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range read.Events {
		if strings.Contains(string(e.Data), "FAKE") {
			t.Errorf("secret in %s: %s", e.Type, e.Data)
		}
		if e.Type == event.SummaryWritten {
			n++
			if e.Task != "" {
				t.Errorf("summary.written names task %s", e.Task)
			}
		}
	}
	if n != 2 {
		t.Errorf("%d summary.written, want 2", n)
	}
	if log, _ := os.ReadFile(f.log.Path); strings.Contains(string(log), "Timezone") || strings.Contains(string(log), "FAKE") {
		t.Errorf("digest logged:\n%s", log)
	}

	// The next session on the task sees it, and search finds the task by it.
	in := f.input(EventSessionStart, filepath.Join(t.TempDir(), "s2.jsonl"))
	in.SessionID = "s2"
	out, err := f.capture.SessionStart(ctx, in)
	if err != nil || !strings.Contains(out.Context, `last: "Timezone bug fixed too`) {
		t.Errorf("context = %q, %v", out.Context, err)
	}
	cur, _, err := f.index.SessionCurrentTask(ctx, "claude", "s1")
	if err != nil {
		t.Fatal(err)
	}
	hits, err := f.index.Search(ctx, "zone", 0)
	if err != nil || len(hits) != 1 || hits[0].Task != cur.ID {
		t.Errorf("search = %+v, %v", hits, err)
	}
}

func TestWorkerSummaryOff(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()
	f.capture.Config.Summary.Mode = config.SummaryOff
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	chat(t, path, f.repo, "export invoices", "Pagination done, the timezone bug is left.")
	if res, err := f.capture.Work(ctx, f.input(EventSessionEnd, path)); err != nil || res.SummaryWritten != 0 || res.UsageReported == 0 {
		t.Errorf("Work = %+v, %v", res, err)
	}
}

func TestWorkerNeverOverwritesLLMSummary(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	if _, err := f.capture.SessionStart(ctx, f.input(EventSessionStart, path)); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(event.SummaryWrittenData{Harness: "claude", Session: "s1", Text: "an LLM summary", Source: "llm"})
	if _, err := f.store.AppendEvents(ctx, []event.Event{{Type: event.SummaryWritten, Data: raw}}); err != nil {
		t.Fatal(err)
	}
	chat(t, path, f.repo, "export invoices", "Pagination done, the timezone bug is left.")
	if res, err := f.capture.Work(ctx, f.input(EventSessionEnd, path)); err != nil || res.SummaryWritten != 0 {
		t.Errorf("Work = %+v, %v", res, err)
	}
	if s, _, _ := f.index.Summary(ctx, "claude", "s1"); s.Text != "an LLM summary" {
		t.Errorf("summary = %+v", s)
	}
}

func TestCodexWorkerWritesSummary(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if _, err := f.capture.SessionStart(ctx, f.codexInput(EventSessionStart, "")); err != nil {
		t.Fatal(err)
	}
	path := codexRollout(t, home, f.repo, time.Now().Add(time.Second), 10)
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fh.WriteString(`{"timestamp":"2026-12-01T10:00:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Export invoices as CSV"}]}}` + "\n")
	fh.WriteString(`{"timestamp":"2026-12-01T10:00:01Z","type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch","input":"*** Begin Patch\n*** Update File: internal/export.go\n*** End Patch"}}` + "\n")
	fh.WriteString(`{"timestamp":"2026-12-01T10:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"CSV export works; the timezone bug is still open."}]}}` + "\n")
	fh.Close()
	res, err := f.capture.Work(ctx, f.codexInput(EventSessionEnd, ""))
	if err != nil || res.SummaryWritten != 1 {
		t.Fatalf("Work = %+v, %v", res, err)
	}
	s, ok, err := f.index.Summary(ctx, "codex", codexSession)
	if err != nil || !ok || s.Text != "CSV export works; the timezone bug is still open. · files: export.go" {
		t.Errorf("summary = %+v, %v, %v", s, ok, err)
	}
}

// llmServer is a mock Anthropic Messages API counting its requests and
// keeping their bodies; fail makes it answer 503.
type llmServer struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []string
	fail   bool
}

func newLLMServer(t *testing.T) *llmServer {
	t.Helper()
	s := &llmServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.bodies = append(s.bodies, string(raw))
		fail := s.fail
		s.mu.Unlock()
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, `{"content":[{"type":"text","text":"Pagination shipped; the timezone bug is still open."}]}`)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *llmServer) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.bodies...)
}

func TestWorkerLLMSummaryOnSessionEndOnly(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()
	llm := newLLMServer(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-FAKE-api03-0123456789abcdefghijklmnop")
	f.capture.Config.Summary = config.Summary{Mode: config.SummaryLLM, BaseURL: llm.URL}
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	if _, err := f.capture.SessionStart(ctx, f.input(EventSessionStart, path)); err != nil {
		t.Fatal(err)
	}

	// Stop never calls the LLM: the heuristic writes the summary.
	chat(t, path, f.repo, "export invoices", "Pagination done with token ghp_FAKEabcdefghijklmnopqrstuvwxyz0123; timezone bug left.")
	if res, err := f.capture.Work(ctx, f.input(EventStop, path)); err != nil || res.SummaryWritten != 1 || !res.SummaryDeferred {
		t.Fatalf("Stop = %+v, %v", res, err)
	}
	if s, _, _ := f.index.Summary(ctx, "claude", "s1"); s.Source != "heuristic" || len(llm.calls()) != 0 {
		t.Fatalf("after Stop: %+v, %d LLM calls", s, len(llm.calls()))
	}

	// SessionEnd asks it, with the redacted digest only, even with no turn
	// since the Stop: the Stop left the transcript out of the scan cache.
	if res, err := f.capture.Work(ctx, f.input(EventSessionEnd, path)); err != nil || res.SummaryWritten != 1 {
		t.Fatalf("SessionEnd = %+v, %v", res, err)
	}
	s, _, _ := f.index.Summary(ctx, "claude", "s1")
	if s.Source != "llm" || s.Text != "Pagination shipped; the timezone bug is still open." {
		t.Errorf("summary = %+v", s)
	}
	calls := llm.calls()
	if len(calls) != 1 || strings.Contains(calls[0], "FAKE") || !strings.Contains(calls[0], "[REDACTED]") {
		t.Errorf("LLM calls = %q", calls)
	}

	// A later Stop of the resumed session leaves the LLM's summary.
	chat(t, path, f.repo, "export invoices", "Started on the timezone bug in the exporter today.")
	if res, err := f.capture.Work(ctx, f.input(EventStop, path)); err != nil || res.SummaryWritten != 0 || !res.SummaryDeferred || len(llm.calls()) != 1 {
		t.Errorf("Stop after an LLM summary = %+v, %v", res, err)
	}

	// The LLM down at the next SessionEnd: the heuristic never replaces
	// its summary, and the failure is logged without the digest.
	llm.mu.Lock()
	llm.fail = true
	llm.mu.Unlock()
	if res, err := f.capture.Work(ctx, f.input(EventSessionEnd, path)); err != nil || res.SummaryWritten != 0 {
		t.Errorf("SessionEnd with the LLM down = %+v, %v", res, err)
	}
	log, _ := os.ReadFile(f.log.Path)
	if !strings.Contains(string(log), "HTTP 503") || strings.Contains(string(log), "timezone") || strings.Contains(string(log), "FAKE") {
		t.Errorf("hook.log:\n%s", log)
	}
}

func TestWorkerLLMFallsBackToHeuristic(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()
	llm := newLLMServer(t)
	llm.fail = true
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-FAKE-api03-0123456789abcdefghijklmnop")
	f.capture.Config.Summary = config.Summary{Mode: config.SummaryLLM, BaseURL: llm.URL}
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	chat(t, path, f.repo, "export invoices", "Pagination done, the timezone bug is left.")
	if res, err := f.capture.Work(ctx, f.input(EventSessionEnd, path)); err != nil || res.SummaryWritten != 1 || len(llm.calls()) != 1 {
		t.Fatalf("Work = %+v, %v", res, err)
	}
	if s, _, _ := f.index.Summary(ctx, "claude", "s1"); s.Source != "heuristic" || !strings.HasPrefix(s.Text, "Pagination done") {
		t.Errorf("summary = %+v", s)
	}
}

func TestWorkerAPIKeyAloneNeverCallsLLM(t *testing.T) {
	f := newCaptureFixture(t)
	ctx := context.Background()
	llm := newLLMServer(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-FAKE-api03-0123456789abcdefghijklmnop")
	t.Setenv("OPENAI_API_KEY", "sk-proj-FAKE0123456789abcdefghijklmnop")
	f.capture.Config.Summary = config.Summary{BaseURL: llm.URL}
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	chat(t, path, f.repo, "export invoices", "Pagination done, the timezone bug is left.")
	if res, err := f.capture.Work(ctx, f.input(EventSessionEnd, path)); err != nil || res.SummaryWritten != 1 {
		t.Fatalf("Work = %+v, %v", res, err)
	}
	if s, _, _ := f.index.Summary(ctx, "claude", "s1"); s.Source != "heuristic" || len(llm.calls()) != 0 {
		t.Errorf("summary = %+v, %d LLM calls", s, len(llm.calls()))
	}
}
