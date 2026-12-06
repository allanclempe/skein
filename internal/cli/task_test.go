package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/store"
)

func initHome(t *testing.T) string {
	t.Helper()
	requireGit(t)
	home := filepath.Join(t.TempDir(), "skein")
	if r := run(t, home, "init"); r.code != 0 {
		t.Fatalf("init = %d, stderr %q", r.code, r.stderr)
	}
	return home
}

func mustRun(t *testing.T, home string, args ...string) string {
	t.Helper()
	r := run(t, home, args...)
	if r.code != 0 {
		t.Fatalf("%v = %d, stdout %q, stderr %q", args, r.code, r.stdout, r.stderr)
	}
	return r.stdout
}

type jsonTask struct {
	ID      string   `json:"id"`
	ShortID string   `json:"short_id"`
	Title   string   `json:"title"`
	Closed  bool     `json:"closed"`
	Changed *bool    `json:"changed"`
	Tickets []string `json:"tickets"`
}

func decodeJSON[T any](t *testing.T, out string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	return v
}

func TestTaskCommandsNeedInit(t *testing.T) {
	home := filepath.Join(t.TempDir(), "skein")
	for _, args := range [][]string{{"new", "x"}, {"list"}, {"ls"}, {"find"}, {"show", "abcd"}, {"rename", "abcd", "x"}, {"close", "abcd"}, {"reopen", "abcd"}, {"link", "abcd", "--ticket", "A-1"}, {"unlink", "abcd", "--ticket", "A-1"}, {"cost"}} {
		if r := run(t, home, args...); r.code == 0 || !strings.Contains(r.stderr, "skein init") {
			t.Errorf("%v before init = %d, stderr %q", args, r.code, r.stderr)
		}
	}
}

func TestTaskCommands(t *testing.T) {
	home := initHome(t)

	if out := mustRun(t, home, "new", "Export", "invoices"); !strings.HasPrefix(out, "Created ") || !strings.HasSuffix(out, "  Export invoices\n") {
		t.Errorf("new = %q", out)
	}
	b := decodeJSON[jsonTask](t, mustRun(t, home, "create", "Timezone fix", "--json"))
	if len(b.ID) != 26 || b.ShortID != strings.ToLower(b.ID[18:]) || b.Title != "Timezone fix" || b.Closed {
		t.Fatalf("create --json = %+v", b)
	}

	list := decodeJSON[[]jsonTask](t, mustRun(t, home, "list", "--json"))
	if len(list) != 2 || list[0].ID != b.ID || list[1].Title != "Export invoices" || list[0].Tickets == nil {
		t.Fatalf("list --json = %+v", list)
	}
	a := list[1]
	out := mustRun(t, home, "ls")
	if !strings.HasPrefix(out, "ID") || !strings.Contains(out, a.ShortID) || !strings.Contains(out, "Timezone fix") {
		t.Errorf("ls = %q", out)
	}

	if out := mustRun(t, home, "rename", strings.ToUpper(a.ShortID[2:]), "Export", "invoices", "as", "CSV"); out != "Renamed "+a.ShortID+"  Export invoices as CSV\n" {
		t.Errorf("rename = %q", out)
	}

	c := decodeJSON[jsonTask](t, mustRun(t, home, "close", b.ShortID, "--json"))
	if !c.Closed || c.Changed == nil || !*c.Changed || c.ID != b.ID {
		t.Errorf("close --json = %+v", c)
	}
	if out := mustRun(t, home, "close", b.ID); !strings.Contains(out, "already closed") {
		t.Errorf("second close = %q", out)
	}
	if list := decodeJSON[[]jsonTask](t, mustRun(t, home, "list", "--json")); len(list) != 1 || list[0].ID != a.ID {
		t.Errorf("list after close = %+v", list)
	}
	if list := decodeJSON[[]jsonTask](t, mustRun(t, home, "list", "--closed", "--json")); len(list) != 1 || list[0].ID != b.ID {
		t.Errorf("list --closed = %+v", list)
	}
	if list := decodeJSON[[]jsonTask](t, mustRun(t, home, "list", "-a", "-n", "1", "--json")); len(list) != 1 || list[0].ID != b.ID {
		t.Errorf("list -a -n 1 = %+v", list)
	}
	if r := run(t, home, "list", "--all", "--closed"); r.code == 0 {
		t.Error("list --all --closed succeeded")
	}

	if out := mustRun(t, home, "reopen", b.ShortID); out != "Reopened "+b.ShortID+"  Timezone fix\n" {
		t.Errorf("reopen = %q", out)
	}
	r := decodeJSON[jsonTask](t, mustRun(t, home, "reopen", b.ShortID, "--json"))
	if r.Closed || r.Changed == nil || *r.Changed {
		t.Errorf("second reopen --json = %+v", r)
	}

	if list := decodeJSON[[]jsonTask](t, mustRun(t, home, "list", "-q", "csv", "--json")); len(list) != 1 || list[0].ID != a.ID {
		t.Errorf("list -q csv = %+v", list)
	}
	if r := run(t, home, "list", "-q", "nothing"); r.code != 0 || r.stdout != "" || !strings.Contains(r.stderr, "No tasks.") {
		t.Errorf("list -q nothing = %d %q %q", r.code, r.stdout, r.stderr)
	}

	// Every change is an event in the log.
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	read, err := s.ReadAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	counts := map[event.Type]int{}
	for _, e := range read.Events {
		counts[e.Type]++
	}
	if counts[event.TaskCreated] != 2 || counts[event.TaskRenamed] != 1 || counts[event.TaskClosed] != 1 || counts[event.TaskReopened] != 1 || len(read.Events) != 5 {
		t.Errorf("log = %v", counts)
	}

	for _, args := range [][]string{{"show", "abc"}, {"show", "zzzzzz"}, {"new", " "}, {"rename", a.ShortID, " "}} {
		if r := run(t, home, args...); r.code == 0 {
			t.Errorf("%v succeeded", args)
		}
	}
}

