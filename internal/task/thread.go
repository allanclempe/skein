package task

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
)

// DetachResult is what DetachThread did.
type DetachResult struct {
	Thread ThreadRef `json:"thread"`
	// Previous is the task the thread was on before detaching; nil when it
	// was not on a task.
	Previous *Task `json:"previous,omitempty"`
	// Detached is true when a segment.detached event was written; false when
	// the thread was already detached.
	Detached bool `json:"detached"`
}

// MoveOptions configures MoveThread.
type MoveOptions struct {
	Thread ThreadRef
	// Task names the target task (id, short id, or ticket key). Empty when
	// Untasked is true.
	Task string
	// Untasked reassigns the thread's segment(s) to "" (acknowledged ad-hoc)
	// and detaches the thread.
	Untasked bool
	// Segment, when non-empty, reassigns only that segment id.
	Segment string
}

// SplitOptions configures SplitThread.
type SplitOptions struct {
	Thread ThreadRef
	// Task names the target task (id, short id, or ticket key). Empty when
	// Untasked is true.
	Task string
	// Untasked writes a backdated segment.detached instead of segment.started.
	Untasked bool
	// At is the effective split timestamp (converted to UTC; must be <= now).
	At time.Time
}

// SplitResult is what SplitThread wrote.
type SplitResult struct {
	Thread ThreadRef `json:"thread"`
	// Task is the target task; nil when split to untasked / ad-hoc.
	Task *Task `json:"task,omitempty"`
	// Untasked is true when the split wrote segment.detached.
	Untasked bool `json:"untasked,omitempty"`
	// Segment is the ULID of the new segment.started or segment.detached event.
	Segment string `json:"segment"`
	// At is the effective split timestamp (RFC 3339 UTC).
	At time.Time `json:"at"`
	// Device is the device that owns the thread's transcript (from thread.seen).
	Device string `json:"device,omitempty"`
	// Local is true when the thread belongs to this device.
	Local bool `json:"local"`
	// Repartitioned is true when the local transcript was immediately
	// re-partitioned after writing the split.
	Repartitioned bool `json:"repartitioned"`
	// SplitPending is true when the split has not yet been re-partitioned
	// against the owning device's transcript.
	SplitPending bool `json:"split_pending"`
}

// SplitThread writes a backdated segment.started (with via: explicit, at: At)
// or segment.detached (with at: At) for opts.Thread. The caller (CLI) may then
// re-partition a local transcript straight away; for remote threads,
// SplitPending stays true until the owning device runs skein scan / sync.
func (s *Service) SplitThread(ctx context.Context, opts SplitOptions) (SplitResult, error) {
	if opts.Untasked && strings.TrimSpace(opts.Task) != "" {
		return SplitResult{}, errors.New("give a target task or --untasked, not both")
	}
	if !opts.Untasked && strings.TrimSpace(opts.Task) == "" {
		return SplitResult{}, errors.New("target task or --untasked is required")
	}
	if opts.At.IsZero() {
		return SplitResult{}, errors.New("--at timestamp is required")
	}
	atUTC := opts.At.UTC()
	dev := s.store.Device()
	var res SplitResult
	_, err := s.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		res = SplitResult{Thread: opts.Thread, Untasked: opts.Untasked, At: atUTC}
		if _, err := s.index.SyncLocked(ctx, s.store, clock); err != nil {
			return nil, err
		}
		if err := s.checkThread(ctx, opts.Thread); err != nil {
			return nil, err
		}
		if th, ok, err := s.index.Thread(ctx, opts.Thread.Harness, opts.Thread.Session); err != nil {
			return nil, err
		} else if ok {
			res.Device = th.Device
			res.Local = th.Device != "" && th.Device == dev
		}
		var e event.Event
		if opts.Untasked {
			var err error
			e, err = event.New(clock, event.SegmentDetached, "", event.SegmentDetachedData{
				Harness: opts.Thread.Harness,
				Session: opts.Thread.Session,
				At:      &atUTC,
			})
			if err != nil {
				return nil, err
			}
		} else {
			t, err := s.find(ctx, strings.TrimSpace(opts.Task))
			if err != nil {
				return nil, err
			}
			res.Task = &t
			e, err = event.New(clock, event.SegmentStarted, t.ID, event.SegmentStartedData{
				Harness: opts.Thread.Harness,
				Session: opts.Thread.Session,
				Via:     event.ViaExplicit,
				At:      &atUTC,
			})
			if err != nil {
				return nil, err
			}
		}
		res.Segment = e.ID
		return []event.Event{e}, nil
	})
	if err != nil {
		return SplitResult{}, err
	}
	if err := s.Sync(ctx); err != nil {
		return res, fmt.Errorf("event written, but the index was not updated (run skein reindex): %w", err)
	}
	pending, err := s.index.ThreadSplitPending(ctx, opts.Thread.Harness, opts.Thread.Session)
	if err != nil {
		return res, err
	}
	res.SplitPending = pending
	return res, nil
}

