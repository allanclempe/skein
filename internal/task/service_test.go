package task

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/taskid"
)

// newService sets up a data directory as skein init does and opens a
// service on it.
func newService(t *testing.T) (*Service, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	empty := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", empty)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	home := t.TempDir()
	if _, err := store.InitRepo(context.Background(), home); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(home, &config.Config{Device: config.Device{ID: "laptop-7f3a"}}); err != nil {
		t.Fatal(err)
	}
	return open(t, home), home
}

// open opens another service on home, as another process would.
func open(t *testing.T, home string) *Service {
	t.Helper()
	s, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	ix, err := index.Open(context.Background(), index.Path(home))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	return New(s, ix)
}

// logTypes returns the type and task of every event in the log, in HLC
// order.
func logTypes(t *testing.T, s *Service) []string {
	t.Helper()
	read, err := s.store.ReadAll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	events := read.Events
	slices.SortFunc(events, func(a, b event.Event) int { return strings.Compare(a.HLC, b.HLC) })
	var out []string
	for _, e := range events {
		out = append(out, string(e.Type)+" "+e.Task)
	}
	return out
}

func titles(tasks []Task) []string {
	var out []string
	for _, t := range tasks {
		out = append(out, t.Title)
	}
	return out
}

func TestLifecycle(t *testing.T) {
	s, home := newService(t)
	ctx := context.Background()

	if _, err := s.Create(ctx, "  \t "); err == nil {
		t.Error("Create with an empty title succeeded")
	}
	a, err := s.Create(ctx, "  Export   invoices ")
	if err != nil {
		t.Fatal(err)
	}
	if !taskid.Valid(a.ID) || a.ShortID != strings.ToLower(a.ID[18:]) || a.Title != "Export invoices" || a.Closed || a.CreatedAt == nil {
		t.Fatalf("Create = %+v", a)
	}
	b, err := s.Create(ctx, "Timezone fix")
	if err != nil {
		t.Fatal(err)
	}

	// Another process sees both straight away, newest first.
	other := open(t, home)
	list, err := other.List(ctx, ListOptions{})
	if err != nil || !slices.Equal(titles(list), []string{"Timezone fix", "Export invoices"}) {
		t.Fatalf("List = %v, %v", titles(list), err)
	}

	if r, err := s.Rename(ctx, a.ShortID[4:], "Export invoices as CSV"); err != nil || r.Title != "Export invoices as CSV" {
		t.Fatalf("Rename = %+v, %v", r, err)
	}
	if _, err := s.Rename(ctx, a.ID, "Export invoices as CSV"); err != nil {
		t.Fatal(err)
	}

	c, changed, err := s.Close(ctx, strings.ToUpper(b.ShortID))
	if err != nil || !changed || !c.Closed {
		t.Fatalf("Close = %+v, %v, %v", c, changed, err)
	}
	if _, changed, err := other.Close(ctx, b.ID); err != nil || changed {
		t.Fatalf("second Close = %v, %v", changed, err)
	}
	for opts, want := range map[Status][]string{
		Open:   {"Export invoices as CSV"},
		Closed: {"Timezone fix"},
		All:    {"Timezone fix", "Export invoices as CSV"},
	} {
		got, err := other.List(ctx, ListOptions{Status: opts})
		if err != nil || !slices.Equal(titles(got), want) {
			t.Errorf("List(status %d) = %v, %v; want %v", opts, titles(got), err, want)
		}
	}
	if got, _ := s.List(ctx, ListOptions{Status: All, Limit: 1}); !slices.Equal(titles(got), []string{"Timezone fix"}) {
		t.Errorf("List(limit 1) = %v", titles(got))
	}

	r, changed, err := s.Reopen(ctx, b.ShortID)
	if err != nil || !changed || r.Closed {
		t.Fatalf("Reopen = %+v, %v, %v", r, changed, err)
	}
	if _, changed, err := s.Reopen(ctx, b.ShortID); err != nil || changed {
		t.Fatalf("second Reopen = %v, %v", changed, err)
	}

	// Only real changes were written, each a valid event of its task.
	want := []string{
		"task.created " + a.ID,
		"task.created " + b.ID,
		"task.renamed " + a.ID,
		"task.closed " + b.ID,
		"task.reopened " + b.ID,
	}
	if got := logTypes(t, s); !slices.Equal(got, want) {
		t.Errorf("log = %v, want %v", got, want)
	}
}