func TestShowAmbiguousAndWidened(t *testing.T) {
	home := initHome(t)
	const (
		c = "01JDW8H2C5E9QK7M3A2V6R4XNC"
		d = "01JDW8H2C5E9QK7M3B2V6R4XNC"
	)
	appendEvents(t, home,
		newEvent(t, c, event.TaskCreatedData{Title: "First"}),
		newEvent(t, d, event.TaskCreatedData{Title: "Second"}),
	)

	out := mustRun(t, home, "list")
	if !strings.Contains(out, "a2v6r4xnc") || !strings.Contains(out, "b2v6r4xnc") {
		t.Errorf("list does not widen colliding ids: %q", out)
	}
	r := run(t, home, "show", "6R4XNC")
	if r.code == 0 || !strings.Contains(r.stderr, "ambiguous") ||
		!strings.Contains(r.stderr, "a2v6r4xnc  open") || !strings.Contains(r.stderr, "Second") {
		t.Errorf("show of an ambiguous id = %d, stderr %q", r.code, r.stderr)
	}
	if out := mustRun(t, home, "show", "b2v6r4xnc", "--json"); !strings.Contains(out, `"id": "`+d+`"`) || !strings.Contains(out, `"short_id": "b2v6r4xnc"`) {
		t.Errorf("show --json = %q", out)
	}
}

