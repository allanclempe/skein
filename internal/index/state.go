package index

import (
	"context"
	"database/sql"

	"github.com/allanclempe/skein/internal/event"
)

// TaskState is a task's derived state: what its lifecycle events and its
// pull requests' last refreshed statuses say about its work (ADR 0027). It
// is computed when read, never written into an event, and does not change
// which tasks are open: task.closed alone does.
type TaskState string

// Task states.
const (
	StateActive   TaskState = "active"
	StateInReview TaskState = "in review"
	StateDone     TaskState = "done"
)

// PRDraft is the status of an open pull request that is a draft.
const PRDraft = "draft"

// PRStatus is the status shown for a pull request in state, a draft or not:
// open, draft, merged or closed, or "" until a pr.refreshed is folded.
func PRStatus(state string, draft bool) string {
	if state == event.PROpen && draft {
		return PRDraft
	}
	return state
}

// PRState is one of a task's pull requests, as DeriveTaskState sees it.
type PRState struct {
	// Status is the pull request's PRStatus.
	Status string
	// HLC is the HLC of the pr.refreshed that set its status.
	HLC string
}

// StateInput is everything a task's derived state depends on.
type StateInput struct {
	// Closed is the task's manual open/closed state.
	Closed bool
	// PRs are the pull requests it has an active link to.
	PRs []PRState
	// ReopenedHLC is the HLC of the task.reopened that last reopened it;
	// empty when it was never reopened or is closed.
	ReopenedHLC string
	// SegmentHLC is the HLC of its latest segment.started that counts as new
	// work (non-retroactive, or explicit retroactive per ADR 0036); empty when
	// it has none.
	SegmentHLC string
}

// DeriveTaskState returns a task's state. A closed task is done. Otherwise
// it is in review while any of its pull requests is open and not a draft,
// done when at least one is merged, none is open or a draft, and nothing
// reopened it or started work on it after the latest merge, else active.
func DeriveTaskState(in StateInput) TaskState {
	if in.Closed {
		return StateDone
	}
	var merged string
	draft := false
	for _, p := range in.PRs {
		switch p.Status {
		case event.PROpen:
			return StateInReview
		case PRDraft:
			draft = true
		case event.PRMerged:
			merged = max(merged, p.HLC)
		}
	}
	if merged == "" || draft || in.ReopenedHLC > merged || in.SegmentHLC > merged {
		return StateActive
	}
	return StateDone
}

// TaskStates returns every task's derived state, by task id.
func (ix *Index) TaskStates(ctx context.Context) (map[string]TaskState, error) {
	return ix.taskStates(ctx, "")
}

// TaskState returns the derived state of the task id; active for a task the
// index does not have.
func (ix *Index) TaskState(ctx context.Context, id string) (TaskState, error) {
	states, err := ix.taskStates(ctx, id)
	if err != nil {
		return "", err
	}
	if s, ok := states[id]; ok {
		return s, nil
	}
	return StateActive, nil
}

// taskStates derives the state of the task id, or of every task when id is
// empty, from the index alone.
func (ix *Index) taskStates(ctx context.Context, id string) (map[string]TaskState, error) {
	type taskRow struct {
		id        string
		closed    bool
		closedHLC string
	}
	tasks, err := query(ctx, ix.db, "task states",
		`SELECT id, closed, closed_hlc FROM tasks WHERE ?1 = '' OR id = ?1`,
		[]any{id}, func(r *sql.Rows) (taskRow, error) {
			var t taskRow
			err := r.Scan(&t.id, &t.closed, &t.closedHLC)
			return t, err
		})
	if err != nil {
		return nil, err
	}
	in := make(map[string]*StateInput, len(tasks))
	for _, t := range tasks {
		s := &StateInput{Closed: t.closed}
		if !t.closed {
			s.ReopenedHLC = t.closedHLC
		}
		in[t.id] = s
	}

	type prRow struct {
		task string
		pr   PRState
	}
	prs, err := query(ctx, ix.db, "task pr states",
		`SELECT DISTINCT l.task, p.state, p.draft, p.state_hlc
		FROM active_pr_links l
		JOIN pull_requests p ON p.provider = l.provider AND p.repo = l.repo AND p.number = l.number
		WHERE ?1 = '' OR l.task = ?1`,
		[]any{id}, func(r *sql.Rows) (prRow, error) {
			var (
				v     prRow
				state string
				draft bool
			)
			err := r.Scan(&v.task, &state, &draft, &v.pr.HLC)
			v.pr.Status = PRStatus(state, draft)
			return v, err
		})
	if err != nil {
		return nil, err
	}
	for _, p := range prs {
		if s := in[p.task]; s != nil {
			s.PRs = append(s.PRs, p.pr)
		}
	}

	type segRow struct{ task, hlc string }
	segs, err := query(ctx, ix.db, "task segment states",
		`SELECT task, max(CASE WHEN at <> '' THEN printf('%013d.00000.', effective_ms) ELSE hlc END)
		FROM effective_segments
		WHERE task <> '' AND (retroactive = 0 OR via = 'explicit') AND (?1 = '' OR task = ?1)
		GROUP BY task`,
		[]any{id}, func(r *sql.Rows) (segRow, error) {
			var v segRow
			err := r.Scan(&v.task, &v.hlc)
			return v, err
		})
	if err != nil {
		return nil, err
	}
	for _, sg := range segs {
		if s := in[sg.task]; s != nil {
			s.SegmentHLC = sg.hlc
		}
	}

	out := make(map[string]TaskState, len(in))
	for id, s := range in {
		out[id] = DeriveTaskState(*s)
	}
	return out, nil
}
