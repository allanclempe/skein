package tui

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/allanclempe/skein/internal/inbox"
	"github.com/allanclempe/skein/internal/task"
)

// source is a fake inbox that records what was applied.
type source struct {
	in      inbox.Inbox
	tasks   []inbox.TaskOption
	applyFn func([]inbox.Decision) (inbox.Applied, error)
	applied [][]inbox.Decision
	lists   int
}

func (s *source) List(context.Context) (inbox.Inbox, error) { s.lists++; return s.in, nil }

func (s *source) Tasks(context.Context) ([]inbox.TaskOption, error) { return s.tasks, nil }

func (s *source) Apply(_ context.Context, ds []inbox.Decision) (inbox.Applied, error) {
	s.applied = append(s.applied, ds)
	if s.applyFn != nil {
		return s.applyFn(ds)
	}
	var out inbox.Applied
	for _, d := range ds {
		if d.Action == inbox.ActionAccept {
			out.Accepted = append(out.Accepted, inbox.Accepted{Proposal: d.Proposal})
		} else {
			out.Dismissed = append(out.Dismissed, inbox.Dismissed{Proposal: d.Proposal})
		}
	}
	return out, nil
}

func usd(v float64) task.Spend { return task.Spend{CostUSD: &v} }

func fixture() *source {
	at := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	turns := 4
	return &source{
		in: inbox.Inbox{
			Threads: 4,
			Cost:    usd(4.5),
			Proposals: []inbox.Proposal{
				{
					ID: "p11111111", Title: "Invoice export", Cost: usd(3),
					Reasons: []string{"same branch feat/invoice-export"},
					Threads: []inbox.Thread{
						{Harness: "claude", Session: "s1", Branch: "feat/invoice-export", StartedAt: &at, Turns: &turns, Cost: usd(1), Summary: "CSV export"},
						{Harness: "claude", Session: "s2", Branch: "feat/invoice-export", Cost: usd(2)},
					},
				},
				{
					ID: "p22222222", Title: "Login fix", Cost: usd(1.5),
					Match: &inbox.TaskMatch{ID: "01LOGIN", ShortID: "4xna", Title: "Fix login",
						Scores: inbox.Scores{Total: 0.6}, Reasons: []string{"branch names BLA-12"}},
					Threads: []inbox.Thread{{Harness: "codex", Session: "x1", Cost: usd(1.5)}},
				},
				{
					ID: "p33333333", Title: "Work in scratch",
					Threads: []inbox.Thread{{Harness: "codex", Session: "x2"}},
				},
			},
		},
		tasks: []inbox.TaskOption{
			{TaskRef: inbox.TaskRef{ID: "01LOGIN", ShortID: "4xna", Title: "Fix login"}, Tickets: []string{"BLA-12"}},
			{TaskRef: inbox.TaskRef{ID: "01BILLING", ShortID: "9kq2", Title: "Billing exports"}},
			{TaskRef: inbox.TaskRef{ID: "01OLD", ShortID: "7zz1", Title: "Old work"}, Closed: true},
		},
	}
}

func key(s string) tea.KeyPressMsg {
	switch s {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "backspace":
		return tea.KeyPressMsg{Code: tea.KeyBackspace}
	case "ctrl+r":
		return tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl}
	case "ctrl+u":
		return tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl}
	}
	r := []rune(s)[0]
	if r >= 'A' && r <= 'Z' {
		return tea.KeyPressMsg{Code: r + 'a' - 'A', ShiftedCode: r, Mod: tea.ModShift, Text: s}
	}
	return tea.KeyPressMsg{Code: r, Text: s}
}

// press feeds keys to m as the program would, running every command they
// return and feeding its message back, until a command quits.
func press(t *testing.T, m tea.Model, keys ...string) (Model, bool) {
	t.Helper()
	var quit bool
	for _, k := range keys {
		if quit {
			t.Fatalf("key %q after quitting", k)
		}
		var cmd tea.Cmd
		m, cmd = m.Update(key(k))
		quit = run(&m, cmd)
	}
	return m.(Model), quit
}

// typed is the keys that type s.
func typed(s string) []string {
	var out []string
	for _, r := range s {
		out = append(out, string(r))
	}
	return out
}

// run runs cmd and the commands its messages return; it reports whether
// one of them quit.
func run(m *tea.Model, cmd tea.Cmd) bool {
	for cmd != nil {
		msg := cmd()
		if _, ok := msg.(tea.QuitMsg); ok {
			return true
		}
		*m, cmd = (*m).Update(msg)
	}
	return false
}

func screen(m Model) string { return ansi.Strip(m.View().Content) }

