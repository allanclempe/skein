package index

import (
	"context"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/allanclempe/skein/internal/event"
)

func TestDeriveTaskState(t *testing.T) {
	const (
		t1 = "1764324000100.00000.laptop"
		t2 = "1764324000200.00000.laptop"
		t3 = "1764324000300.00000.laptop"
	)
	pr := func(status, at string) PRState { return PRState{Status: status, HLC: at} }
	tests := []struct {
		name string
		in   StateInput
		want TaskState
	}{
		{"no pull request", StateInput{}, StateActive},
		{"no pull request, worked on", StateInput{SegmentHLC: t3}, StateActive},
		{"never refreshed", StateInput{PRs: []PRState{pr("", "")}}, StateActive},
		{"draft", StateInput{PRs: []PRState{pr(PRDraft, t1)}}, StateActive},
		{"open", StateInput{PRs: []PRState{pr(event.PROpen, t1)}}, StateInReview},
		{"open, worked on since", StateInput{PRs: []PRState{pr(event.PROpen, t1)}, SegmentHLC: t3}, StateInReview},
		{"closed unmerged", StateInput{PRs: []PRState{pr(event.PRClosed, t1)}}, StateActive},
		{"merged", StateInput{PRs: []PRState{pr(event.PRMerged, t2)}}, StateDone},
		{"merged after the last segment", StateInput{PRs: []PRState{pr(event.PRMerged, t2)}, SegmentHLC: t1}, StateDone},
		{"merged, then a new segment", StateInput{PRs: []PRState{pr(event.PRMerged, t2)}, SegmentHLC: t3}, StateActive},
		{"merged, then reopened", StateInput{PRs: []PRState{pr(event.PRMerged, t2)}, ReopenedHLC: t3}, StateActive},
		{"reopened, then merged", StateInput{PRs: []PRState{pr(event.PRMerged, t2)}, ReopenedHLC: t1}, StateDone},
		{"merged and closed unmerged", StateInput{PRs: []PRState{pr(event.PRClosed, t1), pr(event.PRMerged, t2)}}, StateDone},
		{"merged and open", StateInput{PRs: []PRState{pr(event.PRMerged, t1), pr(event.PROpen, t2)}}, StateInReview},
		{"merged and draft", StateInput{PRs: []PRState{pr(event.PRMerged, t1), pr(PRDraft, t2)}}, StateActive},
		{"open and draft", StateInput{PRs: []PRState{pr(PRDraft, t1), pr(event.PROpen, t2)}}, StateInReview},
		{"merged and never refreshed", StateInput{PRs: []PRState{pr(event.PRMerged, t1), pr("", "")}}, StateDone},
		{"two merged, segment between them", StateInput{PRs: []PRState{pr(event.PRMerged, t1), pr(event.PRMerged, t3)}, SegmentHLC: t2}, StateDone},
		{"closed by hand", StateInput{Closed: true}, StateDone},
		{"closed by hand with an open pull request", StateInput{Closed: true, PRs: []PRState{pr(event.PROpen, t1)}}, StateDone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DeriveTaskState(tt.in); got != tt.want {
				t.Errorf("DeriveTaskState(%+v) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestPRStatus(t *testing.T) {
	for _, tt := range []struct {
		state string
		draft bool
		want  string
	}{
		{"", false, ""},
		{event.PROpen, false, "open"},
		{event.PROpen, true, "draft"},
		{event.PRMerged, false, "merged"},
		{event.PRClosed, false, "closed"},
	} {
		if got := PRStatus(tt.state, tt.draft); got != tt.want {
			t.Errorf("PRStatus(%q, %v) = %q, want %q", tt.state, tt.draft, got, tt.want)
		}
	}
}

// TestTaskStateConverges folds pull request refreshes, segments and
// lifecycle events from several devices in random orders and batches: every
// order gives the same pull request status and task state.
func TestTaskStateConverges(t *testing.T) {
	const gh = "github.com/acme/portal"
	c := &corpus{t: t}
	refresh := func(device string, ms int64, task string, n int, state string, draft bool) {
		c.add(device, ms, event.PRRefreshed, task, event.PRRefreshedData{Provider: "github", Repo: gh, Number: n, State: state, Draft: draft})
	}

	// Task A: draft, then ready, then merged, reported out of order by
	// three devices; a retroactive attach after the merge does not reopen
	// it. Done.
	c.add(laptop, 100, event.TaskCreated, taskA, event.TaskCreatedData{Title: "A"})
	c.add(laptop, 110, event.PRLinked, taskA, event.PRLinkedData{Provider: "github", Repo: gh, Number: 1})
	c.add(laptop, 120, event.SegmentStarted, taskA, event.SegmentStartedData{Harness: "claude", Session: "a1"})
	refresh(phone, 200, taskA, 1, event.PROpen, true)
	refresh(desktop, 300, taskA, 1, event.PROpen, false)
	refresh(laptop, 400, taskA, 1, event.PRMerged, false)
	c.add(desktop, 500, event.SegmentStarted, taskA, event.SegmentStartedData{Harness: "claude", Session: "a2", Retroactive: true})

	// Task B: first pull request merged, then a new segment (a stacked pull
	// request), whose own pull request is open. In review.
	c.add(desktop, 100, event.TaskCreated, taskB, event.TaskCreatedData{Title: "B"})
	c.add(desktop, 110, event.PRLinked, taskB, event.PRLinkedData{Provider: "github", Repo: gh, Number: 2})
	refresh(phone, 300, taskB, 2, event.PRMerged, false)
	c.add(laptop, 400, event.SegmentStarted, taskB, event.SegmentStartedData{Harness: "claude", Session: "b1"})
	c.add(laptop, 410, event.PRLinked, taskB, event.PRLinkedData{Provider: "github", Repo: gh, Number: 3})
	refresh(desktop, 450, taskB, 3, event.PROpen, true)
	refresh(phone, 460, taskB, 3, event.PROpen, false)

	// Task C: merged, then work started again on another device. Active.
	c.add(phone, 100, event.TaskCreated, taskC, event.TaskCreatedData{Title: "C"})
	c.add(phone, 110, event.PRLinked, taskC, event.PRLinkedData{Provider: "github", Repo: gh, Number: 4})
	refresh(laptop, 300, taskC, 4, event.PRMerged, false)
	refresh(desktop, 250, taskC, 4, event.PROpen, false)
	c.add(desktop, 350, event.SegmentStarted, taskC, event.SegmentStartedData{Harness: "codex", Session: "c1"})

	want := map[string]TaskState{taskA: StateDone, taskB: StateInReview, taskC: StateActive}
	wantPR := map[int]string{1: "merged", 2: "merged", 3: "open", 4: "merged"}

	rng := rand.New(rand.NewPCG(16, 3))
	for i := range 24 {
		perm := slices.Clone(c.events)
		rng.Shuffle(len(perm), func(a, b int) { perm[a], perm[b] = perm[b], perm[a] })
		ix := openTemp(t)
		for len(perm) > 0 {
			n := 1 + rng.IntN(min(len(perm), 5))
			applyEvents(t, ix, perm[:n])
			perm = perm[n:]
		}
		ctx := context.Background()
		for id, w := range want {
			got, err := ix.TaskState(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if got != w {
				t.Errorf("permutation %d: task %s is %q, want %q", i, id[len(id)-1:], got, w)
			}
			prs, err := ix.PRLinks(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range prs {
				if p.Status() != wantPR[p.Number] {
					t.Errorf("permutation %d: #%d is %q, want %q", i, p.Number, p.Status(), wantPR[p.Number])
				}
			}
		}
	}
}

func TestTaskStateExplicitRetroactiveSegmentReopensMergedTask(t *testing.T) {
	const gh = "github.com/acme/portal"
	c := &corpus{t: t}

	// Task A: merged PR, then a retroactive triage attach -> stays done.
	c.add(laptop, 100, event.TaskCreated, taskA, event.TaskCreatedData{Title: "A"})
	c.add(laptop, 110, event.PRLinked, taskA, event.PRLinkedData{Provider: "github", Repo: gh, Number: 1})
	c.add(laptop, 200, event.PRRefreshed, taskA, event.PRRefreshedData{Provider: "github", Repo: gh, Number: 1, State: event.PRMerged})
	c.add(laptop, 300, event.SegmentStarted, taskA, event.SegmentStartedData{Harness: "claude", Session: "s-triage", Retroactive: true, Via: event.ViaTriage})

	// Task B: merged PR, then an explicit retroactive first segment (ADR 0036) -> active.
	c.add(laptop, 100, event.TaskCreated, taskB, event.TaskCreatedData{Title: "B"})
	c.add(laptop, 110, event.PRLinked, taskB, event.PRLinkedData{Provider: "github", Repo: gh, Number: 2})
	c.add(laptop, 200, event.PRRefreshed, taskB, event.PRRefreshedData{Provider: "github", Repo: gh, Number: 2, State: event.PRMerged})
	c.add(laptop, 300, event.SegmentStarted, taskB, event.SegmentStartedData{Harness: "claude", Session: "s-explicit", Retroactive: true, Via: event.ViaExplicit})

	ix := openTemp(t)
	applyEvents(t, ix, c.events)
	ctx := context.Background()

	if got, err := ix.TaskState(ctx, taskA); err != nil || got != StateDone {
		t.Errorf("task A (retroactive triage after merge) = %q, %v; want %q", got, err, StateDone)
	}
	if got, err := ix.TaskState(ctx, taskB); err != nil || got != StateActive {
		t.Errorf("task B (retroactive explicit after merge) = %q, %v; want %q", got, err, StateActive)
	}
}
