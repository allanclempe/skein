package summary

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/scanner"
)

// Fake credentials only: no test ever reaches a real API.
const (
	fakeAnthropicKey = "sk-ant-FAKE-api03-0123456789abcdefghijklmnopqrstuvwxyz"
	fakeOpenAIKey    = "sk-proj-FAKE0123456789abcdefghijklmnopqrstuvwxyz"
	// secretInSession is a credential the session's texts carry.
	secretInSession = "ghp_FAKEabcdefghijklmnopqrstuvwxyz0123"
)

// mockLLM is an httptest server standing in for a provider's API.
type mockLLM struct {
	*httptest.Server
	mu       sync.Mutex
	requests []recorded
	// reply answers each request; nil answers with answer.
	reply  func(w http.ResponseWriter, r *http.Request)
	answer string
}

type recorded struct {
	path    string
	headers http.Header
	body    map[string]any
	raw     string
}

func newMock(t *testing.T, provider string) *mockLLM {
	t.Helper()
	m := &mockLLM{answer: "Pagination done; the timezone bug is left open."}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		m.mu.Lock()
		m.requests = append(m.requests, recorded{path: r.URL.Path, headers: r.Header.Clone(), body: body, raw: string(raw)})
		reply := m.reply
		m.mu.Unlock()
		if reply != nil {
			reply(w, r)
			return
		}
		w.Header().Set("content-type", "application/json")
		if provider == config.ProviderAnthropic {
			fmt.Fprintf(w, `{"content":[{"type":"text","text":%q}]}`, m.answer)
			return
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":%q}}]}`, m.answer)
	}))
	t.Cleanup(m.Close)
	return m
}

func (m *mockLLM) calls() []recorded {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]recorded(nil), m.requests...)
}

// session is a digest whose texts carry a credential.
func session() *scanner.Digest {
	return &scanner.Digest{
		FirstPrompt: "export invoices with token " + secretInSession,
		Texts: []string{
			"Wrote the CSV exporter for invoices.",
			"Pagination done with token " + secretInSession + "; the timezone bug is left.",
		},
		Files: []string{"/w/app/internal/export.go"},
	}
}

func TestLLMAnthropicRequest(t *testing.T) {
	m := newMock(t, config.ProviderAnthropic)
	m.answer = "Pagination done; leaked " + fakeAnthropicKey + " and the timezone bug is left open."
	t.Setenv("SKEIN_TEST_KEY", fakeAnthropicKey)
	l := NewLLM(config.Summary{Mode: "llm", BaseURL: m.URL + "/", APIKeyEnv: "SKEIN_TEST_KEY"}, nil)
	got, err := l.Generate(context.Background(), Redacted(session()), 120)
	if err != nil {
		t.Fatal(err)
	}
	// The answer is redacted again and cut to max_chars.
	if strings.Contains(got, "FAKE") || !strings.Contains(got, "[REDACTED]") || utf8.RuneCountInString(got) > 120 {
		t.Errorf("summary = %q", got)
	}
	calls := m.calls()
	if len(calls) != 1 {
		t.Fatalf("%d calls", len(calls))
	}
	c := calls[0]
	if c.path != "/v1/messages" || c.headers.Get("x-api-key") != fakeAnthropicKey || c.headers.Get("anthropic-version") != anthropicVersion {
		t.Errorf("request = %s %v", c.path, c.headers)
	}
	if c.body["model"] != config.DefaultAnthropicModel || c.body["system"] == nil || c.body["max_tokens"] == nil {
		t.Errorf("body = %v", c.body)
	}
	// Only the redacted digest is sent.
	if strings.Contains(c.raw, "FAKE") || !strings.Contains(c.raw, "Pagination done with token [REDACTED]") ||
		!strings.Contains(c.raw, "export.go") || strings.Contains(c.raw, "/w/app") {
		t.Errorf("sent %s", c.raw)
	}
}

