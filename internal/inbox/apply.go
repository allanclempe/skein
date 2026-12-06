package inbox

import (
	"context"
	"errors"
	"fmt"
	"sort"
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
// with all) to tasks, through Apply: each proposal goes to to, else to its
// matched task, else to a new task with its proposed title. With
// to.Title, every proposal goes to one new task.
func (s *Service) Accept(ctx context.Context, ids []string, all bool, to Target) ([]Accepted, error) {
	res, err := s.apply(ctx, []Target{to}, func(groups []Group) ([]Decision, error) {
		chosen, err := selectGroups(groups, ids, all)
		if err != nil {
			return nil, err
		}
		ds := make([]Decision, len(chosen))
		for i, g := range chosen {
			ds[i] = Decision{Proposal: g.ID, Action: ActionAccept, To: to}
		}
		return ds, nil
	})
	return res.Accepted, err
}

// Dismissed is what dismissing one proposal did.
type Dismissed struct {
	Proposal string           `json:"proposal"`
	Threads  []task.ThreadRef `json:"threads"`
}

// Dismiss hides the threads of the proposals ids name (every proposal
// with all) from the inbox with one thread.dismissed each, through Apply.
// Nothing is deleted: skein inbox restore brings a thread back.
func (s *Service) Dismiss(ctx context.Context, ids []string, all bool) ([]Dismissed, error) {
	res, err := s.apply(ctx, nil, func(groups []Group) ([]Decision, error) {
		chosen, err := selectGroups(groups, ids, all)
		if err != nil {
			return nil, err
		}
		ds := make([]Decision, len(chosen))
		for i, g := range chosen {
			ds[i] = Decision{Proposal: g.ID, Action: ActionDismiss}
		}
		return ds, nil
	})
	return res.Dismissed, err
}

// Action is what a Decision does with its threads.
type Action string

const (
	// ActionAccept attaches the threads to a task.
	ActionAccept Action = "accept"
	// ActionDismiss hides the threads from the inbox.
	ActionDismiss Action = "dismiss"
)

// Decision is what to do with the threads of one listed proposal, or with
// part of them: the TUI splits a proposal into several decisions.
type Decision struct {
	// Proposal is the ID the proposal was listed with.
	Proposal string
	// Threads are the threads of the proposal it covers; empty, all of
	// them. A thread is in one decision at most.
	Threads []task.ThreadRef
	Action  Action
	// To is where accepted threads go; empty, the proposal's matched
	// task, else a new task with its proposed title. Decisions with the
	// same To.Title share one new task.
	To Target
}

// Applied is what Apply wrote, in the order of the decisions.
type Applied struct {
	Accepted  []Accepted  `json:"accepted"`
	Dismissed []Dismissed `json:"dismissed"`
}

// Apply records decisions in one batch under the store lock: it folds
// what other processes and devices appended, recomputes the proposals
// from the index as it is, and refuses the whole batch, writing nothing,
// when a proposal ID is no longer listed (new threads changed its group)
// or a decision names a thread its proposal does not hold. It then writes
// a task.created for each task it creates, a segment.started with
// retroactive: true per accepted thread, which adopts the usage the
// thread reported while it had no segment (docs/spec/events.md,
// Retroactive adoption), and a thread.dismissed per dismissed thread.
func (s *Service) Apply(ctx context.Context, decisions []Decision) (Applied, error) {
	if len(decisions) == 0 {
		return Applied{}, errors.New("no decision given")
	}
	targets := make([]Target, len(decisions))
	for i, d := range decisions {
		if d.Action == ActionAccept {
			targets[i] = d.To
		}
	}
	return s.apply(ctx, targets, func([]Group) ([]Decision, error) { return decisions, nil })
}

// apply records the decisions decide returns from the proposals
// recomputed under the lock. targets are every Target they may use, read
// and checked before taking the lock, as task.Service.Find syncs the index
// itself.
func (s *Service) apply(ctx context.Context, targets []Target, decide func([]Group) ([]Decision, error)) (Applied, error) {
	found := map[string]task.Task{}
	titles := map[string]string{}
	for _, to := range targets {
		if ref := to.Task; ref != "" {
			if _, ok := found[ref]; !ok {
				t, err := s.tasks.Find(ctx, ref)
				if err != nil {
					return Applied{}, err
				}
				found[ref] = t
			}
		}
		if to.Title != "" {
			t, err := cleanTitle(to.Title)
			if err != nil {
				return Applied{}, err
			}
			titles[to.Title] = t
		}
	}
	var out Applied
	_, err := s.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		out = Applied{}
		snap, groups, err := s.lockedGroups(ctx, clock)
		if err != nil {
			return nil, err
		}
		ds, err := decide(groups)
		if err != nil {
			return nil, err
		}
		chosen, err := checkDecisions(groups, ds, snap)
		if err != nil {
			return nil, err
		}
		b := batch{clock: clock}
		checked := map[string]bool{}
		shared := map[string]string{} // cleaned title -> new task id
		// fresh holds the tasks this batch creates until the first
		// decision accepted into each claims having created it.
		fresh := map[string]bool{}
		for i, d := range ds {
			g, members := chosen[i].group, chosen[i].members
			var refs []task.ThreadRef
			for _, m := range members {
				th := snap.threads[m]
				refs = append(refs, task.ThreadRef{Harness: th.Harness, Session: th.Session})
			}
			if d.Action == ActionDismiss {
				for _, r := range refs {
					b.add("", event.ThreadDismissedData{Harness: r.Harness, Session: r.Session})
				}
				out.Dismissed = append(out.Dismissed, Dismissed{Proposal: g.ID, Threads: refs})
				continue
			}
			a := Accepted{Proposal: g.ID, Threads: refs}
			switch {
			case d.To.Task != "":
				t := found[d.To.Task]
				if !checked[t.ID] {
					if _, ok, err := s.index.Task(ctx, t.ID); err != nil || !ok {
						if err == nil {
							err = fmt.Errorf("task %s is no longer in the index", t.ShortID)
						}
						return nil, err
					}
					checked[t.ID] = true
				}
				a.Task.ID = t.ID
			case d.To.Title != "":
				title := titles[d.To.Title]
				id, ok := shared[title]
				if !ok {
					id = taskid.New()
					shared[title] = id
					b.add(id, event.TaskCreatedData{Title: title})
					fresh[id] = true
				}
				a.Task.ID = id
			case g.Match != nil:
				a.Task.ID = snap.tasks[g.Match.Task].ID
			default:
				a.Task.ID = taskid.New()
				b.add(a.Task.ID, event.TaskCreatedData{Title: g.Title})
				fresh[a.Task.ID] = true
			}
			a.Created = fresh[a.Task.ID]
			delete(fresh, a.Task.ID)
			for _, r := range refs {
				b.add(a.Task.ID, event.SegmentStartedData{Harness: r.Harness, Session: r.Session, Retroactive: true, Via: event.ViaTriage})
			}
			out.Accepted = append(out.Accepted, a)
		}
		return b.events, b.err
	})
	if err != nil {
		return Applied{}, err
	}
	if err := s.synced(ctx); err != nil {
		return out, err
	}
	if len(out.Accepted) == 0 {
		return out, nil
	}
	refs, err := s.taskRefs(ctx)
	if err != nil {
		return out, err
	}
	for i := range out.Accepted {
		out.Accepted[i].Task = refs[out.Accepted[i].Task.ID]
	}
	return out, nil
}

