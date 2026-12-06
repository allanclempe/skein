package task

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/taskid"
)

// ThreadRef names a harness session.
type ThreadRef struct {
	Harness string `json:"harness"`
	Session string `json:"session"`
}

// ErrUnknownThread is returned when a session is not in the log: its
// harness's hooks have not recorded it (thread.seen), so skein cannot
// attribute its usage.
var ErrUnknownThread = errors.New("skein has not seen this session")

// ErrClosed is returned when a session would move onto a closed task.
var ErrClosed = errors.New("the task is closed")

// Find returns the task ref names: what Resolve finds, else, when no task
// id matches, the task linked to the ticket ref names (BLA-733,
// linear:BLA-733 or a tracker URL): its open task with the latest
// activity, else its only closed one. Several closed tasks and no open one
// is an *AmbiguousError.
func (s *Service) Find(ctx context.Context, ref string) (Task, error) {
	if err := s.Sync(ctx); err != nil {
		return Task{}, err
	}
	return s.find(ctx, ref)
}

func (s *Service) find(ctx context.Context, ref string) (Task, error) {
	t, err := s.resolve(ctx, ref)
	if !errors.Is(err, ErrNotFound) {
		return t, err
	}
	tk, perr := ParseTicket(ref)
	if perr != nil {
		return Task{}, err
	}
	found, ierr := s.index.TasksByTicketKey(ctx, tk.Provider, tk.Key)
	if ierr != nil {
		return Task{}, ierr
	}
	if len(found) == 0 {
		return Task{}, fmt.Errorf("%w: no task id or linked ticket matches %q", ErrNotFound, ref)
	}
	open := slices.IndexFunc(found, func(c index.Candidate) bool { return !c.Closed })
	switch {
	case open >= 0:
		return s.resolve(ctx, found[open].ID)
	case len(found) == 1:
		return s.resolve(ctx, found[0].ID)
	}
	_, short, err := s.all(ctx)
	if err != nil {
		return Task{}, err
	}
	amb := &AmbiguousError{Ref: ref}
	for _, c := range found {
		amb.Candidates = append(amb.Candidates, toTask(c.Task, short))
	}
	return Task{}, amb
}

// StartOptions says what Start does.
type StartOptions struct {
	// Title is the new task's title. It may be empty with a Ticket, which
	// then titles the task.
	Title string
	// Ticket links the new task to a ticket. Unless ForceNew, an open task
	// already linked to it is reused instead of creating one.
	Ticket *TicketRef
	// ForceNew creates a task even when an open one is linked to Ticket.
	ForceNew bool
	// Thread, when set, moves that session onto the task.
	Thread *ThreadRef
}

// StartResult is what Start did.
type StartResult struct {
	Task
	// Created is true when a task was created, false when an open task
	// linked to the ticket was reused.
	Created bool `json:"created"`
	// TicketLinked is true when the ticket was linked to the new task.
	TicketLinked bool `json:"ticket_linked"`
	// SegmentStarted is true when the thread moved onto the task.
	SegmentStarted bool `json:"segment_started"`
}

// Start creates a task, or reuses the open task linked to opts.Ticket,
// links it to the ticket and moves opts.Thread onto it, as one batch under
// the store lock. It folds what other processes appended before deciding,
// so two concurrent starts for one ticket create one task.
func (s *Service) Start(ctx context.Context, opts StartOptions) (StartResult, error) {
	title := opts.Title
	if title == "" && opts.Ticket != nil {
		title = opts.Ticket.Key
	}
	title, err := cleanTitle(title)
	if err != nil {
		return StartResult{}, err
	}
	var res StartResult
	_, err = s.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		res = StartResult{}
		if _, err := s.index.SyncLocked(ctx, s.store, clock); err != nil {
			return nil, err
		}
		if opts.Thread != nil {
			if err := s.checkThread(ctx, *opts.Thread); err != nil {
				return nil, err
			}
		}
		var events []event.Event
		add := func(task string, p event.Payload) error {
			e, err := event.New(clock, p.EventType(), task, p)
			if err == nil {
				events = append(events, e)
			}
			return err
		}

		id := ""
		if opts.Ticket != nil && !opts.ForceNew {
			found, err := s.index.TasksByTicketKey(ctx, opts.Ticket.Provider, opts.Ticket.Key)
			if err != nil {
				return nil, err
			}
			if i := slices.IndexFunc(found, func(c index.Candidate) bool { return !c.Closed }); i >= 0 {
				id = found[i].ID
			}
		}
		if id == "" {
			id = taskid.New()
			res.Created = true
			if err := add(id, event.TaskCreatedData{Title: title}); err != nil {
				return nil, err
			}
			if opts.Ticket != nil {
				t := opts.Ticket
				if err := add(id, event.TicketLinkedData{Provider: t.Provider, Key: t.Key, URL: t.URL}); err != nil {
					return nil, err
				}
				res.TicketLinked = true
			}
		}
		if opts.Thread != nil {
			started, err := s.segmentEvent(ctx, id, *opts.Thread, add)
			if err != nil {
				return nil, err
			}
			res.SegmentStarted = started
		}
		res.Task.ID = id
		return events, nil
	})
	if err != nil {
		return StartResult{}, err
	}
	if err := s.Sync(ctx); err != nil {
		return StartResult{}, fmt.Errorf("events written, but the index was not updated (run skein reindex): %w", err)
	}
	t, err := s.get(ctx, res.Task.ID)
	res.Task = t
	return res, err
}