func TestLLMOpenAIRequests(t *testing.T) {
	m := newMock(t, config.ProviderOpenAI)
	t.Setenv("OPENAI_API_KEY", fakeOpenAIKey)
	l := NewLLM(config.Summary{Mode: "llm", Provider: "openai", BaseURL: m.URL}, nil)
	got, err := l.Generate(context.Background(), Redacted(session()), 320)
	if err != nil || got != m.answer {
		t.Fatalf("Generate = %q, %v", got, err)
	}
	c := m.calls()[0]
	if c.path != "/chat/completions" || c.headers.Get("authorization") != "Bearer "+fakeOpenAIKey ||
		c.body["model"] != config.DefaultOpenAIModel || c.body["max_completion_tokens"] == nil {
		t.Errorf("request = %s %v %v", c.path, c.headers, c.body)
	}
	if strings.Contains(c.raw, "FAKE") {
		t.Errorf("sent %s", c.raw)
	}

	// openai-compat (Ollama): base_url and model of config, no key needed.
	cm := newMock(t, config.ProviderOpenAICompat)
	compat := NewLLM(config.Summary{Mode: "llm", Provider: "openai-compat", BaseURL: cm.URL + "/v1", Model: "llama3.2"}, nil)
	if _, err := compat.Generate(context.Background(), Redacted(session()), 320); err != nil {
		t.Fatal(err)
	}
	c = cm.calls()[0]
	if c.path != "/v1/chat/completions" || c.headers.Get("authorization") != "" || c.body["model"] != "llama3.2" || c.body["max_tokens"] == nil {
		t.Errorf("compat request = %s %v %v", c.path, c.headers, c.body)
	}
}