func TestRendersGroupsWithReasonsAndCosts(t *testing.T) {
	src := fixture()
	m, _ := press(t, New(context.Background(), src, src.in, src.tasks), "e")
	out := screen(m)
	for _, want := range []string{
		"4 unattached threads in 3 proposals, $4.50 unclaimed",
		"p11111111 2 threads  $3.00  → new task \"Invoice export\"",
		"grouped: same branch feat/invoice-export",
		"p22222222 1 thread  $1.50  → 4xna  Fix login  (match 0.60)",
		"matched: branch names BLA-12",
		"claude s1", "4 turns", "CSV export",
		"w write · q quit",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("screen lacks %q:\n%s", want, out)
		}
	}
}

func TestQuitWritesNothing(t *testing.T) {
	for _, quit := range []string{"q", "esc"} {
		src := fixture()
		m, done := press(t, New(context.Background(), src, src.in, src.tasks), "A", "d", "down", "r", "x", "enter", quit)
		if !done {
			t.Fatalf("%s did not quit", quit)
		}
		if len(src.applied) != 0 || m.Applied() != nil {
			t.Fatalf("%s applied %+v", quit, src.applied)
		}
	}
}

func TestWriteAppliesEveryDecisionInOneBatch(t *testing.T) {
	src := fixture()
	m := New(context.Background(), src, src.in, src.tasks)
	keys := []string{
		// Split s2 out of the first proposal; s1 goes to an existing
		// task picked by fuzzy search, s2 to a renamed new task.
		"e", "down", "down", "s",
		"up", "m"}
	keys = append(keys, typed("bilex")...)
	keys = append(keys, "enter", "down")
	keys = append(keys, "r", "ctrl+u")
	keys = append(keys, typed("CSV  export ")...)
	keys = append(keys, "enter",
		// Dismiss the matched proposal, accept the last one as proposed.
		"down", "d", "down", "a", "w")
	got, done := press(t, m, keys...)
	if !done {
		t.Fatalf("w did not quit:\n%s", screen(got))
	}
	if len(src.applied) != 1 {
		t.Fatalf("apply calls = %d", len(src.applied))
	}
	ref := func(h, s string) []task.ThreadRef { return []task.ThreadRef{{Harness: h, Session: s}} }
	want := []inbox.Decision{
		{Proposal: "p11111111", Threads: ref("claude", "s1"), Action: inbox.ActionAccept, To: inbox.Target{Task: "01BILLING"}},
		{Proposal: "p11111111", Threads: ref("claude", "s2"), Action: inbox.ActionAccept, To: inbox.Target{Title: "CSV export"}},
		{Proposal: "p22222222", Action: inbox.ActionDismiss},
		{Proposal: "p33333333", Action: inbox.ActionAccept},
	}
	if !reflect.DeepEqual(src.applied[0], want) {
		t.Fatalf("decisions =\n%+v\nwant\n%+v", src.applied[0], want)
	}
	if a := got.Applied(); a == nil || len(a.Accepted) != 3 || len(a.Dismissed) != 1 {
		t.Fatalf("applied = %+v", a)
	}
}

func TestToggleAndBulkAccept(t *testing.T) {
	src := fixture()
	m, _ := press(t, New(context.Background(), src, src.in, src.tasks), "d", "d", "down", "d", "A")
	want := []inbox.Action{inbox.ActionAccept, inbox.ActionDismiss, inbox.ActionAccept}
	for i, d := range m.Decisions() {
		if d.Action != want[i] || d.Threads != nil {
			t.Errorf("decision %d = %+v", i, d)
		}
	}
	if !strings.Contains(screen(m), "to write: 3 to attach, 1 to dismiss") {
		t.Errorf("screen:\n%s", screen(m))
	}
}

func TestWriteWithoutDecisionsWritesNothing(t *testing.T) {
	src := fixture()
	m, done := press(t, New(context.Background(), src, src.in, src.tasks), "w")
	if done || len(src.applied) != 0 || !strings.Contains(screen(m), "Nothing to write") {
		t.Fatalf("done %v, applied %v:\n%s", done, src.applied, screen(m))
	}
}

func TestStaleProposalsAskToReload(t *testing.T) {
	src := fixture()
	src.applyFn = func([]inbox.Decision) (inbox.Applied, error) {
		return inbox.Applied{}, fmt.Errorf("%w: p11111111 (new threads may have changed its group); run skein inbox again", inbox.ErrUnknownProposal)
	}
	m, done := press(t, New(context.Background(), src, src.in, src.tasks), "a", "w")
	if done || m.Applied() != nil {
		t.Fatal("a refused write quit")
	}
	if out := screen(m); !strings.Contains(out, "nothing was written") || !strings.Contains(out, "ctrl+r to reload") {
		t.Fatalf("screen:\n%s", out)
	}
	// Reloading lists again and drops the choices.
	src.in.Proposals = src.in.Proposals[1:]
	m, _ = press(t, m, "ctrl+r")
	if src.lists != 1 || len(m.Decisions()) != 0 || !strings.Contains(screen(m), "Reloaded: 2 proposals") {
		t.Fatalf("after reload: lists %d, decisions %+v:\n%s", src.lists, m.Decisions(), screen(m))
	}
}