// SwitchResult is what Switch did.
type SwitchResult struct {
	Task
	// Previous is the task the thread was on before; nil when it was on
	// none.
	Previous *Task `json:"previous,omitempty"`
	// Switched is false when the thread was on the task already, and
	// nothing was written.
	Switched bool `json:"switched"`
}

// Switch moves the thread onto the open task ref names (as Find reads it)
// with a segment.started, under the store lock, so its usage counts toward
// that task. When the thread has never had a segment and is not explicitly
// detached, the segment is retroactive so it claims earlier unattached usage
// (ADR 0036). The thread must be in the log. A thread on the task already is
// left as it is.
func (s *Service) Switch(ctx context.Context, ref string, th ThreadRef) (SwitchResult, error) {
	var res SwitchResult
	_, err := s.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		res = SwitchResult{}
		if _, err := s.index.SyncLocked(ctx, s.store, clock); err != nil {
			return nil, err
		}
		t, err := s.find(ctx, ref)
		if err != nil {
			return nil, err
		}
		if t.Closed {
			return nil, fmt.Errorf("%w: %s %q; reopen it first", ErrClosed, t.ShortID, t.Title)
		}
		if err := s.checkThread(ctx, th); err != nil {
			return nil, err
		}
		res.Task = t
		cur, on, err := s.index.SessionCurrentTask(ctx, th.Harness, th.Session)
		if err != nil {
			return nil, err
		}
		if on {
			_, short, err := s.all(ctx)
			if err != nil {
				return nil, err
			}
			prev := toTask(cur, short)
			res.Previous = &prev
		}
		var events []event.Event
		res.Switched, err = s.segmentEvent(ctx, t.ID, th, func(task string, p event.Payload) error {
			e, err := event.New(clock, p.EventType(), task, p)
			if err == nil {
				events = append(events, e)
			}
			return err
		})
		return events, err
	})
	if err != nil {
		return SwitchResult{}, err
	}
	if res.Switched {
		if err := s.Sync(ctx); err != nil {
			return res, fmt.Errorf("event written, but the index was not updated (run skein reindex): %w", err)
		}
	}
	return res, nil
}

// checkThread fails with ErrUnknownThread unless the index holds th.
func (s *Service) checkThread(ctx context.Context, th ThreadRef) error {
	if !event.KnownHarness(th.Harness) {
		return fmt.Errorf("unknown harness %q (known: %s, %s)", th.Harness, event.HarnessClaude, event.HarnessCodex)
	}
	if _, ok, err := s.index.Thread(ctx, th.Harness, th.Session); err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("%w: %s session %s", ErrUnknownThread, th.Harness, th.Session)
		}
		return err
	}
	return nil
}

// segmentEvent adds a segment.started moving th onto task, unless its
// latest segment is on task already; started says whether it did.
// When the thread has never had a segment and is not explicitly detached,
// the segment is retroactive so it claims earlier unattached usage
// (ADR 0036).
func (s *Service) segmentEvent(ctx context.Context, task string, th ThreadRef, add func(string, event.Payload) error) (started bool, err error) {
	st, err := s.index.SessionState(ctx, th.Harness, th.Session)
	if err != nil || (st.HasTask && st.Task.ID == task) {
		return false, err
	}
	segs, err := s.index.ThreadSegments(ctx, th.Harness, th.Session)
	if err != nil {
		return false, err
	}
	return true, add(task, event.SegmentStartedData{
		Harness:     th.Harness,
		Session:     th.Session,
		Retroactive: len(segs) == 0 && !st.Detached,
		Via:         event.ViaExplicit,
	})
}

// SessionThreads returns the threads in the log with the session id, one
// per harness that has it.
func (s *Service) SessionThreads(ctx context.Context, session string) ([]index.Thread, error) {
	if err := s.Sync(ctx); err != nil {
		return nil, err
	}
	var out []index.Thread
	for _, h := range []string{event.HarnessClaude, event.HarnessCodex} {
		th, ok, err := s.index.Thread(ctx, h, session)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, th)
		}
	}
	return out, nil
}

// Device is the id of this device, whose threads can be resumed here.
func (s *Service) Device() string { return s.store.Device() }

// Thread returns the thread th with its summary, and Current set when its
// latest segment is on a task; it fails with ErrUnknownThread when the
// log has none.
func (s *Service) Thread(ctx context.Context, th ThreadRef) (Thread, error) {
	if err := s.Sync(ctx); err != nil {
		return Thread{}, err
	}
	it, ok, err := s.index.Thread(ctx, th.Harness, th.Session)
	if err != nil {
		return Thread{}, err
	}
	if !ok {
		return Thread{}, fmt.Errorf("%w: %s session %s", ErrUnknownThread, th.Harness, th.Session)
	}
	sum, ok, err := s.index.Summary(ctx, th.Harness, th.Session)
	if err != nil {
		return Thread{}, err
	}
	var sumText string
	if ok {
		sumText = sum.Text
	}
	local, _, err := s.index.ThreadLocalOf(ctx, th.Harness, th.Session)
	if err != nil {
		return Thread{}, err
	}
	return s.buildThread(it, it.Task, sumText, local), nil
}

// SessionTask returns the task of the thread's latest segment; ok is
// false when it has none.
func (s *Service) SessionTask(ctx context.Context, th ThreadRef) (t Task, ok bool, err error) {
	cur, ok, err := s.index.SessionCurrentTask(ctx, th.Harness, th.Session)
	if err != nil || !ok {
		return Task{}, false, err
	}
	_, short, err := s.all(ctx)
	if err != nil {
		return Task{}, false, err
	}
	return toTask(cur, short), true, nil
}
