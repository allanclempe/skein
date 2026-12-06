package resolve

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/taskid"
)

// Recorded says what Record wrote.
type Recorded struct {
	// TaskCreated: a task was created for the branch's ticket key, linked
	// to it.
	TaskCreated bool `json:"task_created"`
	// ThreadSeen: the thread was new, or its cwd or branch changed.
	ThreadSeen bool `json:"thread_seen"`
	// SegmentStarted: the thread moved onto the task.
	SegmentStarted bool `json:"segment_started"`
}

// Any reports whether anything was written.
func (r Recorded) Any() bool { return r.TaskCreated || r.ThreadSeen || r.SegmentStarted }

// Recorder resolves sessions and records the outcome in the event log.
type Recorder struct {
	store    *store.Store
	index    *index.Index
	resolver *Resolver
	// now is the wall clock for a new thread's started_at; tests replace it.
	now func() time.Time
}

// NewRecorder returns a recorder writing to s and reading ix, which it
// keeps synced, with the [tickets] and [resolve] settings of cfg.
func NewRecorder(s *store.Store, ix *index.Index, cfg *config.Config) *Recorder {
	return &Recorder{store: s, index: ix, resolver: New(ix, cfg), now: time.Now}
}

// Peek resolves in against the latest log and writes no event: what
// Record would find, with Create set when it would create a task.
func (r *Recorder) Peek(ctx context.Context, in Input) (Resolution, error) {
	if err := checkInput(in); err != nil {
		return Resolution{}, err
	}
	if _, err := r.index.Sync(ctx, r.store); err != nil {
		return Resolution{}, err
	}
	return r.resolver.Resolve(ctx, in)
}

// Record resolves in and records the outcome in one batch, under the store
// lock: the task to create for the branch's ticket key (task.created and
// ticket.linked), the thread when it is new or its cwd, branch or
// transcript path changed (thread.seen), and a segment when the thread is
// not on the task yet (segment.started, not retroactive: usage counts
// toward the task from now on). Before deciding, it folds what other processes appended before
// the lock was taken, so concurrent calls neither create a task twice nor
// start the same segment twice, and calling it again writes nothing.
// Without a harness and session it records no thread or segment. The
// index is synced with the batch when Record returns.
func (r *Recorder) Record(ctx context.Context, in Input) (Resolution, Recorded, error) {
	if err := checkInput(in); err != nil {
		return Resolution{}, Recorded{}, err
	}
	var (
		res Resolution
		rec Recorded
	)
	_, err := r.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		rec = Recorded{}
		if _, err := r.index.SyncLocked(ctx, r.store, clock); err != nil {
			return nil, err
		}
		var err error
		if res, err = r.resolver.Resolve(ctx, in); err != nil {
			return nil, err
		}
		return r.events(ctx, clock, in, &res, &rec)
	})
	if err != nil {
		return Resolution{}, Recorded{}, err
	}
	if rec.Any() {
		if _, err := r.index.Sync(ctx, r.store); err != nil {
			return res, rec, fmt.Errorf("events written, but the index was not updated (run skein reindex): %w", err)
		}
	}
	return res, rec, nil
}

// events builds the batch that records res for in, stamped by clock. A
// task it creates becomes res.Task.
func (r *Recorder) events(ctx context.Context, clock *hlc.Clock, in Input, res *Resolution, rec *Recorded) ([]event.Event, error) {
	var events []event.Event
	add := func(task string, p event.Payload) error {
		e, err := event.New(clock, p.EventType(), task, p)
		if err == nil {
			events = append(events, e)
		}
		return err
	}

	if res.Create != "" {
		t := index.Task{ID: taskid.New(), Title: res.Create}
		if err := add(t.ID, event.TaskCreatedData{Title: t.Title}); err != nil {
			return nil, err
		}
		if err := add(t.ID, event.TicketLinkedData{Provider: res.Ticket.Provider, Key: res.Ticket.Key}); err != nil {
			return nil, err
		}
		res.Task, res.Create, rec.TaskCreated = &t, "", true
	}
	if in.Harness == "" {
		return events, nil
	}

	th, seen, err := r.index.Thread(ctx, in.Harness, in.Session)
	if err != nil {
		return nil, err
	}
	next := event.ThreadSeenData{Harness: in.Harness, Session: in.Session, Cwd: in.Cwd, Path: th.Path}
	if in.Path != "" {
		next.Path = in.Path
	}
	if seen && !th.StartedAt.IsZero() {
		next.StartedAt = th.StartedAt.UTC()
	} else {
		next.StartedAt = r.now().UTC().Truncate(time.Second)
	}
	if res.Git != nil {
		next.Branch, next.Repo, next.Worktree = res.Git.Branch, res.Git.Repo, res.Git.Worktree
	} else {
		next.Branch = in.Branch
	}
	if !seen || th.Cwd != next.Cwd || th.Branch != next.Branch || th.Path != next.Path {
		if err := add("", next); err != nil {
			return nil, err
		}
		rec.ThreadSeen = true
	}

	if res.Task == nil {
		return events, nil
	}
	st, err := r.index.SessionState(ctx, in.Harness, in.Session)
	if err != nil {
		return nil, err
	}
	if !st.HasTask || st.Task.ID != res.Task.ID {
		retroactive := false
		if in.Retroactive && !st.Detached {
			segs, err := r.index.ThreadSegments(ctx, in.Harness, in.Session)
			if err != nil {
				return nil, err
			}
			retroactive = len(segs) == 0
		}
		via := segmentVia(res.Source)
		if err := add(res.Task.ID, event.SegmentStartedData{
			Harness:     in.Harness,
			Session:     in.Session,
			Retroactive: retroactive,
			Via:         via,
		}); err != nil {
			return nil, err
		}
		res.Via = via
		rec.SegmentStarted = true
	}
	return events, nil
}

func segmentVia(src Source) string {
	switch src {
	case FromTicket:
		return event.ViaTicket
	case FromPR:
		return event.ViaPR
	case FromBranch, FromWorktree:
		return event.ViaBranch
	}
	return ""
}

// checkInput rejects a thread half named, an unregistered harness, or a
// relative cwd or transcript path, which thread.seen could not carry.
func checkInput(in Input) error {
	switch {
	case (in.Harness == "") != (in.Session == ""):
		return errors.New("give both a harness and a session, or neither")
	case in.Harness != "" && !event.KnownHarness(in.Harness):
		return fmt.Errorf("unknown harness %q (known: %s)", in.Harness, strings.Join(event.Harnesses(), ", "))
	case in.Cwd != "" && !filepath.IsAbs(in.Cwd):
		return fmt.Errorf("cwd %q is not absolute", in.Cwd)
	case in.Harness != "" && in.Cwd == "":
		return errors.New("a thread needs its cwd")
	case in.Path != "" && !filepath.IsAbs(in.Path):
		return fmt.Errorf("transcript path %q is not absolute", in.Path)
	}
	return nil
}
