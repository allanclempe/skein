package hooks

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/live"
)

func TestLiveStateLifecycleAndZeroSQLiteOnPrompt(t *testing.T) {
	ctx := context.Background()
	liveDir := filepath.Join(t.TempDir(), "live")
	opened := 0
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	c := &Capture{
		Config:  &config.Config{},
		LiveDir: liveDir,
		Now:     func() time.Time { return now },
		Proc:    func() live.ProcInfo { return live.ProcInfo{PID: 4242, StartTicks: 999, TTY: "pts/3"} },
		Env:     func() live.EnvAnchors { return live.EnvAnchors{TmuxPane: "%7"} },
		Open: func(context.Context) (*Data, func() error, error) {
			opened++
			return nil, nil, context.Canceled
		},
		Spawn: func(HookInput) error { return nil },
	}
	d := c.Dispatcher()

	// Prompt without ticket key updates live state WITHOUT opening SQLite.
	_, err := d.Dispatch(ctx, HookInput{
		Harness: "claude", Event: EventPrompt, NativeEvent: "UserPromptSubmit",
		SessionID: "s1", Cwd: "/work/app", Prompt: "fix auth with ghp_1234567890abcdef1234567890abcdef1234",
	})
	if err != nil {
		t.Fatal(err)
	}
	if opened != 0 {
		t.Fatalf("Prompt opened SQLite %d times, want 0", opened)
	}
	st, ok := live.Read(liveDir, "claude", "s1")
	if !ok || st.State != live.StateWorking || st.PID != 4242 || st.ProcessStartTicks != 999 ||
		st.TmuxPane != "%7" || st.TTY != "pts/3" || strings.Contains(st.LastPrompt, "ghp_") ||
		!strings.Contains(st.LastPrompt, "[REDACTED]") {
		t.Fatalf("after Prompt = %+v, %v", st, ok)
	}

	// Notification (permission_prompt) sets needs_you without opening SQLite.
	now = now.Add(5 * time.Second)
	if _, err := d.Dispatch(ctx, HookInput{
		Harness: "claude", Event: EventNotification, NativeEvent: "Notification",
		SessionID: "s1", NotificationType: "permission_prompt",
	}); err != nil {
		t.Fatal(err)
	}
	if opened != 0 {
		t.Fatalf("Notification opened SQLite %d times, want 0", opened)
	}
	st, _ = live.Read(liveDir, "claude", "s1")
	if st.State != live.StateNeedsYou || st.Notification != "permission_prompt" {
		t.Fatalf("after permission_prompt = %+v", st)
	}

	// Notification (idle_prompt) sets waiting.
	now = now.Add(5 * time.Second)
	if _, err := d.Dispatch(ctx, HookInput{
		Harness: "claude", Event: EventNotification, NativeEvent: "Notification",
		SessionID: "s1", NotificationType: "idle_prompt",
	}); err != nil {
		t.Fatal(err)
	}
	st, _ = live.Read(liveDir, "claude", "s1")
	if st.State != live.StateWaiting {
		t.Fatalf("after idle_prompt = %+v", st)
	}

	// SessionEnd sets ended without opening SQLite.
	now = now.Add(5 * time.Second)
	if _, err := d.Dispatch(ctx, HookInput{
		Harness: "claude", Event: EventSessionEnd, NativeEvent: "SessionEnd",
		SessionID: "s1",
	}); err != nil {
		t.Fatal(err)
	}
	st, _ = live.Read(liveDir, "claude", "s1")
	if st.State != live.StateEnded {
		t.Fatalf("after SessionEnd = %+v", st)
	}
}
