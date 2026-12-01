package index

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
)

const (
	laptop  = "laptop-7f3a"
	desktop = "desktop-1b2c"
	phone   = "phone-9d0e"
)

// corpus builds events from several devices with explicit clocks.
type corpus struct {
	t      *testing.T
	events []event.Event
	seq    uint64
}

// add appends an event written by device at wall time ms (counter c) and
// returns it.
func (c *corpus) add(device string, ms int64, typ event.Type, task string, data any) event.Event {
	c.t.Helper()
	c.seq++
	id := ulid.ULID{}
	if err := id.SetTime(uint64(1764324000000 + ms)); err != nil {
		c.t.Fatal(err)
	}
	copy(id[10:], fmt.Appendf(nil, "%06d", c.seq))
	e := event.Event{
		V:      event.Version,
		ID:     id.String(),
		HLC:    hlc.Timestamp{WallMs: 1764324000000 + ms, Device: device}.String(),
		Device: device,
		Type:   typ,
		Task:   task,
	}
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			c.t.Fatal(err)
		}
		e.Data = raw
	}
	if err := e.ValidateWrite(); err != nil {
		c.t.Fatal(err)
	}
	c.events = append(c.events, e)
	return e
}

func harnessOf(session string) string {
	if session == "s2" {
		return event.HarnessCodex
	}
	return event.HarnessClaude
}

func cost(v float64) *float64 { return &v }

var started = time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

const (
	taskA = "01JDW8H2C5E9QK7M3T1V6R4XNA"
	taskB = "01JDW8H2C5E9QK7M3T1V6R4XNB"
	taskC = "01JDW8H2C5E9QK7M3T1V6R4XNC"
)

