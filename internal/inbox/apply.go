package inbox

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/task"
	"github.com/allanclempe/skein/internal/taskid"
)

// Target says where accepted threads go. Empty, each proposal goes to its
// matched task, or to a new task with its proposed title.
type Target struct {
	// Task names an existing task, as task.Service.Find reads it.
	Task string
	// Title creates one new task with this title for every proposal
	// accepted.
	Title string
}

// TaskRef names a task in a result.
type TaskRef struct {
	ID      string `json:"id"`
	ShortID string `json:"short_id"`
	Title   string `json:"title"`
}

// Accepted is what accepting one proposal did.
type Accepted struct {
	Proposal string           `json:"proposal"`
	Task     TaskRef          `json:"task"`
	Created  bool             `json:"created"`
	Threads  []task.ThreadRef `json:"threads"`
}

// Accept attaches the threads of the proposals ids name (every proposal
// with all) to tasks, in one batch under the store lock: a task.created
// for each task it creates, then a segment.started with retroactive: true
// per thread, which adopts the thread's usage reported while it had no
// segment (docs/spec/events.md, Retroactive adoption). It recomputes the
// proposals from the latest log first, so an ID whose threads changed
// since the listing is refused rather than applied to other threads.
func (s *Service) Accept(ctx context.Context, ids []string, all bool, to Target) ([]Accepted, error) {
	var target *task.Task
	if to.Task != "" {
		t, err := s.tasks.Find(ctx, to.Task)
		if err != nil {
			return nil, err
		}
		target = &t
	}
	title := ""
	if to.Title != "" {
		t, err := cleanTitle(to.Title)
		if err != nil {
			return nil, err
		}
		title = t
	}
	var out []Accepted
	_, err := s.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		out = nil
		snap, groups, err := s.lockedGroups(ctx, clock)
		if err != nil {
			return nil, err
		}
		chosen, err := selectGroups(groups, ids, all)
		if err != nil {
			return nil, err
		}
		b := batch{clock: clock}
		shared := ""
		switch {
		case target != nil:
			if _, ok, err := s.index.Task(ctx, target.ID); err != nil || !ok {
				if err == nil {
					err = fmt.Errorf("task %s is no longer in the index", target.ShortID)
				}
				return nil, err
			}
			shared = target.ID
		case title != "":
			shared = taskid.New()
			b.add(shared, event.TaskCreatedData{Title: title})
		}
		for _, g := range chosen {
			a := Accepted{Proposal: g.ID}
			switch {
			case shared != "":
				a.Task.ID, a.Created = shared, title != "" && target == nil
			case g.Match != nil:
				a.Task.ID = snap.tasks[g.Match.Task].ID
			default:
				a.Task.ID, a.Created = taskid.New(), true
				b.add(a.Task.ID, event.TaskCreatedData{Title: g.Title})
			}
			for _, m := range g.Members {
				th := snap.threads[m]
				b.add(a.Task.ID, event.SegmentStartedData{Harness: th.Harness, Session: th.Session, Retroactive: true})
				a.Threads = append(a.Threads, task.ThreadRef{Harness: th.Harness, Session: th.Session})
			}
			out = append(out, a)
		}
		return b.events, b.err
	})
	if err != nil {
		return nil, err
	}
	// The first proposal accepted into a shared new task created it.
	for i := 1; i < len(out); i++ {
		if out[i].Task.ID == out[0].Task.ID {
			out[i].Created = false
		}
	}
	if err := s.synced(ctx); err != nil {
		return out, err
	}
	refs, err := s.taskRefs(ctx)
	if err != nil {
		return out, err
	}
	for i := range out {
		out[i].Task = refs[out[i].Task.ID]
	}
	return out, nil
}

// Dismissed is what dismissing one proposal did.
type Dismissed struct {
	Proposal string           `json:"proposal"`
	Threads  []task.ThreadRef `json:"threads"`
}

// Dismiss hides the threads of the proposals ids name (every proposal
// with all) from the inbox with one thread.dismissed each, in one batch
// under the store lock. Nothing is deleted: skein inbox restore brings a
// thread back.
func (s *Service) Dismiss(ctx context.Context, ids []string, all bool) ([]Dismissed, error) {
	var out []Dismissed
	_, err := s.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		out = nil
		snap, groups, err := s.lockedGroups(ctx, clock)
		if err != nil {
			return nil, err
		}
		chosen, err := selectGroups(groups, ids, all)
		if err != nil {
			return nil, err
		}
		b := batch{clock: clock}
		for _, g := range chosen {
			d := Dismissed{Proposal: g.ID}
			for _, m := range g.Members {
				th := snap.threads[m]
				b.add("", event.ThreadDismissedData{Harness: th.Harness, Session: th.Session})
				d.Threads = append(d.Threads, task.ThreadRef{Harness: th.Harness, Session: th.Session})
			}
			out = append(out, d)
		}
		return b.events, b.err
	})
	if err != nil {
		return nil, err
	}
	return out, s.synced(ctx)
}

// Attached is what Attach did.
type Attached struct {
	Thread task.ThreadRef `json:"thread"`
	Task   TaskRef        `json:"task"`
	// Changed is false when the thread's latest segment was already a
	// retroactive one on the task, and nothing was written.
	Changed bool `json:"changed"`
}