func TestSplitHeaderSplitsEveryThread(t *testing.T) {
	src := fixture()
	m, _ := press(t, New(context.Background(), src, src.in, src.tasks), "s", "a", "down", "s")
	ds := m.Decisions()
	if len(ds) != 1 || len(ds[0].Threads) != 1 || ds[0].Threads[0].Session != "s1" {
		t.Fatalf("decisions = %+v", ds)
	}
	if !strings.Contains(screen(m), "A single thread cannot be split") {
		t.Errorf("screen:\n%s", screen(m))
	}
}

func TestPickAndRenameCancel(t *testing.T) {
	src := fixture()
	m, _ := press(t, New(context.Background(), src, src.in, src.tasks), "m", "z", "z", "z")
	if !strings.Contains(screen(m), "no task matches") {
		t.Errorf("screen:\n%s", screen(m))
	}
	m, _ = press(t, m, "esc", "r", "ctrl+u", "enter")
	if !strings.Contains(screen(m), "The title is empty") {
		t.Errorf("screen:\n%s", screen(m))
	}
	m, _ = press(t, m, "esc")
	if len(m.Decisions()) != 0 {
		t.Fatalf("decisions after cancelling = %+v", m.Decisions())
	}
}

func TestFuzzy(t *testing.T) {
	if Fuzzy("bilex", "9kq2 Billing exports") < 0 || Fuzzy("xyz", "9kq2 Billing exports") >= 0 {
		t.Fatal("subsequence matching")
	}
	if Fuzzy("", "anything") != 0 {
		t.Fatal("empty query")
	}
	if Fuzzy("fix", "4xna Fix login") <= Fuzzy("fix", "f i x") {
		t.Error("consecutive word-start matches should rank higher")
	}
}

func TestWindowKeepsTheCursorVisible(t *testing.T) {
	src := fixture()
	for i := 0; i < 30; i++ {
		src.in.Proposals = append(src.in.Proposals, inbox.Proposal{ID: fmt.Sprintf("p9%07d", i), Title: "t",
			Threads: []inbox.Thread{{Harness: "codex", Session: fmt.Sprint(i)}}})
	}
	m := tea.Model(New(context.Background(), src, src.in, src.tasks))
	m, _ = m.Update(tea.WindowSizeMsg{Width: 60, Height: 12})
	keys := make([]string, 32)
	for i := range keys {
		keys[i] = "down"
	}
	got, _ := press(t, m, keys...)
	out := screen(got)
	if !strings.Contains(out, "p90000029") || strings.Contains(out, "p11111111") {
		t.Errorf("window:\n%s", out)
	}
	for _, l := range strings.Split(out, "\n") {
		if ansi.StringWidth(l) > 60 {
			t.Errorf("line wider than the window: %q", l)
		}
	}
}

// TestEngineAndHooksDoNotLoadTheTUI keeps Bubble Tea out of the hooks and
// of the inbox engine (ADR 0031).
func TestEngineAndHooksDoNotLoadTheTUI(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go not on PATH")
	}
	for _, pkg := range []string{"../../hooks", ".."} {
		out, err := exec.Command(gobin, "list", "-deps", pkg).CombinedOutput()
		if err != nil {
			t.Fatalf("go list %s: %v\n%s", pkg, err, out)
		}
		for _, dep := range strings.Fields(string(out)) {
			if strings.Contains(dep, "bubbletea") || strings.Contains(dep, "lipgloss") || strings.HasSuffix(dep, "/inbox/tui") {
				t.Errorf("%s depends on %s", pkg, dep)
			}
		}
	}
}

func TestRunReadsKeysUntilWriteOrQuit(t *testing.T) {
	src := fixture()
	var out bytes.Buffer
	res, err := Run(context.Background(), src, src.in, src.tasks, strings.NewReader("Aq"), &out)
	if err != nil || res != nil || len(src.applied) != 0 {
		t.Fatalf("quit: %+v, %v, applied %+v", res, err, src.applied)
	}
	res, err = Run(context.Background(), src, src.in, src.tasks, strings.NewReader("Aw"), &out)
	if err != nil || res == nil || len(res.Accepted) != 3 || len(src.applied) != 1 {
		t.Fatalf("write: %+v, %v, applied %+v", res, err, src.applied)
	}
}