func TestShowRendersLinksThreadsAndCost(t *testing.T) {
	home := initHome(t)
	const task = "01JDW8H2C5E9QK7M3T1V6R4XNA"
	usd := 1.5
	appendEvents(t, home,
		newEvent(t, task, event.TaskCreatedData{Title: "Invoice export"}),
		newEvent(t, task, event.TicketLinkedData{Provider: "linear", Key: "BLA-733", URL: "https://linear.app/x/BLA-733"}),
		newEvent(t, task, event.PRLinkedData{Provider: "github", Repo: "github.com/acme/app", Number: 88}),
		newEvent(t, task, event.PRRefreshedData{Provider: "github", Repo: "github.com/acme/app", Number: 88, State: "merged"}),
		newEvent(t, task, event.CommitLinkedData{Repo: "github.com/acme/app", SHA: strings.Repeat("ab", 20)}),
		newEvent(t, "", event.ThreadSeenData{Harness: "claude", Session: "s1", Cwd: "/work/app", StartedAt: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC), Branch: "bla-733"}),
		newEvent(t, "", event.ThreadSeenData{Harness: "codex", Session: "s2", Cwd: "/work/app", StartedAt: time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)}),
		newEvent(t, "", event.SummaryWrittenData{Harness: "claude", Session: "s1", Text: "pagination done, timezone left"}),
	)
	appendEvents(t, home,
		newEvent(t, task, event.SegmentStartedData{Harness: "claude", Session: "s1", Retroactive: true}),
		newEvent(t, task, event.SegmentStartedData{Harness: "codex", Session: "s2", Retroactive: true}),
	)
	appendEvents(t, home,
		newEvent(t, "", event.UsageReportedData{Harness: "claude", Session: "s1", Model: "opus", Input: 1200, Output: 300, CacheRead: 5000, CacheWrite: 400, RuntimeMs: 90000, CostUSD: &usd}),
		newEvent(t, "", event.UsageReportedData{Harness: "codex", Session: "s2", Model: "gpt", Input: 10, Output: 5, RuntimeMs: 2000}),
	)

	out := mustRun(t, home, "show", "4xna")
	for _, want := range []string{
		"1v6r4xna  Invoice export", "ID:       " + task, "State:    open", "Status:   done",
		"linear:BLA-733", "https://linear.app/x/BLA-733",
		"github.com/acme/app#88", "merged",
		"abababababab  github.com/acme/app",
		"claude s1", "bla-733", "pagination done, timezone left", "codex s2",
		"resume: cd '/work/app' && claude -r s1", "resume: codex resume -C '/work/app' s2",
		"Cost:     $1.50 + ?", "Runtime:  1m 32s",
		"1m 30s  $1.50  /work/app  bla-733", "2s      ?      /work/app",
		"opus   1.2k   300     5k          400          1m 30s   $1.50",
		"gpt", "total", "$1.50 + ?",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("show lacks %q:\n%s", want, out)
		}
	}
	gpt := out[strings.Index(out, "  gpt"):]
	if line, _, _ := strings.Cut(gpt, "\n"); !strings.HasSuffix(line, " ?") {
		t.Errorf("gpt usage without a reported cost or a price = %q, want ?", line)
	}

	type shown struct {
		ShortID string `json:"short_id"`
		Threads []struct {
			Session string `json:"session"`
			Summary string `json:"summary"`
		} `json:"threads"`
		Cost struct {
			Input   int64    `json:"input"`
			CostUSD *float64 `json:"cost_usd"`
			Unknown bool     `json:"unknown"`
		} `json:"cost"`
	}
	d := decodeJSON[shown](t, mustRun(t, home, "show", task, "--json"))
	if d.ShortID != "1v6r4xna" || len(d.Threads) != 2 || d.Threads[0].Session != "s2" || d.Threads[1].Summary == "" ||
		d.Cost.Input != 1210 || d.Cost.CostUSD == nil || *d.Cost.CostUSD != 1.5 || !d.Cost.Unknown {
		t.Errorf("show --json = %+v", d)
	}

	// A task with nothing linked renders — for every section.
	appendEvents(t, home, newEvent(t, "01JDW8H2C5E9QK7M3T1V6R4XNB", event.TaskCreatedData{Title: "Empty"}))
	out = mustRun(t, home, "show", "1v6r4xnb")
	if n := strings.Count(out, "\n  —\n"); n != 5 {
		t.Errorf("show of a bare task has %d empty sections, want 5:\n%s", n, out)
	}
}

