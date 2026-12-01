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