func TestListQueryAndTicket(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()
	a, _ := s.Create(ctx, "Invoice export")
	b, _ := s.Create(ctx, "Timezone handling in invoices")
	c, _ := s.Create(ctx, "Dashboards")
	link := func(task, provider, key string) {
		e, err := newEvent(task, event.TicketLinkedData{Provider: provider, Key: key})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.append(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	link(a.ID, "linear", "BLA-733")
	link(c.ID, "jira", "BLA-733")
	if _, _, err := s.Close(ctx, c.ID); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		opts ListOptions
		want []string
	}{
		{ListOptions{Query: "timezone"}, []string{b.Title}},
		{ListOptions{Query: "invoice*"}, []string{a.Title, b.Title}},
		{ListOptions{Query: "bla-733"}, []string{a.Title}},
		{ListOptions{Query: "bla-733", Status: All}, []string{c.Title, a.Title}},
		{ListOptions{Query: "nothing"}, nil},
		{ListOptions{Ticket: "bla-733"}, []string{a.Title}},
		{ListOptions{Ticket: "BLA-733", Status: All}, []string{c.Title, a.Title}},
		{ListOptions{Ticket: "jira:BLA-733", Status: All}, []string{c.Title}},
		{ListOptions{Ticket: "Linear:BLA-733", Query: "invoice"}, []string{a.Title}},
		{ListOptions{Ticket: "OPS-1"}, nil},
	} {
		got, err := s.List(ctx, tc.opts)
		if err != nil || !slices.Equal(titles(got), tc.want) {
			t.Errorf("List(%+v) = %v, %v; want %v", tc.opts, titles(got), err, tc.want)
		}
	}
	if keys, err := s.Tickets(ctx, a.ID); err != nil || !slices.Equal(keys, []string{"linear:BLA-733"}) {
		t.Errorf("Tickets = %v, %v", keys, err)
	}
}

// appendRaw writes events with the given task ids, as another client could.
func appendRaw(t *testing.T, s *Service, task string, ps ...event.Payload) {
	t.Helper()
	var events []event.Event
	for _, p := range ps {
		e, err := newEvent(task, p)
		if err != nil {
			t.Fatal(err)
		}
		switch p.EventType() {
		case event.ThreadSeen, event.UsageReported, event.SummaryWritten:
			e.Task = ""
		}
		events = append(events, e)
	}
	if _, err := s.store.AppendEvents(context.Background(), events); err != nil {
		t.Fatal(err)
	}
}

func TestResolveWidensAndListsCandidates(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()
	const (
		c = "01JDW8H2C5E9QK7M3A2V6R4XNC"
		d = "01JDW8H2C5E9QK7M3B2V6R4XNC"
	)
	appendRaw(t, s, c, event.TaskCreatedData{Title: "First"})
	appendRaw(t, s, d, event.TaskCreatedData{Title: "Second"})

	list, err := s.List(ctx, ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var shorts []string
	for _, task := range list {
		shorts = append(shorts, task.ShortID)
	}
	if !slices.Equal(shorts, []string{"b2v6r4xnc", "a2v6r4xnc"}) {
		t.Errorf("short ids = %v", shorts)
	}

	_, err = s.Show(ctx, "6r4xnc")
	var amb *AmbiguousError
	if !errors.As(err, &amb) || len(amb.Candidates) != 2 || amb.Candidates[0].Title != "First" || amb.Candidates[1].ShortID != "b2v6r4xnc" {
		t.Fatalf("Show of an ambiguous suffix = %v", err)
	}
	if d, err := s.Show(ctx, "A2V6R4XNC"); err != nil || d.ID != c {
		t.Errorf("Show(A2V6R4XNC) = %+v, %v", d.Task, err)
	}
	if _, err := s.Show(ctx, "zzzzzz"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Show of an unknown id = %v", err)
	}
}

func TestShow(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()
	a, _ := s.Create(ctx, "Invoice export")
	b, _ := s.Create(ctx, "Reports")
	started := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	usd := func(v float64) *float64 { return &v }

	appendRaw(t, s, a.ID,
		event.TicketLinkedData{Provider: "linear", Key: "BLA-733", URL: "https://linear.app/x/BLA-733"},
		event.TicketRefreshedData{Provider: "linear", Key: "BLA-733", Title: "CSV export", Status: "In Progress"},
		event.PRLinkedData{Provider: "github", Repo: "github.com/acme/app", Number: 88},
		event.PRRefreshedData{Provider: "github", Repo: "github.com/acme/app", Number: 88, State: "open"},
		event.CommitLinkedData{Repo: "github.com/acme/app", SHA: strings.Repeat("ab", 20)},
		event.ThreadSeenData{Harness: "claude", Session: "s1", Cwd: "/work/app", StartedAt: started, Branch: "bla-733"},
		event.SegmentStartedData{Harness: "claude", Session: "s1"},
		event.SummaryWrittenData{Harness: "claude", Session: "s1", Text: "pagination done\ntimezone left"},
	)
	read, err := s.store.ReadAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var seg string
	for _, e := range read.Events {
		if e.Type == event.SegmentStarted {
			seg = e.ID
		}
	}
	appendRaw(t, s, "",
		event.UsageReportedData{Harness: "claude", Session: "s1", Segment: seg, Model: "opus", Input: 100, Output: 50, CacheRead: 300, CacheWrite: 20, RuntimeMs: 60000, CostUSD: usd(1.25)},
		event.UsageReportedData{Harness: "claude", Session: "s1", Segment: seg, Model: "haiku", Input: 10, Output: 5, RuntimeMs: 1000},
	)

	d, err := s.Show(ctx, a.ShortID)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Tickets) != 1 || d.Tickets[0] != (Ticket{"linear", "BLA-733", "https://linear.app/x/BLA-733", "CSV export", "In Progress"}) {
		t.Errorf("tickets = %+v", d.Tickets)
	}
	if len(d.PullRequests) != 1 || d.PullRequests[0].Number != 88 || d.PullRequests[0].State != "open" {
		t.Errorf("pull requests = %+v", d.PullRequests)
	}
	if len(d.Commits) != 1 || d.Commits[0].SHA != strings.Repeat("ab", 20) {
		t.Errorf("commits = %+v", d.Commits)
	}
	if len(d.Threads) != 1 || d.Threads[0].Summary != "pagination done\ntimezone left" || !d.Threads[0].Current ||
		d.Threads[0].StartedAt == nil || !d.Threads[0].StartedAt.Equal(started) || d.Threads[0].Branch != "bla-733" {
		t.Errorf("threads = %+v", d.Threads)
	}
	if len(d.Usage) != 2 || d.Usage[0].Model != "haiku" || d.Usage[0].CostUSD != nil || !d.Usage[0].Unknown ||
		d.Usage[1].Model != "opus" || *d.Usage[1].CostUSD != 1.25 || d.Usage[1].Unknown || d.Usage[1].Estimated {
		t.Errorf("usage = %+v", d.Usage)
	}
	if d.Cost.Input != 110 || d.Cost.RuntimeMs != 61000 || *d.Cost.CostUSD != 1.25 || *d.Cost.ReportedUSD != 1.25 ||
		d.Cost.EstimatedUSD != nil || d.Cost.Estimated || !d.Cost.Unknown {
		t.Errorf("cost = %+v", d.Cost)
	}
	if th := d.Threads[0].Cost; th.Input != 110 || *th.CostUSD != 1.25 || !th.Unknown {
		t.Errorf("thread cost = %+v", th)
	}

	// The thread moves on to task B: still listed on A, no longer current.
	appendRaw(t, s, b.ID, event.SegmentStartedData{Harness: "claude", Session: "s1"})
	if d, err := s.Show(ctx, a.ID); err != nil || len(d.Threads) != 1 || d.Threads[0].Current {
		t.Errorf("threads after moving on = %+v, %v", d.Threads, err)
	}

	empty, err := s.Show(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(empty)
	for _, want := range []string{`"tickets":[]`, `"pull_requests":[]`, `"commits":[]`, `"usage":[]`, `"id":"` + b.ID + `"`, `"short_id":"` + b.ShortID + `"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("JSON %s lacks %s", raw, want)
		}
	}
	if !strings.Contains(string(raw), `"cost":{"input":0,`) || !strings.Contains(string(raw), `"cost_usd":null,"estimated":false,"unknown":false`) {
		t.Errorf("JSON of a task without usage has a cost: %s", raw)
	}
}

func TestCost(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()
	a, _ := s.Create(ctx, "Invoice export")
	b, _ := s.Create(ctx, "Reports")
	usd := func(v float64) *float64 { return &v }

	// s1 works on A; s2's usage is reported unattached, then A adopts it
	// retroactively; s3 is on B; s4 stays unattached.
	appendRaw(t, s, a.ID, event.SegmentStartedData{Harness: "claude", Session: "s1"})
	appendRaw(t, s, b.ID, event.SegmentStartedData{Harness: "claude", Session: "s3"})
	segs := map[string]string{}
	read, err := s.store.ReadAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range read.Events {
		if e.Type == event.SegmentStarted {
			var p event.SegmentStartedData
			if err := json.Unmarshal(e.Data, &p); err != nil {
				t.Fatal(err)
			}
			segs[p.Session] = e.ID
		}
	}
	appendRaw(t, s, "",
		event.UsageReportedData{Harness: "claude", Session: "s1", Segment: segs["s1"], Model: "opus", Input: 100, RuntimeMs: 1000, CostUSD: usd(1.25)},
		event.UsageReportedData{Harness: "claude", Session: "s1", Segment: segs["s1"], Model: "luna", Input: 200, RuntimeMs: 2000},
		event.UsageReportedData{Harness: "codex", Session: "s2", Model: "luna", Input: 300, RuntimeMs: 3000},
		event.UsageReportedData{Harness: "codex", Session: "s2", Model: "mystery", Input: 7, RuntimeMs: 4000},
		event.UsageReportedData{Harness: "claude", Session: "s3", Segment: segs["s3"], Model: "opus", Input: 10, CostUSD: usd(0.5)},
		event.UsageReportedData{Harness: "codex", Session: "s4", Model: "luna", Input: 1000},
	)
	appendRaw(t, s, a.ID, event.SegmentStartedData{Harness: "codex", Session: "s2", Retroactive: true})
	before, _ := s.store.ReadAll(ctx)

	// Without a price table, only reported costs count.
	rep, err := s.Cost(ctx, CostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if *rep.Total.CostUSD != 1.75 || rep.Total.Estimated || !rep.Total.Unknown || rep.Total.Input != 1617 {
		t.Errorf("total without estimates = %+v", rep.Total)
	}

	// luna costs $0.01 per input token; mystery is not in the table.
	s.Estimate = func(model string, u Tokens) (float64, bool) {
		return float64(u.Input) / 100, model == "luna"
	}
	rep, err = s.Cost(ctx, CostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// 1.25 + 0.5 reported, (200 + 300 + 1000) / 100 estimated.
	if *rep.Total.CostUSD != 16.75 || *rep.Total.ReportedUSD != 1.75 || *rep.Total.EstimatedUSD != 15 ||
		!rep.Total.Estimated || !rep.Total.Unknown || rep.Total.RuntimeMs != 10000 {
		t.Errorf("total = %+v", rep.Total)
	}
	if len(rep.Tasks) != 2 ||
		rep.Tasks[0].ID != a.ID || rep.Tasks[0].ShortID != a.ShortID || rep.Tasks[0].Title != "Invoice export" ||
		*rep.Tasks[0].CostUSD != 6.25 || !rep.Tasks[0].Estimated || !rep.Tasks[0].Unknown || rep.Tasks[0].Input != 607 ||
		rep.Tasks[1].ID != b.ID || *rep.Tasks[1].CostUSD != 0.5 || rep.Tasks[1].Estimated || rep.Tasks[1].Unknown {
		t.Errorf("tasks = %+v", rep.Tasks)
	}
	if len(rep.Untasked) != 1 || *rep.Untasked[0].CostUSD != 10 || rep.Untasked[0].Threads != 1 {
		t.Errorf("untasked = %+v", rep.Untasked)
	}
	if *rep.Buckets.Tasks.CostUSD != 6.75 || *rep.Buckets.Untasked.CostUSD != 10 || rep.Buckets.AdHoc.CostUSD != nil {
		t.Errorf("buckets = %+v", rep.Buckets)
	}
	if len(rep.Threads) != 4 || rep.Threads[0].Session != "s4" || rep.Threads[1].Session != "s1" || *rep.Threads[1].CostUSD != 3.25 ||
		rep.Threads[2].Session != "s2" || rep.Threads[2].Task != a.ID || *rep.Threads[2].CostUSD != 3 || !rep.Threads[2].Unknown {
		t.Errorf("threads = %+v", rep.Threads)
	}
	if len(rep.Models) != 3 || rep.Models[0].Model != "luna" || *rep.Models[0].CostUSD != 15 || !rep.Models[0].Estimated ||
		rep.Models[1].Model != "opus" || *rep.Models[1].CostUSD != 1.75 || rep.Models[1].Estimated ||
		rep.Models[2].Model != "mystery" || rep.Models[2].CostUSD != nil || !rep.Models[2].Unknown {
		t.Errorf("models = %+v", rep.Models)
	}

	// Show prices the same rows: the task's adopted usage included.
	d, err := s.Show(ctx, a.ShortID)
	if err != nil {
		t.Fatal(err)
	}
	if *d.Cost.CostUSD != 6.25 || !d.Cost.Estimated || !d.Cost.Unknown || len(d.Usage) != 3 || d.Usage[0].Model != "luna" ||
		*d.Usage[0].CostUSD != 5 || *d.Usage[0].EstimatedUSD != 5 || d.Usage[1].Model != "mystery" || d.Usage[1].CostUSD != nil {
		t.Errorf("show cost = %+v, usage %+v", d.Cost, d.Usage)
	}
	for _, th := range d.Threads {
		if want := map[string]float64{"s1": 3.25, "s2": 3}[th.Session]; th.Cost.CostUSD == nil || *th.Cost.CostUSD != want {
			t.Errorf("thread %s cost = %+v, want %v", th.Session, th.Cost, want)
		}
	}

	one, err := s.Cost(ctx, CostOptions{Task: b.ShortID})
	if err != nil || len(one.Tasks) != 1 || one.Tasks[0].ID != b.ID || len(one.Threads) != 1 || *one.Total.CostUSD != 0.5 {
		t.Errorf("cost of B = %+v, %v", one, err)
	}
	costs, err := s.Costs(ctx)
	if err != nil || len(costs) != 2 || *costs[a.ID].CostUSD != 6.25 || *costs[b.ID].CostUSD != 0.5 {
		t.Errorf("costs = %+v, %v", costs, err)
	}
	if future, err := s.Cost(ctx, CostOptions{Since: time.Now().Add(time.Hour)}); err != nil || len(future.Tasks) != 0 || future.Total.CostUSD != nil || future.Since == nil {
		t.Errorf("cost since the future = %+v, %v", future, err)
	}
	if recent, err := s.Cost(ctx, CostOptions{Since: time.Now().Add(-time.Hour)}); err != nil || *recent.Total.CostUSD != 16.75 {
		t.Errorf("cost since an hour ago = %+v, %v", recent, err)
	}
	if _, err := s.Cost(ctx, CostOptions{Task: "zzzzzz"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("cost of an unknown task = %v", err)
	}

	// Reading cost writes nothing.
	if after, _ := s.store.ReadAll(ctx); len(after.Events) != len(before.Events) {
		t.Errorf("cost wrote %d events", len(after.Events)-len(before.Events))
	}
}
