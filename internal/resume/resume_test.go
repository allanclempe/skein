package resume

import (
	"testing"

	"github.com/allanclempe/skein/internal/event"
)

func TestCommand(t *testing.T) {
	tests := []struct {
		harness, session, cwd, want string
	}{
		{event.HarnessClaude, "abc-123", "/home/me/app", "cd '/home/me/app' && claude -r abc-123"},
		{event.HarnessClaude, "a b", "/home/me/it's here", `cd '/home/me/it'\''s here' && claude -r 'a b'`},
		{event.HarnessCodex, "019a-bc", "/home/me/app", "codex resume -C '/home/me/app' 019a-bc"},
		{event.HarnessAgy, "conv-42", "/home/me/app", "cd '/home/me/app' && agy --conversation conv-42"},
	}
	for _, tc := range tests {
		got, err := Command(tc.harness, tc.session, tc.cwd)
		if err != nil || got != tc.want {
			t.Errorf("Command(%q, %q, %q) = %q, %v; want %q", tc.harness, tc.session, tc.cwd, got, err, tc.want)
		}
	}
	if _, err := Command("emacs", "x", "/w"); err == nil {
		t.Error("Command of an unknown harness succeeded")
	}
}

func TestLocalCommand(t *testing.T) {
	if got := LocalCommand(event.HarnessClaude, "s1", "/w", "laptop", "laptop"); got != "cd '/w' && claude -r s1" {
		t.Errorf("local = %q", got)
	}
	if got := LocalCommand(event.HarnessClaude, "s1", "/w", "desktop", "laptop"); got != "" {
		t.Errorf("remote = %q, want empty", got)
	}
	if got := LocalCommand(event.HarnessClaude, "s1", "", "laptop", "laptop"); got != "" {
		t.Errorf("no cwd = %q, want empty", got)
	}
	if got := LocalCommand("unknown", "s1", "/w", "laptop", "laptop"); got != "" {
		t.Errorf("unknown harness = %q, want empty", got)
	}
}
