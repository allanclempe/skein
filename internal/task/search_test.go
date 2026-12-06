package task

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
)

func TestThreadTitle(t *testing.T) {
	ignored := []string{"main", "wip*"}
	tests := []struct {
		name                        string
		localTitle, summary, prompt string
		branch, cwd                 string
		want                        string
	}{
		{
			name: "harness title wins", localTitle: "  Fix CSV export\n",
			summary: "Did something else", prompt: "first prompt", branch: "feat/x", cwd: "/repo/app",
			want: "Fix CSV export",
		},
		{
			name:    "summary headline strips files and takes first sentence",
			summary: "Fixed race in sync_test.go when two workers run. Left retry logic for later · files: sync.go, sync_test.go",
			want:    "Fixed race in sync_test.go when two workers run",
		},
		{
			name:    "summary with only files suffix keeps prose",
			summary: "Added glob matcher · files: branch.go",
			want:    "Added glob matcher",
		},
		{
			name:   "falls back to first prompt",
			prompt: "investigate slow query in index.db",
			branch: "main", cwd: "/repo/skein",
			want: "investigate slow query in index.db",
		},
		{
			name:   "falls back to non-ignored branch",
			branch: "feat/invoice-csv", cwd: "/repo/skein",
			want: "feat/invoice-csv",
		},
		{
			name:   "ignored glob branch falls back to cwd dir",
			branch: "wip-scratch", cwd: "/home/me/Projects/skein",
			want: "Work in skein",
		},
		{
			name: "empty everything",
			want: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ThreadTitle(tc.localTitle, tc.summary, tc.prompt, tc.branch, tc.cwd, ignored); got != tc.want {
				t.Errorf("ThreadTitle = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBestMatchedPrompt(t *testing.T) {
	prompts := []string{
		"check why sync fails",
		"fix the flaky race condition in sync_test.go when hooks run",
		"also check sync_test.go on windows",
	}
	if got := bestMatchedPrompt(prompts, "flaky sync_test"); !strings.Contains(got, "flaky race condition") {
		t.Errorf("multi-term match = %q", got)
	}
	// Tie goes to latest prompt.
	if got := bestMatchedPrompt(prompts, "sync_test"); !strings.Contains(got, "windows") {
		t.Errorf("tie break = %q, want latest", got)
	}
	if got := bestMatchedPrompt(prompts, "win*"); !strings.Contains(got, "windows") {
		t.Errorf("prefix match = %q", got)
	}
	if got := bestMatchedPrompt(prompts, "nonexistent"); got != "" {
		t.Errorf("no match = %q, want empty", got)
	}
}

func TestSearchUnifiedAndShowResume(t *testing.T) {
	s, _ := newService(t)
	st, ix := s.store, s.index
	ctx := context.Background()
	s.IgnoredBranches = config.DefaultIgnoreBranches

	t1, err := s.CreateLinked(ctx, "Export invoices as CSV", Refs{Tickets: []TicketRef{{Provider: "linear", Key: "BLA-733"}}})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := s.Create(ctx, "Old closed task")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Close(ctx, t2.ID); err != nil {
		t.Fatal(err)
	}

	base := time.Now().UTC().Truncate(time.Second)
	cost1 := 1.25
	cost2 := 0.40
	var seg1 string
	if _, err := st.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		var evs []event.Event
		add := func(typ event.Type, taskID string, data any) string {
			e, err := event.New(clock, typ, taskID, data)
			if err != nil {
				t.Fatal(err)
			}
			evs = append(evs, e)
			return e.ID
		}
		// Attached local thread on t1 (claude).
		add(event.ThreadSeen, "", event.ThreadSeenData{
			Harness: event.HarnessClaude, Session: "sess-t1", Cwd: "/home/me/app",
			Branch: "feat/bla-733-csv", Repo: "github.com/acme/app", StartedAt: base,
		})
		seg1 = add(event.SegmentStarted, t1.ID, event.SegmentStartedData{Harness: event.HarnessClaude, Session: "sess-t1"})
		add(event.UsageReported, "", event.UsageReportedData{
			Harness: event.HarnessClaude, Session: "sess-t1", Segment: seg1, Model: "claude-opus-5-5",
			Input: 1000, Output: 500, RuntimeMs: 5000, CostUSD: &cost1,
		})
		add(event.SummaryWritten, "", event.SummaryWrittenData{
			Harness: event.HarnessClaude, Session: "sess-t1", Text: "Pagination done, timezone bug left · files: export.go", Source: "heuristic",
		})

		// Attached local thread on closed t2 (codex).
		add(event.ThreadSeen, "", event.ThreadSeenData{
			Harness: event.HarnessCodex, Session: "sess-t2", Cwd: "/home/me/app",
			Branch: "feat/old", Repo: "github.com/acme/app", StartedAt: base.Add(-2 * time.Hour),
		})
		add(event.SegmentStarted, t2.ID, event.SegmentStartedData{Harness: event.HarnessCodex, Session: "sess-t2"})
		add(event.SummaryWritten, "", event.SummaryWrittenData{
			Harness: event.HarnessCodex, Session: "sess-t2", Text: "Wrapped up old task", Source: "heuristic",
		})

		// Unattached local thread on main (claude) — matched via prompt and summary.
		add(event.ThreadSeen, "", event.ThreadSeenData{
			Harness: event.HarnessClaude, Session: "sess-unattached", Cwd: "/home/me/skein",
			Branch: "main", Repo: "github.com/acme/skein", StartedAt: base.Add(time.Hour),
		})
		add(event.UsageReported, "", event.UsageReportedData{
			Harness: event.HarnessClaude, Session: "sess-unattached", Segment: "", Model: "claude-opus-5-5",
			Input: 500, Output: 200, RuntimeMs: 2000, CostUSD: &cost2,
		})
		add(event.SummaryWritten, "", event.SummaryWrittenData{
			Harness: event.HarnessClaude, Session: "sess-unattached", Text: "Fixed flaky sync race condition in test suite", Source: "heuristic",
		})

		// Dismissed unattached thread.
		add(event.ThreadSeen, "", event.ThreadSeenData{
			Harness: event.HarnessClaude, Session: "sess-dismissed", Cwd: "/home/me/skein",
			Branch: "main", Repo: "github.com/acme/skein", StartedAt: base.Add(30 * time.Minute),
		})
		add(event.SummaryWritten, "", event.SummaryWrittenData{
			Harness: event.HarnessClaude, Session: "sess-dismissed", Text: "Quick question about flaky sync", Source: "heuristic",
		})
		add(event.ThreadDismissed, "", event.ThreadDismissedData{Harness: event.HarnessClaude, Session: "sess-dismissed"})
		return evs, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	// Populate local prompt/title metadata.
	if err := ix.PutThreadLocal(ctx, index.ThreadLocal{
		Harness: event.HarnessClaude, Session: "sess-t1",
		Title:   "Invoice CSV export",
		Prompts: []string{"build csv exporter", "fix midnight utc offset in invoice formatter"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ix.PutThreadLocal(ctx, index.ThreadLocal{
		Harness: event.HarnessClaude, Session: "sess-unattached",
		Prompts: []string{"debug flaky race in sync_test.go and midnight utc check"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ix.PutThreadLocal(ctx, index.ThreadLocal{
		Harness: event.HarnessCodex, Session: "sess-t2",
		Prompts: []string{"migrate legacy billing table"},
	}); err != nil {
		t.Fatal(err)
	}

	// Show populates Title, Local, and ResumeCommand.
	detail, err := s.Show(ctx, t1.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Threads) != 1 || detail.Threads[0].Title != "Invoice CSV export" || !detail.Threads[0].Local ||
		detail.Threads[0].ResumeCommand != "cd '/home/me/app' && claude -r sess-t1" {
		t.Fatalf("Show threads = %+v", detail.Threads)
	}

	// List -q finds t1 through its local prompt even when the word isn't in task title or summary.
	listed, err := s.List(ctx, ListOptions{Query: "midnight"})
	if err != nil || len(listed) != 1 || listed[0].ID != t1.ID {
		t.Fatalf("List -q midnight = %+v, %v", listed, err)
	}

	// Unified Search ("midnight"): finds BOTH t1 (via attached prompt) and sess-unattached (via prompt).
	res, err := s.Search(ctx, SearchOptions{Query: "midnight"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Results) != 2 {
		t.Fatalf("Search(midnight) = %d results: %+v", len(res.Results), res.Results)
	}
	var gotTask, gotThread bool
	for _, h := range res.Results {
		switch h.Kind {
		case "task":
			gotTask = true
			if h.Task.ID != t1.ID || len(h.Task.Threads) != 1 || !strings.Contains(h.Task.Threads[0].MatchedPrompt, "midnight utc") ||
				h.Task.Threads[0].ResumeCommand == "" {
				t.Errorf("task hit = %+v", h.Task)
			}
		case "thread":
			gotThread = true
			if h.Thread.Session != "sess-unattached" || h.Thread.Title != "Fixed flaky sync race condition in test suite" ||
				!strings.Contains(h.Thread.MatchedPrompt, "midnight utc") || h.Thread.Cost.CostUSD == nil || *h.Thread.Cost.CostUSD != cost2 ||
				h.Thread.ResumeCommand != "cd '/home/me/skein' && claude -r sess-unattached" {
				t.Errorf("thread hit = %+v", h.Thread)
			}
		}
	}
	if !gotTask || !gotThread {
		t.Fatalf("wanted both task and thread hits, got task=%v thread=%v", gotTask, gotThread)
	}

	// Dismissed threads stay hidden unless IncludeDismissed is set.
	flaky, err := s.Search(ctx, SearchOptions{Query: "flaky"})
	if err != nil || len(flaky.Results) != 1 || flaky.Results[0].Thread.Session != "sess-unattached" {
		t.Fatalf("Search(flaky) = %+v, %v", flaky.Results, err)
	}
	flakyAll, err := s.Search(ctx, SearchOptions{Query: "flaky", IncludeDismissed: true})
	if err != nil || len(flakyAll.Results) != 2 {
		t.Fatalf("Search(flaky, dismissed) = %+v, %v", flakyAll.Results, err)
	}

	// ScopeThreads finds threads flat (including by ticket key BLA-733 and on closed tasks).
	byTicket, err := s.Search(ctx, SearchOptions{Query: "BLA-733", Scope: ScopeThreads})
	if err != nil || len(byTicket.Results) != 1 || byTicket.Results[0].Thread.Session != "sess-t1" ||
		byTicket.Results[0].Thread.Task == nil || byTicket.Results[0].Thread.Task.ID != t1.ID {
		t.Fatalf("Search(BLA-733, threads) = %+v, %v", byTicket.Results, err)
	}
	closedTh, err := s.Search(ctx, SearchOptions{Query: "legacy billing", Scope: ScopeThreads})
	if err != nil || len(closedTh.Results) != 1 || closedTh.Results[0].Thread.Session != "sess-t2" ||
		closedTh.Results[0].Thread.ResumeCommand != "codex resume -C '/home/me/app' sess-t2" {
		t.Fatalf("Search(closed thread) = %+v, %v", closedTh.Results, err)
	}

	// Filters: harness, repo, branch glob.
	codexOnly, err := s.Search(ctx, SearchOptions{Scope: ScopeThreads, Harness: "codex"})
	if err != nil || len(codexOnly.Results) != 1 || codexOnly.Results[0].Thread.Session != "sess-t2" {
		t.Fatalf("harness filter = %+v, %v", codexOnly.Results, err)
	}
	branchGlob, err := s.Search(ctx, SearchOptions{Scope: ScopeAll, Branch: "feat/bla-*"})
	if err != nil || len(branchGlob.Results) != 1 || branchGlob.Results[0].Task.ID != t1.ID {
		t.Fatalf("branch glob filter = %+v, %v", branchGlob.Results, err)
	}
	repoFilter, err := s.Search(ctx, SearchOptions{Scope: ScopeUnattached, Repo: "skein"})
	if err != nil || len(repoFilter.Results) != 1 || repoFilter.Results[0].Thread.Session != "sess-unattached" {
		t.Fatalf("repo filter = %+v, %v", repoFilter.Results, err)
	}

	// Browse mode (empty query) orders newest first across tasks and unattached threads.
	browse, err := s.Search(ctx, SearchOptions{})
	if err != nil || len(browse.Results) != 2 || browse.Results[0].Kind != "thread" || browse.Results[1].Kind != "task" {
		t.Fatalf("browse = %+v, %v", browse.Results, err)
	}

	// IndexPrompts = false disables prompt matching while keeping summary/title matches.
	off := false
	s.IndexPrompts = &off
	noPrompt, err := s.Search(ctx, SearchOptions{Query: "midnight"})
	if err != nil || len(noPrompt.Results) != 0 {
		t.Fatalf("IndexPrompts=false still matched prompt: %+v, %v", noPrompt.Results, err)
	}
	stillSummary, err := s.Search(ctx, SearchOptions{Query: "flaky"})
	if err != nil || len(stillSummary.Results) != 1 {
		t.Fatalf("IndexPrompts=false broke summary search: %+v, %v", stillSummary.Results, err)
	}
}
