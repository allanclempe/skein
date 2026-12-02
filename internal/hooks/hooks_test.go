package hooks

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestLogger(t *testing.T) *Logger {
	t.Helper()
	return &Logger{Path: filepath.Join(t.TempDir(), LogFile), Now: func() time.Time { return time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC) }}
}

func logged(t *testing.T, l *Logger) string {
	t.Helper()
	b, err := os.ReadFile(l.Path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunSafe(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fn      func(context.Context) ([]byte, error)
		out     string
		logPart string
	}{
		{"ok", func(context.Context) ([]byte, error) { return []byte("ctx\n"), nil }, "ctx\n", ""},
		{"empty", func(context.Context) ([]byte, error) { return nil, nil }, "", ""},
		{"error", func(context.Context) ([]byte, error) { return []byte("partial"), errors.New("boom") }, "", "label: boom"},
		{"panic", func(context.Context) ([]byte, error) { panic("kaboom") }, "", "label: panic: kaboom"},
		{"timeout", func(context.Context) ([]byte, error) {
			time.Sleep(time.Second)
			return []byte("late"), nil
		}, "", "label: hook timed out after 50ms"},
		{"timeout ignoring context", func(context.Context) ([]byte, error) { select {} }, "", "hook timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := newTestLogger(t)
			var out bytes.Buffer
			start := time.Now()
			RunSafe(context.Background(), &out, 50*time.Millisecond, log, "label", tc.fn)
			if d := time.Since(start); d > 500*time.Millisecond {
				t.Errorf("RunSafe took %s", d)
			}
			if out.String() != tc.out {
				t.Errorf("stdout = %q, want %q", out.String(), tc.out)
			}
			got := logged(t, log)
			if tc.logPart == "" && got != "" || !strings.Contains(got, tc.logPart) {
				t.Errorf("log = %q, want %q", got, tc.logPart)
			}
			if tc.logPart != "" && !strings.HasPrefix(got, "2026-12-01T09:00:00Z [") {
				t.Errorf("log line = %q", got)
			}
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed pipe") }

func TestRunSafeWriteError(t *testing.T) {
	log := newTestLogger(t)
	RunSafe(context.Background(), failingWriter{}, time.Second, log, "label", func(context.Context) ([]byte, error) { return []byte("x"), nil })
	if !strings.Contains(logged(t, log), "write output: closed pipe") {
		t.Errorf("log = %q", logged(t, log))
	}
}

func TestLoggerWithoutDirectory(t *testing.T) {
	l := &Logger{Path: filepath.Join(t.TempDir(), "missing", LogFile)}
	l.Printf("x")
	if _, err := os.Stat(filepath.Dir(l.Path)); !os.IsNotExist(err) {
		t.Error("logger created the data directory")
	}
	var nilLogger *Logger
	nilLogger.Printf("x")
}

func TestLoggerRotates(t *testing.T) {
	l := newTestLogger(t)
	if err := os.WriteFile(l.Path, bytes.Repeat([]byte("x"), maxLog+1), 0o600); err != nil {
		t.Fatal(err)
	}
	l.Printf("fresh")
	if got := logged(t, l); !strings.HasSuffix(got, "fresh\n") || len(got) > 100 {
		t.Errorf("log = %d bytes", len(got))
	}
	if info, err := os.Stat(l.Path + ".1"); err != nil || info.Size() != maxLog+1 {
		t.Errorf("rotated log: %v", err)
	}
}

func TestRun(t *testing.T) {
	stdin := func(native string) *bytes.Reader {
		b, err := os.ReadFile(filepath.Join("testdata", "claude", native+".json"))
		if err != nil {
			t.Fatal(err)
		}
		return bytes.NewReader(b)
	}
	var seen HookInput
	d := NewDispatcher()
	d.Handle(EventSessionStart, func(_ context.Context, in HookInput) (HookOutput, error) {
		seen = in
		return HookOutput{Context: "[skein] hello"}, nil
	})
	d.Handle(EventStop, func(context.Context, HookInput) (HookOutput, error) { panic("stop handler") })

	log := newTestLogger(t)
	var out bytes.Buffer
	Run(context.Background(), Claude{}, d, "SessionStart", stdin("SessionStart"), &out, log)
	if out.String() != `{"hookSpecificOutput":{"hookEventName":"SessionStart","additionalContext":"[skein] hello"}}`+"\n" || seen.Source != "startup" || len(seen.Raw) == 0 {
		t.Errorf("SessionStart: out %q, input %+v", out.String(), seen)
	}

	out.Reset()
	Run(context.Background(), Claude{}, d, "Stop", stdin("Stop"), &out, log)
	if out.Len() != 0 || !strings.Contains(logged(t, log), "claude Stop: panic: stop handler") {
		t.Errorf("Stop: out %q, log %q", out.String(), logged(t, log))
	}

	out.Reset()
	Run(context.Background(), Claude{}, d, "UserPromptSubmit", stdin("UserPromptSubmit"), &out, log)
	if out.Len() != 0 {
		t.Errorf("event without a handler wrote %q", out.String())
	}

	out.Reset()
	Run(context.Background(), Claude{}, d, "SessionStart", strings.NewReader("not json"), &out, log)
	if out.Len() != 0 || !strings.Contains(logged(t, log), "decode Claude Code hook input") {
		t.Errorf("bad input: out %q, log %q", out.String(), logged(t, log))
	}
}

// blockingReader never returns, like a harness that keeps stdin open.
type blockingReader struct{}

func (blockingReader) Read([]byte) (int, error) { select {} }

func TestRunTimesOutOnOpenStdin(t *testing.T) {
	log := newTestLogger(t)
	var out bytes.Buffer
	start := time.Now()
	Run(context.Background(), Claude{}, NewDispatcher(), "SessionEnd", blockingReader{}, &out, log)
	if d := time.Since(start); d < Budget(EventSessionEnd) || d > 3*time.Second {
		t.Errorf("Run took %s, want about %s", d, Budget(EventSessionEnd))
	}
	if out.Len() != 0 || !strings.Contains(logged(t, log), "hook timed out") {
		t.Errorf("out %q, log %q", out.String(), logged(t, log))
	}
}

func TestBudgetWithinSettingsTimeout(t *testing.T) {
	for _, e := range claudeEvents {
		if Budget(e.event)+2*time.Second > time.Duration(e.timeout)*time.Second {
			t.Errorf("%s: budget %s leaves too little of the %ds timeout", e.native, Budget(e.event), e.timeout)
		}
	}
}

func TestLookup(t *testing.T) {
	if h, err := Lookup("claude"); err != nil || h.Name() != "claude" {
		t.Errorf("Lookup(claude) = %v, %v", h, err)
	}
	if _, err := Lookup("emacs"); err == nil || !strings.Contains(err.Error(), "claude") {
		t.Errorf("Lookup(emacs) = %v", err)
	}
}

func TestParseScope(t *testing.T) {
	for in, want := range map[string]Scope{"": ScopeUser, "user": ScopeUser, "project": ScopeProject, "local": ScopeLocal} {
		if got, err := ParseScope(in); err != nil || got != want {
			t.Errorf("ParseScope(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParseScope("global"); err == nil {
		t.Error("ParseScope(global) succeeded")
	}
}

func TestResolveBinary(t *testing.T) {
	found := func(string) (string, error) { return "/usr/bin/skein", nil }
	missing := func(string) (string, error) { return "", errors.New("not found") }
	exe := func(p string) func() (string, error) { return func() (string, error) { return p, nil } }

	if got, _ := ResolveBinary(found, exe("/x/skein")); got != "skein" {
		t.Errorf("on PATH = %q", got)
	}
	if got, _ := ResolveBinary(missing, exe("/home/me/go/bin/skein")); got != "/home/me/go/bin/skein" {
		t.Errorf("off PATH = %q", got)
	}
	if got, _ := ResolveBinary(missing, exe("/Applications/My Tools/skein")); got != "'/Applications/My Tools/skein'" {
		t.Errorf("with a space = %q", got)
	}
	if _, err := ResolveBinary(missing, func() (string, error) { return "", errors.New("no") }); err == nil {
		t.Error("ResolveBinary without an executable succeeded")
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"skein":                "skein",
		"C:/Users/x/skein.exe": "C:/Users/x/skein.exe",
		"/a b/skein":           "'/a b/skein'",
		"/it's/skein":          `'/it'\''s/skein'`,
		"/$HOME/skein":         "'/$HOME/skein'",
		"":                     "''",
	} {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}
