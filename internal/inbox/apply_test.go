package inbox

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/task"
)

func TestApplySplitsAndMixesActionsInOneBatch(t *testing.T) {
	isolateGit(t)
	d := newDevice(t, "laptop-7f3a")
	ctx := context.Background()
	d.append(t,
		seen(t, "s1", "feat/export", "", t0), usage(t, "s1", 1),
		seen(t, "s2", "feat/export", "", t0.Add(time.Hour)), usage(t, "s2", 2),
		seen(t, "s3", "feat/export", "", t0.Add(2*time.Hour)),
	)
	tk, err := task.New(d.store, d.index).Create(ctx, "Invoice export")
	if err != nil {
		t.Fatal(err)
	}
	in := d.list(t)
	if len(in.Proposals) != 1 || len(in.Proposals[0].Threads) != 3 {
		t.Fatalf("proposals = %+v", in.Proposals)
	}
	id := in.Proposals[0].ID
	ref := func(s string) task.ThreadRef { return task.ThreadRef{Harness: "claude", Session: s} }
	before := d.events(t)

	// A thread in two decisions, or one the proposal does not hold,
	// refuses the whole batch.
	refused := [][]Decision{
		{{Proposal: id, Threads: []task.ThreadRef{ref("s1")}, Action: ActionDismiss},
			{Proposal: id, Action: ActionAccept}},
		{{Proposal: id, Threads: []task.ThreadRef{ref("nope")}, Action: ActionDismiss}},
		{{Proposal: id, Action: "maybe"}},
		{{Proposal: "pdeadbeef", Action: ActionDismiss}},
	}
	for i, ds := range refused {
		if _, err := d.inbox.Apply(ctx, ds); err == nil {
			t.Errorf("batch %d was applied", i)
		}
	}
	if _, err := d.inbox.Apply(ctx, nil); err == nil {
		t.Error("an empty batch was applied")
	}
	if n := d.events(t); n != before {
		t.Fatalf("refused batches wrote events: %d -> %d", before, n)
	}

	res, err := d.inbox.Apply(ctx, []Decision{
		{Proposal: id, Threads: []task.ThreadRef{ref("s1")}, Action: ActionAccept, To: Target{Task: tk.ShortID}},
		{Proposal: id, Threads: []task.ThreadRef{ref("s2")}, Action: ActionAccept, To: Target{Title: "  CSV   export "}},
		{Proposal: id, Threads: []task.ThreadRef{ref("s3")}, Action: ActionDismiss},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Accepted) != 2 || len(res.Dismissed) != 1 {
		t.Fatalf("applied = %+v", res)
	}
	if a := res.Accepted[0]; a.Task.ID != tk.ID || a.Created || a.Proposal != id || len(a.Threads) != 1 {
		t.Errorf("to the existing task = %+v", a)
	}
	if a := res.Accepted[1]; !a.Created || a.Task.Title != "CSV export" || a.Threads[0].Session != "s2" {
		t.Errorf("to a new task = %+v", a)
	}
	if dm := res.Dismissed[0]; dm.Threads[0].Session != "s3" {
		t.Errorf("dismissed = %+v", dm)
	}
	// One batch: 1 task.created, 2 segments, 1 dismissal.
	if n := d.events(t); n != before+4 {
		t.Errorf("events %d -> %d, want +4", before, n)
	}
	costs, err := task.New(d.store, d.index).Costs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c := costs[tk.ID].CostUSD; c == nil || *c != 1 {
		t.Errorf("existing task cost = %v", c)
	}
	if c := costs[res.Accepted[1].Task.ID].CostUSD; c == nil || *c != 2 {
		t.Errorf("new task cost = %v", c)
	}
	if in := d.list(t); len(in.Proposals) != 0 {
		t.Errorf("inbox after apply = %+v", in.Proposals)
	}
}

func TestApplySharesANewTaskByTitleAndRefusesStaleIDs(t *testing.T) {
	isolateGit(t)
	d := newDevice(t, "laptop-7f3a")
	ctx := context.Background()
	d.append(t,
		seen(t, "a1", "feat/alpha", "", t0),
		seen(t, "b1", "feat/beta", "", t0.Add(30*time.Hour)),
	)
	in := d.list(t)
	if len(in.Proposals) != 2 {
		t.Fatalf("proposals = %+v", in.Proposals)
	}
	ds := []Decision{
		{Proposal: in.Proposals[0].ID, Action: ActionAccept, To: Target{Title: "Both"}},
		{Proposal: in.Proposals[1].ID, Action: ActionAccept, To: Target{Title: "Both"}},
	}
	// A new thread joins one group: the batch is refused as a whole.
	d.append(t, seen(t, "a2", "feat/alpha", "", t0.Add(time.Hour)))
	before := d.events(t)
	if _, err := d.inbox.Apply(ctx, ds); !errors.Is(err, ErrUnknownProposal) || !strings.Contains(err.Error(), "run skein inbox again") {
		t.Fatalf("stale batch = %v", err)
	}
	if n := d.events(t); n != before {
		t.Fatalf("stale batch wrote events: %d -> %d", before, n)
	}

	in = d.list(t)
	ds = []Decision{
		{Proposal: in.Proposals[0].ID, Action: ActionAccept, To: Target{Title: "Both"}},
		{Proposal: in.Proposals[1].ID, Action: ActionAccept, To: Target{Title: "Both"}},
	}
	res, err := d.inbox.Apply(ctx, ds)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Accepted) != 2 || res.Accepted[0].Task.ID != res.Accepted[1].Task.ID ||
		!res.Accepted[0].Created || res.Accepted[1].Created {
		t.Fatalf("shared title = %+v", res.Accepted)
	}
}

func TestTasksListsOpenTasksFirst(t *testing.T) {
	isolateGit(t)
	d := newDevice(t, "laptop-7f3a")
	ctx := context.Background()
	ts := task.New(d.store, d.index)
	old, err := ts.Create(ctx, "Old")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ts.Create(ctx, "Newer"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ts.Close(ctx, old.ShortID); err != nil {
		t.Fatal(err)
	}
	got, err := d.inbox.Tasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Title != "Newer" || got[0].Closed || got[1].Title != "Old" || !got[1].Closed || got[1].ShortID == "" {
		t.Fatalf("tasks = %+v", got)
	}
}