// multiDeviceCorpus covers every fold rule with concurrent writes from
// three devices: renames, close and reopen, unlink before link, duplicate
// links, retroactive segments, cumulative usage, summaries and dismissals.
func multiDeviceCorpus(t *testing.T) []event.Event {
	c := &corpus{t: t}
	gh := "github.com/allanclempe/skein"

	// Task A: created, then renamed concurrently; the latest rename wins.
	c.add(laptop, 100, event.TaskCreated, taskA, event.TaskCreatedData{Title: "Draft"})
	c.add(phone, 300, event.TaskRenamed, taskA, event.TaskRenamedData{Title: "Middle"})
	c.add(desktop, 500, event.TaskRenamed, taskA, event.TaskRenamedData{Title: "Final"})
	// Closed, then reopened later on another device: open.
	c.add(laptop, 600, event.TaskClosed, taskA, nil)
	c.add(phone, 700, event.TaskReopened, taskA, nil)

	// Task B: reopened before it was closed: closed.
	c.add(desktop, 110, event.TaskCreated, taskB, event.TaskCreatedData{Title: "Second"})
	c.add(phone, 400, event.TaskReopened, taskB, nil)
	c.add(laptop, 800, event.TaskClosed, taskB, nil)

	// Task C exists only through a rename (its creation not synced yet).
	c.add(phone, 900, event.TaskRenamed, taskC, event.TaskRenamedData{Title: "Orphan"})

	// Tickets: one linked then unlinked; one linked twice (duplicate), one
	// copy unlinked; one unlinked and linked again by a new link.
	gone := c.add(laptop, 120, event.TicketLinked, taskA, event.TicketLinkedData{Provider: "linear", Key: "BLA-1"})
	c.add(desktop, 650, event.TicketUnlinked, taskA, event.TicketUnlinkedData{Link: gone.ID})
	dup := c.add(laptop, 130, event.TicketLinked, taskA, event.TicketLinkedData{Provider: "linear", Key: "BLA-2", URL: "https://linear.app/x/BLA-2"})
	c.add(phone, 135, event.TicketLinked, taskA, event.TicketLinkedData{Provider: "linear", Key: "BLA-2"})
	c.add(desktop, 140, event.TicketUnlinked, taskA, event.TicketUnlinkedData{Link: dup.ID})
	relinked := c.add(laptop, 150, event.TicketLinked, taskB, event.TicketLinkedData{Provider: "jira", Key: "OPS-12"})
	c.add(phone, 160, event.TicketUnlinked, taskB, event.TicketUnlinkedData{Link: relinked.ID})
	c.add(desktop, 170, event.TicketLinked, taskB, event.TicketLinkedData{Provider: "jira", Key: "OPS-12"})
	// Refreshes: per-field last writer wins; status-only refresh keeps the title.
	c.add(laptop, 300, event.TicketRefreshed, taskA, event.TicketRefreshedData{Provider: "linear", Key: "BLA-2", Title: "Old", Status: "todo"})
	c.add(desktop, 600, event.TicketRefreshed, taskA, event.TicketRefreshedData{Provider: "linear", Key: "BLA-2", Title: "New"})
	c.add(phone, 700, event.TicketRefreshed, taskA, event.TicketRefreshedData{Provider: "linear", Key: "BLA-2", Status: "done"})
	c.add(laptop, 650, event.TicketRefreshed, taskA, event.TicketRefreshedData{Provider: "linear", Key: "BLA-2", Status: "in progress"})

	// Pull requests.
	pr := c.add(laptop, 200, event.PRLinked, taskA, event.PRLinkedData{Provider: "github", Repo: gh, Number: 7})
	c.add(desktop, 210, event.PRLinked, taskA, event.PRLinkedData{Provider: "github", Repo: gh, Number: 8, URL: "https://github.com/allanclempe/skein/pull/8"})
	c.add(phone, 220, event.PRUnlinked, taskA, event.PRUnlinkedData{Link: pr.ID})
	// Refreshes: state and draft are one field; a refresh without a title
	// keeps the latest title.
	c.add(laptop, 300, event.PRRefreshed, taskA, event.PRRefreshedData{Provider: "github", Repo: gh, Number: 8, State: "open", Draft: true, Title: "WIP"})
	c.add(desktop, 500, event.PRRefreshed, taskA, event.PRRefreshedData{Provider: "github", Repo: gh, Number: 8, State: "merged"})
	c.add(phone, 400, event.PRRefreshed, taskA, event.PRRefreshedData{Provider: "github", Repo: gh, Number: 8, State: "closed", Title: "Ready"})

	// Commits: the same sha linked twice, one copy unlinked: still linked.
	sha := strings.Repeat("ab", 20)
	cm := c.add(laptop, 230, event.CommitLinked, taskA, event.CommitLinkedData{Repo: gh, SHA: sha})
	c.add(desktop, 231, event.CommitLinked, taskA, event.CommitLinkedData{Repo: gh, SHA: sha})
	c.add(phone, 232, event.CommitUnlinked, taskA, event.CommitUnlinkedData{Link: cm.ID})
	other := c.add(laptop, 240, event.CommitLinked, taskB, event.CommitLinkedData{Repo: gh, SHA: strings.Repeat("cd", 20)})
	c.add(laptop, 241, event.CommitUnlinked, taskB, event.CommitUnlinkedData{Link: other.ID})

	// Thread s1: seen on two devices; the later fact wins.
	c.add(laptop, 100, event.ThreadSeen, "", event.ThreadSeenData{Harness: "claude", Session: "s1", Cwd: "/work/skein", StartedAt: started, Branch: "main"})
	c.add(desktop, 400, event.ThreadSeen, "", event.ThreadSeenData{Harness: "claude", Session: "s1", Cwd: "/work/skein", StartedAt: started, Branch: "ske-3", Repo: gh, Worktree: "/work/skein", Path: "/home/me/.claude/s1.jsonl"})
	// Dismissed, dismissed again, restored last: not dismissed.
	c.add(laptop, 300, event.ThreadDismissed, "", event.ThreadDismissedData{Harness: "claude", Session: "s1"})
	c.add(phone, 600, event.ThreadRestored, "", event.ThreadRestoredData{Harness: "claude", Session: "s1"})
	c.add(desktop, 500, event.ThreadDismissed, "", event.ThreadDismissedData{Harness: "claude", Session: "s1"})
	// Thread s2: dismissed before it was ever seen.
	c.add(phone, 150, event.ThreadDismissed, "", event.ThreadDismissedData{Harness: "codex", Session: "s2"})
	c.add(laptop, 160, event.ThreadSeen, "", event.ThreadSeenData{Harness: "codex", Session: "s2", Cwd: "/tmp", StartedAt: started.Add(time.Hour)})

	// Segments of s1: a plain one, then two retroactive ones; the latest
	// retroactive one (task B) adopts the unattached usage.
	seg1 := c.add(laptop, 200, event.SegmentStarted, taskA, event.SegmentStartedData{Harness: "claude", Session: "s1"})
	c.add(desktop, 450, event.SegmentStarted, taskA, event.SegmentStartedData{Harness: "claude", Session: "s1", Retroactive: true})
	seg3 := c.add(phone, 550, event.SegmentStarted, taskB, event.SegmentStartedData{Harness: "claude", Session: "s1", Retroactive: true})
	// Thread s2 has a plain segment only: its unattached usage stays unattached.
	c.add(laptop, 170, event.SegmentStarted, taskC, event.SegmentStartedData{Harness: "codex", Session: "s2"})

	// Usage: cumulative reports; the latest per key wins.
	usage := func(device string, ms int64, session, segment, model string, n int64, c1h int64, usd *float64) {
		c.add(device, ms, event.UsageReported, "", event.UsageReportedData{
			Harness: harnessOf(session), Session: session, Segment: segment, Model: model,
			Input: n, Output: n / 2, CacheRead: n * 3, CacheWrite: n, CacheWrite1h: c1h, RuntimeMs: n * 10, CostUSD: usd,
		})
	}
	usage(laptop, 110, "s1", "", "opus", 100, 0, nil)
	usage(laptop, 190, "s1", "", "opus", 300, 50, cost(0.5))
	usage(laptop, 150, "s1", "", "sonnet", 40, 0, nil)
	usage(laptop, 250, "s1", seg1.ID, "opus", 200, 0, cost(1.25))
	usage(laptop, 350, "s1", seg1.ID, "opus", 500, 100, cost(2.5))
	usage(phone, 600, "s1", seg3.ID, "opus", 70, 0, nil)
	usage(laptop, 180, "codex", "", "gpt", 10, 0, nil) // session "codex" has no thread facts
	usage(laptop, 190, "s2", "", "gpt", 60, 0, nil)

	// Summaries: last writer wins.
	c.add(laptop, 200, event.SummaryWritten, "", event.SummaryWrittenData{Harness: "claude", Session: "s1", Text: "first", Source: "auto"})
	c.add(desktop, 700, event.SummaryWritten, "", event.SummaryWrittenData{Harness: "claude", Session: "s1", Text: "second", Source: "user"})
	c.add(phone, 650, event.SummaryWritten, "", event.SummaryWrittenData{Harness: "claude", Session: "s1", Text: "stale"})
	return c.events
}