// MoveResult is what MoveThread did.
type MoveResult struct {
	Thread ThreadRef `json:"thread"`
	// Task is the target task; nil when moved to untasked / ad-hoc.
	Task *Task `json:"task,omitempty"`
	// Reassigned lists the segment ids updated via segment.reassigned.
	Reassigned []string `json:"reassigned"`
	// SegmentStarted is true when a new retroactive segment.started was
	// written (moving an unattached or detached thread onto a task).
	SegmentStarted bool `json:"segment_started"`
	// Detached is true when a segment.detached event was written (moving to
	// untasked).
	Detached bool `json:"detached"`
	// Changed is true when any event was written.
	Changed bool `json:"changed"`
}

// ResolveThread resolves a session id (with optional harness) to a ThreadRef
// in the log. Fails closed with ErrUnknownThread when unseen, or an error
// when multiple harnesses share the session id without harness specified.
func (s *Service) ResolveThread(ctx context.Context, harness, session string) (ThreadRef, error) {
	session = strings.TrimSpace(session)
	harness = strings.ToLower(strings.TrimSpace(harness))
	if session == "" {
		return ThreadRef{}, errors.New("session is required")
	}
	if harness != "" && !event.KnownHarness(harness) {
		return ThreadRef{}, fmt.Errorf("unknown harness %q (known: %s, %s)", harness, event.HarnessClaude, event.HarnessCodex)
	}
	found, err := s.SessionThreads(ctx, session)
	if err != nil {
		return ThreadRef{}, err
	}
	var match []index.Thread
	for _, th := range found {
		if harness == "" || th.Harness == harness {
			match = append(match, th)
		}
	}
	switch len(match) {
	case 0:
		if harness == "" {
			return ThreadRef{}, fmt.Errorf("%w: session %s", ErrUnknownThread, session)
		}
		return ThreadRef{}, fmt.Errorf("%w: %s session %s", ErrUnknownThread, harness, session)
	case 1:
		return ThreadRef{Harness: match[0].Harness, Session: session}, nil
	}
	return ThreadRef{}, fmt.Errorf("session %s is known to several harnesses; pass --harness", session)
}

// DetachThread detaches th from its current task with a segment.detached
// event, keeping it untasked (acknowledged ad-hoc) across resumes and
// compaction. If the thread is already detached, nothing is written.
func (s *Service) DetachThread(ctx context.Context, th ThreadRef) (DetachResult, error) {
	res := DetachResult{Thread: th}
	_, err := s.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		res = DetachResult{Thread: th}
		if _, err := s.index.SyncLocked(ctx, s.store, clock); err != nil {
			return nil, err
		}
		if err := s.checkThread(ctx, th); err != nil {
			return nil, err
		}
		st, err := s.index.SessionState(ctx, th.Harness, th.Session)
		if err != nil {
			return nil, err
		}
		if st.Detached {
			return nil, nil
		}
		if st.HasTask {
			_, short, err := s.all(ctx)
			if err != nil {
				return nil, err
			}
			prev := toTask(st.Task, short)
			res.Previous = &prev
		}
		e, err := event.New(clock, event.SegmentDetached, "", event.SegmentDetachedData{
			Harness: th.Harness,
			Session: th.Session,
		})
		if err != nil {
			return nil, err
		}
		res.Detached = true
		return []event.Event{e}, nil
	})
	if err != nil {
		return DetachResult{}, err
	}
	if res.Detached {
		if err := s.Sync(ctx); err != nil {
			return res, fmt.Errorf("event written, but the index was not updated (run skein reindex): %w", err)
		}
	}
	return res, nil
}

