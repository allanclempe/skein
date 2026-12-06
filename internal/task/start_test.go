package task

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/event"
)

func TestStartConcurrentReusesOneTask(t *testing.T) {
	_, home := newService(t)
	ctx := context.Background()
	tk := &TicketRef{Provider: "linear", Key: "BLA-1"}
	var (
		wg      sync.WaitGroup
		results = make([]StartResult, 4)
		errs    = make([]error, 4)
	)
	for i := range results {
		s := open(t, home) // as separate processes would
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = s.Start(ctx, StartOptions{Title: "one", Ticket: tk})
		}()
	}
	wg.Wait()
	created := 0
	for i, r := range results {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if r.ID != results[0].ID {
			t.Errorf("start %d got task %s, want %s", i, r.ID, results[0].ID)
		}
		if r.Created {
			created++
		}
	}
	if created != 1 {
		t.Errorf("%d starts created a task, want 1", created)
	}
}

func TestSwitchAndFind(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()
	a, err := s.CreateLinked(ctx, "a", Refs{Tickets: []TicketRef{{Provider: "linear", Key: "BLA-2"}}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Create(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	th := ThreadRef{Harness: "claude", Session: "s1"}
	if _, err := s.Switch(ctx, a.ID, th); !errors.Is(err, ErrUnknownThread) {
		t.Fatalf("switch of an unseen thread = %v", err)
	}
	if err := s.append(ctx, mustEvent(t, "", event.ThreadSeenData{Harness: "claude", Session: "s1", Cwd: "/w", StartedAt: time.Now().UTC().Truncate(time.Second)})); err != nil {
		t.Fatal(err)
	}
	res, err := s.Switch(ctx, "bla-2", th)
	if err != nil || !res.Switched || res.ID != a.ID || res.Previous != nil {
		t.Fatalf("switch = %+v, %v", res, err)
	}
	res, err = s.Switch(ctx, b.ShortID, th)
	if err != nil || !res.Switched || res.Previous == nil || res.Previous.ID != a.ID {
		t.Fatalf("switch to b = %+v, %v", res, err)
	}
	if cur, ok, err := s.SessionTask(ctx, th); err != nil || !ok || cur.ID != b.ID {
		t.Errorf("session task = %+v, %v, %v", cur, ok, err)
	}

	// A ticket linked only to closed tasks finds its only one, and is
	// ambiguous with two.
	if _, _, err := s.Close(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Find(ctx, "BLA-2"); err != nil || got.ID != a.ID {
		t.Errorf("find closed = %+v, %v", got, err)
	}
	if _, err := s.Switch(ctx, a.ID, th); !errors.Is(err, ErrClosed) {
		t.Errorf("switch to a closed task = %v", err)
	}
	c, err := s.CreateLinked(ctx, "c", Refs{Tickets: []TicketRef{{Provider: "linear", Key: "BLA-2"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Close(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	var amb *AmbiguousError
	if _, err := s.Find(ctx, "BLA-2"); !errors.As(err, &amb) || len(amb.Candidates) != 2 {
		t.Errorf("find with two closed tasks = %v", err)
	}
	if _, err := s.Find(ctx, "BLA-3"); !errors.Is(err, ErrNotFound) {
		t.Errorf("find unknown = %v", err)
	}
}

func mustEvent(t *testing.T, task string, p event.Payload) event.Event {
	t.Helper()
	e, err := newEvent(task, p)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func usdPtr(v float64) *float64 { return &v }

func TestStartRetroactiveFirstSegment(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()
	th := ThreadRef{Harness: "claude", Session: "s-pre"}
	if err := s.append(ctx,
		mustEvent(t, "", event.ThreadSeenData{Harness: th.Harness, Session: th.Session, Cwd: "/w", StartedAt: time.Now().UTC().Truncate(time.Second)}),
		mustEvent(t, "", event.UsageReportedData{
			Harness: th.Harness, Session: th.Session, Segment: "", Model: "claude-sonnet-4-5",
			Input: 1000, Output: 200, RuntimeMs: 5000, CostUSD: usdPtr(1.25),
		}),
	); err != nil {
		t.Fatal(err)
	}

	res, err := s.Start(ctx, StartOptions{Title: "First task", Thread: &th})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Created || !res.SegmentStarted {
		t.Fatalf("Start = %+v", res)
	}
	segs, err := s.index.ThreadSegments(ctx, th.Harness, th.Session)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 || segs[0].Task != res.ID || !segs[0].Retroactive || segs[0].Via != event.ViaExplicit {
		t.Fatalf("segments = %+v, want 1 retroactive explicit segment on %s", segs, res.ID)
	}

	detail, err := s.Show(ctx, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detail.Cost.Input != 1000 || detail.Cost.CostUSD == nil || *detail.Cost.CostUSD != 1.25 {
		t.Errorf("task cost = %+v, want input=1000 cost=$1.25", detail.Cost)
	}
	report, err := s.Cost(ctx, CostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Buckets.Untasked.Input != 0 || report.Buckets.AdHoc.Input != 0 {
		t.Errorf("expected no untasked/ad-hoc usage after retroactive start, got untasked=%+v adhoc=%+v", report.Buckets.Untasked, report.Buckets.AdHoc)
	}
}

func TestSwitchRetroactiveFirstSegmentAndNonRetroactiveSubsequent(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()
	a, err := s.Create(ctx, "task A")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Create(ctx, "task B")
	if err != nil {
		t.Fatal(err)
	}
	th := ThreadRef{Harness: "claude", Session: "s-sw"}
	if err := s.append(ctx,
		mustEvent(t, "", event.ThreadSeenData{Harness: th.Harness, Session: th.Session, Cwd: "/w", StartedAt: time.Now().UTC().Truncate(time.Second)}),
		mustEvent(t, "", event.UsageReportedData{
			Harness: th.Harness, Session: th.Session, Segment: "", Model: "claude-sonnet-4-5",
			Input: 500, Output: 100, RuntimeMs: 2000, CostUSD: usdPtr(0.75),
		}),
	); err != nil {
		t.Fatal(err)
	}

	// First switch from untasked: retroactive=true, via=explicit.
	res, err := s.Switch(ctx, a.ID, th)
	if err != nil || !res.Switched || res.Previous != nil {
		t.Fatalf("first Switch = %+v, %v", res, err)
	}
	segs, err := s.index.ThreadSegments(ctx, th.Harness, th.Session)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 || segs[0].Task != a.ID || !segs[0].Retroactive || segs[0].Via != event.ViaExplicit {
		t.Fatalf("after first switch segments = %+v", segs)
	}

	// Record usage on segment 0 (task A), then switch to task B.
	if err := s.append(ctx, mustEvent(t, "", event.UsageReportedData{
		Harness: th.Harness, Session: th.Session, Segment: segs[0].ID, Model: "claude-sonnet-4-5",
		Input: 800, Output: 150, RuntimeMs: 3000, CostUSD: usdPtr(1.00),
	})); err != nil {
		t.Fatal(err)
	}

	res, err = s.Switch(ctx, b.ID, th)
	if err != nil || !res.Switched || res.Previous == nil || res.Previous.ID != a.ID {
		t.Fatalf("second Switch = %+v, %v", res, err)
	}
	segs, err = s.index.ThreadSegments(ctx, th.Harness, th.Session)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 2 || segs[1].Task != b.ID || segs[1].Retroactive || segs[1].Via != event.ViaExplicit {
		t.Fatalf("after second switch segments = %+v, want seg[1] non-retroactive explicit on %s", segs, b.ID)
	}

	// Task A retains both pre-segment and segment-0 usage; task B has none yet.
	detailA, err := s.Show(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detailA.Cost.Input != 1300 || detailA.Cost.CostUSD == nil || *detailA.Cost.CostUSD != 1.75 {
		t.Errorf("task A cost = %+v, want input=1300 cost=$1.75", detailA.Cost)
	}
	detailB, err := s.Show(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detailB.Cost.Input != 0 || detailB.Cost.CostUSD != nil {
		t.Errorf("task B cost = %+v, want 0", detailB.Cost)
	}

	// Starting a third task while already on task B is also non-retroactive.
	c, err := s.Start(ctx, StartOptions{Title: "task C", Thread: &th})
	if err != nil || !c.SegmentStarted {
		t.Fatalf("Start while on task B = %+v, %v", c, err)
	}
	segs, err = s.index.ThreadSegments(ctx, th.Harness, th.Session)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 3 || segs[2].Task != c.ID || segs[2].Retroactive || segs[2].Via != event.ViaExplicit {
		t.Fatalf("after Start from task B segments = %+v", segs)
	}
}

func TestStartAndSwitchDetachedThreadNotRetroactive(t *testing.T) {
	t.Run("detached before any segment via Start", func(t *testing.T) {
		s, _ := newService(t)
		ctx := context.Background()
		th := ThreadRef{Harness: "claude", Session: "s-det-start"}
		if err := s.append(ctx,
			mustEvent(t, "", event.ThreadSeenData{Harness: th.Harness, Session: th.Session, Cwd: "/w", StartedAt: time.Now().UTC().Truncate(time.Second)}),
			mustEvent(t, "", event.UsageReportedData{
				Harness: th.Harness, Session: th.Session, Segment: "", Model: "claude-sonnet-4-5",
				Input: 400, Output: 50, RuntimeMs: 1000, CostUSD: usdPtr(0.50),
			}),
		); err != nil {
			t.Fatal(err)
		}
		det, err := s.DetachThread(ctx, th)
		if err != nil || !det.Detached {
			t.Fatalf("DetachThread = %+v, %v", det, err)
		}
		bounds, err := s.index.ThreadSegmentBoundaries(ctx, th.Harness, th.Session)
		if err != nil || len(bounds) != 1 {
			t.Fatalf("boundaries = %+v, %v", bounds, err)
		}
		if err := s.append(ctx, mustEvent(t, "", event.UsageReportedData{
			Harness: th.Harness, Session: th.Session, Segment: bounds[0].ID, Model: "claude-sonnet-4-5",
			Input: 600, Output: 80, RuntimeMs: 1500, CostUSD: usdPtr(0.60),
		})); err != nil {
			t.Fatal(err)
		}

		res, err := s.Start(ctx, StartOptions{Title: "After detach", Thread: &th})
		if err != nil || !res.SegmentStarted {
			t.Fatalf("Start after detach = %+v, %v", res, err)
		}
		segs, err := s.index.ThreadSegments(ctx, th.Harness, th.Session)
		if err != nil {
			t.Fatal(err)
		}
		if len(segs) != 1 || segs[0].Task != res.ID || segs[0].Retroactive || segs[0].Via != event.ViaExplicit {
			t.Fatalf("segments = %+v, want non-retroactive explicit segment", segs)
		}
		detail, err := s.Show(ctx, res.ID)
		if err != nil {
			t.Fatal(err)
		}
		if detail.Cost.Input != 0 || detail.Cost.CostUSD != nil {
			t.Errorf("task cost after detach = %+v, want 0 (detached usage must stay ad-hoc)", detail.Cost)
		}
	})

	t.Run("detached before any segment via Switch", func(t *testing.T) {
		s, _ := newService(t)
		ctx := context.Background()
		a, err := s.Create(ctx, "target task")
		if err != nil {
			t.Fatal(err)
		}
		th := ThreadRef{Harness: "codex", Session: "s-det-switch"}
		if err := s.append(ctx,
			mustEvent(t, "", event.ThreadSeenData{Harness: th.Harness, Session: th.Session, Cwd: "/w", StartedAt: time.Now().UTC().Truncate(time.Second)}),
			mustEvent(t, "", event.UsageReportedData{
				Harness: th.Harness, Session: th.Session, Segment: "", Model: "gpt-5",
				Input: 300, Output: 40, RuntimeMs: 800, CostUSD: usdPtr(0.30),
			}),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DetachThread(ctx, th); err != nil {
			t.Fatal(err)
		}
		res, err := s.Switch(ctx, a.ID, th)
		if err != nil || !res.Switched {
			t.Fatalf("Switch after detach = %+v, %v", res, err)
		}
		segs, err := s.index.ThreadSegments(ctx, th.Harness, th.Session)
		if err != nil {
			t.Fatal(err)
		}
		if len(segs) != 1 || segs[0].Retroactive || segs[0].Via != event.ViaExplicit {
			t.Fatalf("segments = %+v, want non-retroactive explicit segment", segs)
		}
		detail, err := s.Show(ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		if detail.Cost.Input != 0 || detail.Cost.CostUSD != nil {
			t.Errorf("task cost after detach+switch = %+v, want 0", detail.Cost)
		}
	})

	t.Run("detached from task A then switched to task B", func(t *testing.T) {
		s, _ := newService(t)
		ctx := context.Background()
		a, err := s.Create(ctx, "task A")
		if err != nil {
			t.Fatal(err)
		}
		b, err := s.Create(ctx, "task B")
		if err != nil {
			t.Fatal(err)
		}
		th := ThreadRef{Harness: "claude", Session: "s-det-ab"}
		if err := s.append(ctx,
			mustEvent(t, "", event.ThreadSeenData{Harness: th.Harness, Session: th.Session, Cwd: "/w", StartedAt: time.Now().UTC().Truncate(time.Second)}),
		); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Switch(ctx, a.ID, th); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DetachThread(ctx, th); err != nil {
			t.Fatal(err)
		}
		res, err := s.Switch(ctx, b.ID, th)
		if err != nil || !res.Switched || res.Previous != nil {
			t.Fatalf("Switch to B after detach = %+v, %v", res, err)
		}
		segs, err := s.index.ThreadSegments(ctx, th.Harness, th.Session)
		if err != nil {
			t.Fatal(err)
		}
		if len(segs) != 2 || segs[1].Task != b.ID || segs[1].Retroactive || segs[1].Via != event.ViaExplicit {
			t.Fatalf("segments = %+v, want seg[1] non-retroactive explicit on %s", segs, b.ID)
		}
	})
}

func TestSwitchPastNonRetroactiveSegmentDoesNotClaimOrphaned(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()
	a, err := s.Create(ctx, "task A")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Create(ctx, "task B")
	if err != nil {
		t.Fatal(err)
	}
	th := ThreadRef{Harness: "claude", Session: "s-legacy"}
	if err := s.append(ctx,
		mustEvent(t, "", event.ThreadSeenData{Harness: th.Harness, Session: th.Session, Cwd: "/w", StartedAt: time.Now().UTC().Truncate(time.Second)}),
		mustEvent(t, "", event.UsageReportedData{
			Harness: th.Harness, Session: th.Session, Segment: "", Model: "claude-sonnet-4-5",
			Input: 250, Output: 50, RuntimeMs: 1000, CostUSD: usdPtr(0.40),
		}),
		mustEvent(t, a.ID, event.SegmentStartedData{Harness: th.Harness, Session: th.Session, Retroactive: false, Via: event.ViaExplicit}),
	); err != nil {
		t.Fatal(err)
	}

	res, err := s.Switch(ctx, b.ID, th)
	if err != nil || !res.Switched {
		t.Fatalf("Switch = %+v, %v", res, err)
	}
	segs, err := s.index.ThreadSegments(ctx, th.Harness, th.Session)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 2 || segs[1].Retroactive {
		t.Fatalf("segments = %+v, want seg[1] non-retroactive", segs)
	}
	detailB, err := s.Show(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if detailB.Cost.Input != 0 || detailB.Cost.CostUSD != nil {
		t.Errorf("task B cost = %+v, want 0 (orphaned pre-segment usage must not be claimed)", detailB.Cost)
	}
}

func TestSwitchUntaskedThreadReopensMergedTaskState(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()
	a, err := s.Create(ctx, "merged task")
	if err != nil {
		t.Fatal(err)
	}
	th := ThreadRef{Harness: "claude", Session: "s-followup"}
	if err := s.append(ctx,
		mustEvent(t, a.ID, event.PRLinkedData{Provider: "github", Repo: "github.com/acme/app", Number: 42}),
		mustEvent(t, a.ID, event.PRRefreshedData{Provider: "github", Repo: "github.com/acme/app", Number: 42, State: event.PRMerged}),
		mustEvent(t, "", event.ThreadSeenData{Harness: th.Harness, Session: th.Session, Cwd: "/w", StartedAt: time.Now().UTC().Truncate(time.Second)}),
		mustEvent(t, "", event.UsageReportedData{
			Harness: th.Harness, Session: th.Session, Segment: "", Model: "claude-sonnet-4-5",
			Input: 300, Output: 50, RuntimeMs: 1000, CostUSD: usdPtr(0.35),
		}),
	); err != nil {
		t.Fatal(err)
	}

	before, err := s.Show(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if before.Status != "done" {
		t.Fatalf("status before switch = %q, want done", before.Status)
	}

	if res, err := s.Switch(ctx, a.ID, th); err != nil || !res.Switched {
		t.Fatalf("Switch = %+v, %v", res, err)
	}
	after, err := s.Show(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != "active" {
		t.Errorf("status after explicit retroactive switch = %q, want active", after.Status)
	}
	if after.Cost.Input != 300 || after.Cost.CostUSD == nil || *after.Cost.CostUSD != 0.35 {
		t.Errorf("cost after switch = %+v, want input=300 cost=$0.35", after.Cost)
	}
}