func openTemp(t *testing.T) *Index {
	t.Helper()
	ix, err := Open(context.Background(), filepath.Join(t.TempDir(), FileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	return ix
}

// applyEvents folds events in one transaction, as one Sync does.
func applyEvents(t *testing.T, ix *Index, events []event.Event) {
	t.Helper()
	err := ix.inTx(context.Background(), func(tx *sql.Tx) error {
		rejected, err := fold(context.Background(), tx, events, false)
		if len(rejected) > 0 {
			t.Errorf("rejected: %v", rejected)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// dump renders every table, view and virtual table, rows sorted, for
// comparison. FTS5 shadow tables are left out: their layout depends on the
// order rows were written in, while the virtual table's rows do not.
func dump(t *testing.T, ix *Index) string {
	t.Helper()
	ctx := context.Background()
	rows, err := ix.db.QueryContext(ctx, `SELECT name FROM pragma_table_list
		WHERE schema = 'main' AND type IN ('table', 'view', 'virtual') AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		names = append(names, n)
	}
	rows.Close()
	var b strings.Builder
	for _, name := range names {
		r, err := ix.db.QueryContext(ctx, fmt.Sprintf("SELECT * FROM %q", name))
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := r.Columns()
		var lines []string
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := r.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, fmt.Sprintf("%v", vals))
		}
		r.Close()
		slices.Sort(lines)
		fmt.Fprintf(&b, "== %s %v\n%s\n", name, cols, strings.Join(lines, "\n"))
	}
	return b.String()
}

func TestFoldIsOrderIndependent(t *testing.T) {
	events := multiDeviceCorpus(t)

	// The reference: one batch in HLC order.
	sorted := slices.Clone(events)
	slices.SortFunc(sorted, func(a, b event.Event) int { return strings.Compare(a.HLC, b.HLC) })
	ref := openTemp(t)
	applyEvents(t, ref, sorted)
	want := dump(t, ref)
	checkCorpusState(t, ref)

	rng := rand.New(rand.NewPCG(3, 19))
	const permutations = 24
	for i := range permutations {
		perm := slices.Clone(events)
		rng.Shuffle(len(perm), func(a, b int) { perm[a], perm[b] = perm[b], perm[a] })
		// Arrive in random batches, as successive syncs would, some
		// delivered twice.
		ix := openTemp(t)
		for len(perm) > 0 {
			n := 1 + rng.IntN(min(len(perm), 12))
			applyEvents(t, ix, perm[:n])
			if rng.IntN(4) == 0 {
				applyEvents(t, ix, perm[:n])
			}
			perm = perm[n:]
		}
		if got := dump(t, ix); got != want {
			t.Fatalf("permutation %d folds differently:\n%s\nwant:\n%s", i, got, want)
		}
	}
}

// checkCorpusState checks the folded corpus through the queries.
func checkCorpusState(t *testing.T, ix *Index) {
	t.Helper()
	ctx := context.Background()

	tasks, err := ix.Tasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprint(tasks)
	want := fmt.Sprint([]Task{
		{ID: taskA, Title: "Final", CreatedHLC: "1764324000100.00000." + laptop},
		{ID: taskB, Title: "Second", Closed: true, CreatedHLC: "1764324000110.00000." + desktop},
		{ID: taskC, Title: "Orphan"},
	})
	if got != want {
		t.Errorf("tasks = %s, want %s", got, want)
	}

	tickets, err := ix.TicketLinks(ctx, taskA)
	if err != nil {
		t.Fatal(err)
	}
	if len(tickets) != 1 || tickets[0].Key != "BLA-2" || tickets[0].Title != "New" || tickets[0].Status != "done" || tickets[0].URL != "" {
		t.Errorf("task A tickets = %+v, want the phone's BLA-2 link, title New, status done", tickets)
	}
	tickets, err = ix.TicketLinks(ctx, taskB)
	if err != nil {
		t.Fatal(err)
	}
	if len(tickets) != 1 || tickets[0].Key != "OPS-12" {
		t.Errorf("task B tickets = %+v, want OPS-12 relinked", tickets)
	}

	prs, err := ix.PRLinks(ctx, taskA)
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 1 || prs[0].Number != 8 || prs[0].State != "merged" || prs[0].Draft || prs[0].Title != "Ready" || prs[0].Status() != "merged" {
		t.Errorf("task A prs = %+v, want #8 merged, titled Ready", prs)
	}

	// Task A's PR merged at 500, but it was reopened at 700: active. Task B
	// is closed: done.
	states, err := ix.TaskStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]TaskState{taskA: StateActive, taskB: StateDone, taskC: StateActive}; !maps.Equal(states, want) {
		t.Errorf("task states = %v, want %v", states, want)
	}

	commits, err := ix.CommitLinks(ctx, taskA)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 1 || commits[0].SHA != strings.Repeat("ab", 20) {
		t.Errorf("task A commits = %+v, want the duplicate link kept", commits)
	}
	if commits, _ := ix.CommitLinks(ctx, taskB); len(commits) != 0 {
		t.Errorf("task B commits = %+v, want none", commits)
	}

	s1, ok, err := ix.Thread(ctx, "claude", "s1")
	if err != nil || !ok {
		t.Fatalf("thread s1: %v %v", ok, err)
	}
	if s1.Branch != "ske-3" || s1.Device != desktop || s1.Dismissed || s1.Task != taskB || !s1.StartedAt.Equal(started) {
		t.Errorf("thread s1 = %+v", s1)
	}
	visible, err := ix.Threads(ctx, ThreadFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(visible) != 1 || visible[0].Session != "s1" {
		t.Errorf("visible threads = %+v, want s1 only", visible)
	}
	all, err := ix.Threads(ctx, ThreadFilter{Dismissed: true, Cwd: "/tmp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].Session != "s2" || !all[0].Dismissed || all[0].Task != taskC {
		t.Errorf("dismissed threads in /tmp = %+v, want s2", all)
	}
	if byBranch, _ := ix.Threads(ctx, ThreadFilter{Branch: "ske-3"}); len(byBranch) != 1 {
		t.Errorf("threads on ske-3 = %+v, want s1", byBranch)
	}

	// Task A: segment 1 only (opus 500). Task B: adopted unattached usage
	// (opus 300, sonnet 40) plus its own segment (opus 70).
	usageA, err := ix.TaskUsage(ctx, taskA)
	if err != nil {
		t.Fatal(err)
	}
	if len(usageA) != 1 || usageA[0].Input != 500 || usageA[0].CacheWrite1h != 100 || *usageA[0].CostUSD != 2.5 || usageA[0].CostPartial {
		t.Errorf("task A usage = %+v", usageA)
	}
	usageB, err := ix.TaskUsage(ctx, taskB)
	if err != nil {
		t.Fatal(err)
	}
	if len(usageB) != 2 || usageB[0].Model != "opus" || usageB[0].Input != 370 || usageB[0].RuntimeMs != 3700 ||
		*usageB[0].CostUSD != 0.5 || !usageB[0].CostPartial || usageB[1].Model != "sonnet" || usageB[1].Input != 40 || usageB[1].CostUSD != nil {
		t.Errorf("task B usage = %+v", usageB)
	}
	if usageC, _ := ix.TaskUsage(ctx, taskC); len(usageC) != 0 {
		t.Errorf("task C usage = %+v, want none: its segment is not retroactive", usageC)
	}

	// Usage rows split a model's usage by whether its cost was reported,
	// so each part can be priced on its own.
	rowsB, err := ix.UsageRows(ctx, UsageFilter{Task: taskB})
	if err != nil {
		t.Fatal(err)
	}
	if len(rowsB) != 3 || rowsB[0].Model != "opus" || rowsB[0].Input != 300 || *rowsB[0].CostUSD != 0.5 ||
		rowsB[1].Model != "opus" || rowsB[1].Input != 70 || rowsB[1].CostUSD != nil ||
		rowsB[2].Model != "sonnet" || rowsB[2].Task != taskB || rowsB[2].Session != "s1" {
		t.Errorf("task B usage rows = %+v", rowsB)
	}
	allRows, err := ix.UsageRows(ctx, UsageFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(allRows) != 6 || allRows[0].Task != "" || allRows[0].Session != "codex" || allRows[1].Task != "" || allRows[1].Session != "s2" {
		t.Errorf("all usage rows = %+v", allRows)
	}
	recent, err := ix.UsageRows(ctx, UsageFilter{SinceHLC: fmt.Sprintf("%013d", 1764324000000+300)})
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 2 || recent[0].Task != taskA || recent[0].Input != 500 || recent[1].Task != taskB || recent[1].Input != 70 {
		t.Errorf("usage rows since 300 = %+v", recent)
	}

	sum, ok, err := ix.Summary(ctx, "claude", "s1")
	if err != nil || !ok || sum.Text != "second" || sum.Source != "user" {
		t.Errorf("summary = %+v %v %v", sum, ok, err)
	}
	if _, ok, _ := ix.Summary(ctx, "codex", "s2"); ok {
		t.Error("s2 has a summary")
	}
}

func TestFoldRejectsUnfoldableEvents(t *testing.T) {
	ix := openTemp(t)
	c := &corpus{t: t}
	ok := c.add(laptop, 1, event.TaskCreated, taskA, event.TaskCreatedData{Title: "ok"})
	noTask := ok
	noTask.ID, noTask.Task = "01JDXQ5V9K2M8T3R7N4P6W1ZBC", ""
	badData := ok
	badData.ID, badData.Data = "01JDXQ5V9K2M8T3R7N4P6W1ZBD", []byte(`{"title": 5}`)
	var rejected []error
	err := ix.inTx(context.Background(), func(tx *sql.Tx) error {
		var err error
		rejected, err = fold(context.Background(), tx, []event.Event{noTask, ok, badData}, false)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rejected) != 2 {
		t.Fatalf("rejected = %v, want 2", rejected)
	}
	if task, found, _ := ix.Task(context.Background(), taskA); !found || task.Title != "ok" {
		t.Errorf("task = %+v, want the valid event folded", task)
	}
}