// Attach attaches one thread, in the inbox or not, to the task ref names
// (as task.Service.Find reads it) with a segment.started with
// retroactive: true, so the task adopts the usage the thread reported
// while it had no segment. harness may be empty when only one harness has
// the session.
func (s *Service) Attach(ctx context.Context, harness, session, ref string) (Attached, error) {
	th, err := s.thread(ctx, harness, session)
	if err != nil {
		return Attached{}, err
	}
	t, err := s.tasks.Find(ctx, ref)
	if err != nil {
		return Attached{}, err
	}
	res := Attached{Thread: task.ThreadRef{Harness: th.Harness, Session: th.Session}}
	_, err = s.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		res.Changed = false
		if _, err := s.index.SyncLocked(ctx, s.store, clock); err != nil {
			return nil, err
		}
		if _, ok, err := s.index.Task(ctx, t.ID); err != nil || !ok {
			if err == nil {
				err = fmt.Errorf("task %s is no longer in the index", t.ShortID)
			}
			return nil, err
		}
		segs, err := s.index.ThreadSegments(ctx, th.Harness, th.Session)
		if err != nil {
			return nil, err
		}
		if n := len(segs); n > 0 && segs[n-1].Task == t.ID && segs[n-1].Retroactive {
			return nil, nil
		}
		b := batch{clock: clock}
		b.add(t.ID, event.SegmentStartedData{Harness: th.Harness, Session: th.Session, Retroactive: true})
		res.Changed = b.err == nil
		return b.events, b.err
	})
	if err != nil {
		return Attached{}, err
	}
	if res.Changed {
		if err := s.synced(ctx); err != nil {
			return res, err
		}
	}
	res.Task = TaskRef{ID: t.ID, ShortID: t.ShortID, Title: t.Title}
	return res, nil
}

// Restored is what Restore did.
type Restored struct {
	Thread task.ThreadRef `json:"thread"`
	// Changed is false when the thread was not dismissed, and nothing was
	// written.
	Changed bool `json:"changed"`
}

// Restore brings a dismissed thread back into the inbox with a
// thread.restored.
func (s *Service) Restore(ctx context.Context, harness, session string) (Restored, error) {
	th, err := s.thread(ctx, harness, session)
	if err != nil {
		return Restored{}, err
	}
	res := Restored{Thread: task.ThreadRef{Harness: th.Harness, Session: th.Session}}
	_, err = s.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		res.Changed = false
		if _, err := s.index.SyncLocked(ctx, s.store, clock); err != nil {
			return nil, err
		}
		cur, ok, err := s.index.Thread(ctx, th.Harness, th.Session)
		if err != nil || !ok || !cur.Dismissed {
			return nil, err
		}
		b := batch{clock: clock}
		b.add("", event.ThreadRestoredData{Harness: th.Harness, Session: th.Session})
		res.Changed = b.err == nil
		return b.events, b.err
	})
	if err != nil {
		return Restored{}, err
	}
	if res.Changed {
		return res, s.synced(ctx)
	}
	return res, nil
}

// thread finds the thread of session, of harness when it is not empty.
func (s *Service) thread(ctx context.Context, harness, session string) (index.Thread, error) {
	found, err := s.tasks.SessionThreads(ctx, session)
	if err != nil {
		return index.Thread{}, err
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
			return index.Thread{}, fmt.Errorf("%w: session %s", task.ErrUnknownThread, session)
		}
		return index.Thread{}, fmt.Errorf("%w: %s session %s", task.ErrUnknownThread, harness, session)
	case 1:
		return match[0], nil
	}
	return index.Thread{}, fmt.Errorf("session %s is known to several harnesses; pass --harness", session)
}

// lockedGroups folds what other processes appended and computes the
// proposals from the index as it is, without reading transcripts, inside
// a store.Append callback.
func (s *Service) lockedGroups(ctx context.Context, clock *hlc.Clock) (snapshot, []Group, error) {
	if _, err := s.index.SyncLocked(ctx, s.store, clock); err != nil {
		return snapshot{}, nil, err
	}
	snap, err := s.load(ctx)
	if err != nil {
		return snapshot{}, nil, err
	}
	return snap, s.propose(snap), nil
}

// synced folds what was just written into the index.
func (s *Service) synced(ctx context.Context) error {
	if err := s.tasks.Sync(ctx); err != nil {
		return fmt.Errorf("events written, but the index was not updated (run skein reindex): %w", err)
	}
	return nil
}

// taskRefs returns every task by id, with its short id.
func (s *Service) taskRefs(ctx context.Context) (map[string]TaskRef, error) {
	all, err := s.index.Tasks(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(all))
	for i, t := range all {
		ids[i] = t.ID
	}
	short := taskid.Shorten(ids)
	out := make(map[string]TaskRef, len(all))
	for _, t := range all {
		out[t.ID] = TaskRef{ID: t.ID, ShortID: short[t.ID], Title: t.Title}
	}
	return out, nil
}

// batch collects events stamped by one clock, keeping the first error.
type batch struct {
	clock  *hlc.Clock
	events []event.Event
	err    error
}

func (b *batch) add(taskID string, p event.Payload) {
	if b.err != nil {
		return
	}
	e, err := event.New(b.clock, p.EventType(), taskID, p)
	if err != nil {
		b.err = err
		return
	}
	b.events = append(b.events, e)
}

// cleanTitle trims a title and rejects an empty one, as task titles are.
func cleanTitle(title string) (string, error) {
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		return "", errors.New("the title is empty")
	}
	return title, nil
}