// chosenGroup is the group a decision names and the members it covers.
type chosenGroup struct {
	group   Group
	members []int
}

// checkDecisions finds the group and members of every decision, refusing
// a proposal ID no longer listed, a thread its proposal does not hold, a
// thread in two decisions and an unknown action.
func checkDecisions(groups []Group, ds []Decision, snap snapshot) ([]chosenGroup, error) {
	byID := make(map[string]Group, len(groups))
	for _, g := range groups {
		byID[g.ID] = g
	}
	taken := map[int]bool{}
	out := make([]chosenGroup, len(ds))
	for i, d := range ds {
		if d.Action != ActionAccept && d.Action != ActionDismiss {
			return nil, fmt.Errorf("unknown action %q", d.Action)
		}
		id := strings.ToLower(strings.TrimSpace(d.Proposal))
		g, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("%w: %s (new threads may have changed its group); run skein inbox again", ErrUnknownProposal, id)
		}
		members := g.Members
		if len(d.Threads) > 0 {
			members = nil
			for _, r := range d.Threads {
				m := -1
				for _, gm := range g.Members {
					if th := snap.threads[gm]; th.Harness == r.Harness && th.Session == r.Session {
						m = gm
						break
					}
				}
				if m < 0 {
					return nil, fmt.Errorf("%w: %s holds no thread %s %s; run skein inbox again", ErrUnknownProposal, id, r.Harness, r.Session)
				}
				members = append(members, m)
			}
		}
		for _, m := range members {
			if taken[m] {
				th := snap.threads[m]
				return nil, fmt.Errorf("thread %s %s is in two decisions", th.Harness, th.Session)
			}
			taken[m] = true
		}
		out[i] = chosenGroup{group: g, members: members}
	}
	return out, nil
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
		st, err := s.index.SessionState(ctx, th.Harness, th.Session)
		if err != nil {
			return nil, err
		}
		segs, err := s.index.ThreadSegments(ctx, th.Harness, th.Session)
		if err != nil {
			return nil, err
		}
		if n := len(segs); !st.Detached && n > 0 && segs[n-1].Task == t.ID && segs[n-1].Retroactive {
			return nil, nil
		}
		b := batch{clock: clock}
		b.add(t.ID, event.SegmentStartedData{Harness: th.Harness, Session: th.Session, Retroactive: true, Via: event.ViaTriage})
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

// TaskOption is a task accepted threads can go to.
type TaskOption struct {
	TaskRef
	Closed bool `json:"closed"`
	// Tickets are the keys of its linked tickets.
	Tickets []string `json:"tickets,omitempty"`
}

// Tasks returns every task accepted threads can go to, as Target.Task
// finds them: open tasks first, then closed ones, since the work is past,
// each newest first.
func (s *Service) Tasks(ctx context.Context) ([]TaskOption, error) {
	if err := s.tasks.Sync(ctx); err != nil {
		return nil, err
	}
	all, err := s.index.Tasks(ctx)
	if err != nil {
		return nil, err
	}
	refs, err := s.taskRefs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]TaskOption, 0, len(all))
	for i := len(all) - 1; i >= 0; i-- {
		t := all[i]
		links, err := s.index.TicketLinks(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		o := TaskOption{TaskRef: refs[t.ID], Closed: t.Closed}
		for _, l := range links {
			o.Tickets = append(o.Tickets, l.Key)
		}
		out = append(out, o)
	}
	sort.SliceStable(out, func(i, j int) bool { return !out[i].Closed && out[j].Closed })
	return out, nil
}