func TestListAndShowDerivedState(t *testing.T) {
	home := initHome(t)
	const (
		repo     = "github.com/acme/app"
		drafted  = "01JDW8H2C5E9QK7M3T1V6R4XNA"
		reviewed = "01JDW8H2C5E9QK7M3T1V6R4XNB"
		merged   = "01JDW8H2C5E9QK7M3T1V6R4XNC"
		closed   = "01JDW8H2C5E9QK7M3T1V6R4XND"
	)
	pr := func(task string, n int, state string, draft bool, title string) []event.Event {
		return []event.Event{
			newEvent(t, task, event.PRLinkedData{Provider: "github", Repo: repo, Number: n}),
			newEvent(t, task, event.PRRefreshedData{Provider: "github", Repo: repo, Number: n, State: state, Draft: draft, Title: title}),
		}
	}
	events := []event.Event{
		newEvent(t, drafted, event.TaskCreatedData{Title: "Drafted"}),
		newEvent(t, reviewed, event.TaskCreatedData{Title: "Reviewed"}),
		newEvent(t, merged, event.TaskCreatedData{Title: "Merged"}),
		newEvent(t, closed, event.TaskCreatedData{Title: "Closed"}),
		newEvent(t, closed, event.TaskClosedData{}),
	}
	events = append(events, pr(drafted, 1, event.PROpen, true, "Draft export")...)
	events = append(events, pr(reviewed, 2, event.PROpen, false, "")...)
	events = append(events, pr(merged, 3, event.PRMerged, false, "")...)
	appendEvents(t, home, events...)

	out := mustRun(t, home, "list")
	for _, want := range []string{"STATE  STATUS", "1v6r4xna  open   active", "1v6r4xnb  open   in review", "1v6r4xnc  open   done"} {
		if !strings.Contains(out, want) {
			t.Errorf("list lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Closed") {
		t.Errorf("list shows a closed task:\n%s", out)
	}

	type listed struct {
		ShortID string `json:"short_id"`
		Status  string `json:"status"`
	}
	ids := func(args ...string) []string {
		var out []string
		for _, l := range decodeJSON[[]listed](t, mustRun(t, home, append([]string{"list", "--json"}, args...)...)) {
			out = append(out, l.ShortID+"="+l.Status)
		}
		return out
	}
	for _, tt := range []struct {
		args []string
		want string
	}{
		{nil, "[1v6r4xnc=done 1v6r4xnb=in review 1v6r4xna=active]"},
		{[]string{"--state", "done"}, "[1v6r4xnd=done 1v6r4xnc=done]"},
		{[]string{"--state", "done", "--closed"}, "[1v6r4xnd=done]"},
		{[]string{"--state", "in-review"}, "[1v6r4xnb=in review]"},
		{[]string{"--state", "ACTIVE"}, "[1v6r4xna=active]"},
	} {
		if got := fmt.Sprint(ids(tt.args...)); got != tt.want {
			t.Errorf("list %v = %s, want %s", tt.args, got, tt.want)
		}
	}
	if r := run(t, home, "list", "--state", "merged"); r.code == 0 || !strings.Contains(r.stderr, "active, in-review or done") {
		t.Errorf("list --state merged = %d, stderr %q", r.code, r.stderr)
	}

	out = mustRun(t, home, "show", "4xna")
	for _, want := range []string{"State:    open", "Status:   active", "github.com/acme/app#1  github  draft  Draft export"} {
		if !strings.Contains(out, want) {
			t.Errorf("show lacks %q:\n%s", want, out)
		}
	}
	type shownPR struct {
		Number int    `json:"number"`
		State  string `json:"state"`
		Draft  bool   `json:"draft"`
		Title  string `json:"title"`
		Status string `json:"status"`
	}
	type shown struct {
		Status       string    `json:"status"`
		PullRequests []shownPR `json:"pull_requests"`
	}
	d := decodeJSON[shown](t, mustRun(t, home, "show", drafted, "--json"))
	if d.Status != "active" || len(d.PullRequests) != 1 ||
		d.PullRequests[0] != (shownPR{Number: 1, State: "open", Draft: true, Title: "Draft export", Status: "draft"}) {
		t.Errorf("show --json = %+v", d)
	}
	if d := decodeJSON[shown](t, mustRun(t, home, "show", closed, "--json")); d.Status != "done" {
		t.Errorf("closed task status = %q, want done", d.Status)
	}
}