func TestLLMFailures(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", fakeAnthropicKey)
	status := func(code int) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			fmt.Fprintf(w, `{"error":{"message":"echo: %s"}}`, "Pagination done")
		}
	}
	for name, reply := range map[string]func(http.ResponseWriter, *http.Request){
		"auth":       status(http.StatusUnauthorized),
		"rate limit": status(http.StatusTooManyRequests),
		"overloaded": status(529),
		"server":     status(http.StatusInternalServerError),
		"unreadable": func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "<html>") },
		"empty":      func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"content":[]}`) },
		"only spaces": func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, `{"content":[{"type":"text","text":"  \n "}]}`)
		},
		"timeout": func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		},
	} {
		m := newMock(t, config.ProviderAnthropic)
		m.reply = reply
		l := NewLLM(config.Summary{Mode: "llm", BaseURL: m.URL}, nil)
		l.Timeout = 100 * time.Millisecond
		_, err := l.Generate(context.Background(), Redacted(session()), 320)
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		if strings.Contains(err.Error(), "Pagination") || strings.Contains(err.Error(), "FAKE") {
			t.Errorf("%s: error quotes the exchange: %v", name, err)
		}
	}

	// Offline: nothing listens.
	m := newMock(t, config.ProviderAnthropic)
	m.Close()
	if _, err := NewLLM(config.Summary{Mode: "llm", BaseURL: m.URL}, nil).Generate(context.Background(), Redacted(session()), 320); err == nil {
		t.Error("offline: no error")
	}
	// No key in the named variable: no request at all.
	m = newMock(t, config.ProviderAnthropic)
	l := NewLLM(config.Summary{Mode: "llm", BaseURL: m.URL, APIKeyEnv: "SKEIN_UNSET_KEY"}, nil)
	if _, err := l.Generate(context.Background(), Redacted(session()), 320); !errors.Is(err, ErrNoAPIKey) || len(m.calls()) != 0 {
		t.Errorf("no key = %v, %d calls", err, len(m.calls()))
	}
}

func TestDigestText(t *testing.T) {
	long := strings.Repeat("ünïcode text that goes on and on ", 400)
	d := Digest{Title: long, Last: []string{long, long, long}, Files: []string{"a.go", "b.go"}}
	got := digestText(d)
	if len(got) > MaxDigestBytes || !utf8.ValidString(got) || !strings.Contains(got, "Files edited: a.go, b.go") {
		t.Errorf("digest of %d bytes, valid %v", len(got), utf8.ValidString(got))
	}
	if got := digestText(Redacted(session())); strings.Contains(got, "FAKE") {
		t.Errorf("digest = %q", got)
	}
}

func TestPolicyLLM(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	m := newMock(t, config.ProviderAnthropic)
	t.Setenv("ANTHROPIC_API_KEY", fakeAnthropicKey)
	var logged []string
	logf := func(format string, a ...any) { logged = append(logged, fmt.Sprintf(format, a...)) }
	cfg := config.Summary{Mode: config.SummaryLLM, BaseURL: m.URL}
	p := New(cfg, logf)
	p.Now = func() time.Time { return now }
	rep := scanner.SessionReport{Harness: event.HarnessClaude, Session: "s1", ModTime: now.Add(-10 * time.Minute), Digest: session()}
	ctx := context.Background()

	run := func(tr Trigger, have *index.Summary) scanner.SummaryDecision {
		decide, prepare := p.Funcs(tr)
		if prepare != nil {
			prepare(ctx, rep, have)
		}
		return decide(rep, have)
	}

	// Stop never asks the LLM: no prepare, a heuristic summary.
	if _, prepare := p.Funcs(Stop); prepare != nil {
		t.Error("Stop has a prepare func")
	}
	// It keeps the transcript out of the scan cache (Defer) until the
	// LLM's summary is written.
	if d := run(Stop, nil); d.Write == nil || d.Write.Source != SourceHeuristic || !d.Defer || len(m.calls()) != 0 {
		t.Errorf("Stop = %+v, %d calls", d, len(m.calls()))
	}
	// SessionEnd, an idle scan and the CLI do, over no summary or a
	// heuristic one.
	heur := &index.Summary{Text: "older", Source: SourceHeuristic, HLC: stamp(t, now.Add(-time.Minute))}
	for _, tr := range []Trigger{End, Scan, Manual} {
		for _, have := range []*index.Summary{nil, heur} {
			before := len(m.calls())
			d := run(tr, have)
			if d.Write == nil || d.Write.Source != SourceLLM || d.Write.Text != m.answer || len(m.calls()) != before+1 {
				t.Errorf("trigger %d over %v = %+v", tr, have, d.Write)
			}
		}
	}
	calls := len(m.calls())
	// An LLM summary newer than the session's last change is up to date;
	// an older one is replaced.
	fresh := &index.Summary{Text: "fresh", Source: SourceLLM, HLC: stamp(t, now.Add(-time.Minute))}
	if d := run(End, fresh); d.Write != nil || len(m.calls()) != calls {
		t.Errorf("up to date = %+v", d.Write)
	}
	if d := run(Stop, fresh); d.Write != nil || d.Defer {
		t.Errorf("Stop over an up-to-date LLM summary = %+v", d)
	}
	old := &index.Summary{Text: "old", Source: SourceLLM, HLC: stamp(t, now.Add(-time.Hour))}
	if d := run(End, old); d.Write == nil || d.Write.Source != SourceLLM || len(m.calls()) != calls+1 {
		t.Errorf("stale = %+v", d.Write)
	}
	// A summary of unknown source is left alone.
	if d := run(End, &index.Summary{Text: "x", HLC: stamp(t, now.Add(-time.Hour))}); d.Write != nil {
		t.Errorf("unknown source = %+v", d.Write)
	}
	// A scan of an active session asks nothing and defers.
	active := rep
	active.ModTime = now.Add(-time.Minute)
	calls = len(m.calls())
	decide, prepare := p.Funcs(Scan)
	prepare(ctx, active, nil)
	if d := decide(active, nil); d.Write != nil || !d.Defer || len(m.calls()) != calls {
		t.Errorf("active = %+v", d)
	}

	// Failures fall back to the heuristic, logged without the digest.
	m.reply = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }
	d := run(End, nil)
	if d.Write == nil || d.Write.Source != SourceHeuristic || !strings.HasPrefix(d.Write.Text, "Pagination done with token [REDACTED]") {
		t.Errorf("fallback = %+v", d.Write)
	}
	// Over a stale LLM summary, the heuristic writes nothing.
	if d := run(End, old); d.Write != nil {
		t.Errorf("fallback over an LLM summary = %+v", d.Write)
	}
	if len(logged) != 2 || !strings.Contains(logged[0], "HTTP 429") {
		t.Errorf("logged %q", logged)
	}
	for _, l := range logged {
		if strings.Contains(l, "Pagination") || strings.Contains(l, "FAKE") || strings.Contains(l, "invoices") {
			t.Errorf("digest logged: %q", l)
		}
	}
}

func TestPolicyNeedsExplicitLLMMode(t *testing.T) {
	m := newMock(t, config.ProviderAnthropic)
	t.Setenv("ANTHROPIC_API_KEY", fakeAnthropicKey)
	t.Setenv("OPENAI_API_KEY", fakeOpenAIKey)
	rep := scanner.SessionReport{Harness: event.HarnessClaude, Session: "s1", Digest: session()}
	for _, mode := range []string{"", config.SummaryHeuristic} {
		p := New(config.Summary{Mode: mode, BaseURL: m.URL}, nil)
		if p.LLM != nil {
			t.Fatalf("mode %q has an LLM", mode)
		}
		for _, tr := range []Trigger{Stop, End, Scan, Manual} {
			decide, prepare := p.Funcs(tr)
			if prepare != nil {
				t.Errorf("mode %q trigger %d has a prepare func", mode, tr)
			}
			if d := decide(rep, nil); d.Write == nil || d.Write.Source != SourceHeuristic {
				t.Errorf("mode %q trigger %d = %+v", mode, tr, d.Write)
			}
		}
	}
	if len(m.calls()) != 0 {
		t.Errorf("%d LLM calls without mode llm", len(m.calls()))
	}
	if decide, prepare := New(config.Summary{Mode: config.SummaryOff}, nil).Funcs(End); decide != nil || prepare != nil {
		t.Error("mode off gives funcs")
	}
}