// MoveThread reassigns a thread's segment(s) to another task (or to untasked /
// acknowledged ad-hoc when opts.Untasked is true) via segment.reassigned,
// preserving reported usage and harness cost_usd without needing the
// transcript. When moving an unattached or detached thread onto a task (with
// no --segment filter), it also writes a retroactive explicit segment.started.
func (s *Service) MoveThread(ctx context.Context, opts MoveOptions) (MoveResult, error) {
	if opts.Untasked && strings.TrimSpace(opts.Task) != "" {
		return MoveResult{}, errors.New("give a target task or --untasked, not both")
	}
	if !opts.Untasked && strings.TrimSpace(opts.Task) == "" {
		return MoveResult{}, errors.New("target task or --untasked is required")
	}
	res := MoveResult{Thread: opts.Thread, Reassigned: []string{}}
	_, err := s.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		res = MoveResult{Thread: opts.Thread, Reassigned: []string{}}
		if _, err := s.index.SyncLocked(ctx, s.store, clock); err != nil {
			return nil, err
		}
		if err := s.checkThread(ctx, opts.Thread); err != nil {
			return nil, err
		}
		targetID := ""
		if !opts.Untasked {
			t, err := s.find(ctx, strings.TrimSpace(opts.Task))
			if err != nil {
				return nil, err
			}
			targetID = t.ID
			res.Task = &t
		}
		segs, err := s.index.ThreadSegments(ctx, opts.Thread.Harness, opts.Thread.Session)
		if err != nil {
			return nil, err
		}
		st, err := s.index.SessionState(ctx, opts.Thread.Harness, opts.Thread.Session)
		if err != nil {
			return nil, err
		}

		var events []event.Event
		add := func(taskID string, p event.Payload) error {
			e, err := event.New(clock, p.EventType(), taskID, p)
			if err == nil {
				events = append(events, e)
			}
			return err
		}

		if opts.Segment != "" {
			found := false
			for _, seg := range segs {
				if seg.ID != opts.Segment {
					continue
				}
				found = true
				if seg.Task != targetID {
					if err := add("", event.SegmentReassignedData{Segment: seg.ID, To: targetID}); err != nil {
						return nil, err
					}
					res.Reassigned = append(res.Reassigned, seg.ID)
				}
				break
			}
			if !found {
				return nil, fmt.Errorf("segment %q not found on %s session %s", opts.Segment, opts.Thread.Harness, opts.Thread.Session)
			}
		} else if opts.Untasked {
			for _, seg := range segs {
				if seg.Task != "" {
					if err := add("", event.SegmentReassignedData{Segment: seg.ID, To: ""}); err != nil {
						return nil, err
					}
					res.Reassigned = append(res.Reassigned, seg.ID)
				}
			}
			if !st.Detached {
				if err := add("", event.SegmentDetachedData{Harness: opts.Thread.Harness, Session: opts.Thread.Session}); err != nil {
					return nil, err
				}
				res.Detached = true
			}
		} else {
			for _, seg := range segs {
				if seg.Task != targetID {
					if err := add("", event.SegmentReassignedData{Segment: seg.ID, To: targetID}); err != nil {
						return nil, err
					}
					res.Reassigned = append(res.Reassigned, seg.ID)
				}
			}
			if len(segs) == 0 || st.Detached {
				if err := add(targetID, event.SegmentStartedData{
					Harness:     opts.Thread.Harness,
					Session:     opts.Thread.Session,
					Retroactive: true,
					Via:         event.ViaExplicit,
				}); err != nil {
					return nil, err
				}
				res.SegmentStarted = true
			}
		}

		res.Changed = len(events) > 0
		return events, nil
	})
	if err != nil {
		return MoveResult{}, err
	}
	if res.Changed {
		if err := s.Sync(ctx); err != nil {
			return res, fmt.Errorf("events written, but the index was not updated (run skein reindex): %w", err)
		}
	}
	return res, nil
}
