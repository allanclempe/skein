// Package task is the service every surface (CLI, hooks, MCP server) uses to
// create, find, show and change tasks. It writes only through the store's
// locked Append, so events are stamped after the persisted HLC watermark
// across processes, and folds what it wrote into the index straight away
// (write-through), so a change shows up in the next query.
package task

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/taskid"
)

// Task is a task's folded state, with its short id.
type Task struct {
	ID      string `json:"id"`
	ShortID string `json:"short_id"`
	Title   string `json:"title"`
	Closed  bool   `json:"closed"`
	// Status is the task's derived state: active, in review or done
	// (index.DeriveTaskState). It is never written and does not open or
	// close the task.
	Status index.TaskState `json:"status"`
	// CreatedAt is when it was created, from the HLC of its task.created;
	// nil while that event has not been seen.
	CreatedAt *time.Time `json:"created_at,omitempty"`
}

// State is "open" or "closed".
func (t Task) State() string {
	if t.Closed {
		return "closed"
	}
	return "open"
}

// Service creates, reads and changes tasks.
type Service struct {
	store *store.Store
	index *index.Index
	// Estimate prices usage the harness reported no cost for; nil leaves it
	// unpriced. See Estimator.
	Estimate Estimator
	// IgnoredBranches are branch names/globs skipped when deriving a
	// fallback thread title; nil uses config.DefaultIgnoreBranches.
	IgnoredBranches []string
	// IndexPrompts controls whether local prompt search (prompts_fts) is
	// queried; nil means true.
	IndexPrompts *bool
}

func (s *Service) ignoredBranches() []string {
	if s.IgnoredBranches == nil {
		return config.DefaultIgnoreBranches
	}
	return s.IgnoredBranches
}

func (s *Service) indexPromptsEnabled() bool {
	return s.IndexPrompts == nil || *s.IndexPrompts
}

// New returns a service writing to s and reading from ix.
func New(s *store.Store, ix *index.Index) *Service {
	return &Service{store: s, index: ix}
}

// Sync folds into the index what other processes and devices appended
// since it was last synced. Reads call it first.
func (s *Service) Sync(ctx context.Context) error {
	_, err := s.index.Sync(ctx, s.store)
	return err
}

// append writes events as one batch and folds them into the index.
func (s *Service) append(ctx context.Context, events ...event.Event) error {
	if _, err := s.store.AppendEvents(ctx, events); err != nil {
		return err
	}
	if err := s.Sync(ctx); err != nil {
		return fmt.Errorf("event written, but the index was not updated (run skein reindex): %w", err)
	}
	return nil
}

func newEvent(task string, p event.Payload) (event.Event, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return event.Event{}, fmt.Errorf("encode %s: %w", p.EventType(), err)
	}
	return event.Event{Type: p.EventType(), Task: task, Data: raw}, nil
}

// cleanTitle trims a title and rejects an empty one.
func cleanTitle(title string) (string, error) {
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		return "", errors.New("the title is empty")
	}
	return title, nil
}

// Create creates a task titled title.
func (s *Service) Create(ctx context.Context, title string) (Task, error) {
	return s.CreateLinked(ctx, title, Refs{})
}

// CreateLinked creates a task titled title linked to refs, in one batch.
func (s *Service) CreateLinked(ctx context.Context, title string, refs Refs) (Task, error) {
	title, err := cleanTitle(title)
	if err != nil {
		return Task{}, err
	}
	id := taskid.New()
	e, err := newEvent(id, event.TaskCreatedData{Title: title})
	if err != nil {
		return Task{}, err
	}
	links, _, err := linkEvents(id, refs, Refs{})
	if err != nil {
		return Task{}, err
	}
	if err := s.append(ctx, append([]event.Event{e}, links...)...); err != nil {
		return Task{}, err
	}
	return s.get(ctx, id)
}

// get reads the task id from the index, with its short id.
func (s *Service) get(ctx context.Context, id string) (Task, error) {
	all, short, err := s.all(ctx)
	if err != nil {
		return Task{}, err
	}
	for _, t := range all {
		if t.ID == id {
			return toTask(t, short), nil
		}
	}
	return Task{}, fmt.Errorf("task %s is not in the index", id)
}

// names is what toTask adds to an index.Task: every task's short id and
// derived state.
type names struct {
	short  map[string]string
	states map[string]index.TaskState
}

// all returns every task in the index, with every task's short id and
// derived state.
func (s *Service) all(ctx context.Context) ([]index.Task, names, error) {
	tasks, err := s.index.Tasks(ctx)
	if err != nil {
		return nil, names{}, err
	}
	states, err := s.index.TaskStates(ctx)
	if err != nil {
		return nil, names{}, err
	}
	ids := make([]string, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
	}
	return tasks, names{short: taskid.Shorten(ids), states: states}, nil
}

func toTask(t index.Task, n names) Task {
	status, ok := n.states[t.ID]
	if !ok {
		status = index.StateActive
	}
	out := Task{ID: t.ID, ShortID: n.short[t.ID], Title: t.Title, Closed: t.Closed, Status: status}
	if ts, err := hlc.Parse(t.CreatedHLC); err == nil {
		at := time.UnixMilli(ts.WallMs).UTC()
		out.CreatedAt = &at
	}
	return out
}

// AmbiguousError is returned when a reference matches several tasks.
type AmbiguousError struct {
	Ref        string
	Candidates []Task
}

func (e *AmbiguousError) Error() string {
	return fmt.Sprintf("task id %q is ambiguous: %d tasks match", e.Ref, len(e.Candidates))
}

// ErrNotFound is returned when no task matches a reference.
var ErrNotFound = taskid.ErrNotFound

// Resolve returns the task ref names: its full id, or a suffix of at least
// taskid.MinRefLen characters that no other task ends with, in either case.
// It fails with an error wrapping ErrNotFound when no task matches, and with
// an *AmbiguousError listing the candidates when several do.
func (s *Service) Resolve(ctx context.Context, ref string) (Task, error) {
	if err := s.Sync(ctx); err != nil {
		return Task{}, err
	}
	return s.resolve(ctx, ref)
}

func (s *Service) resolve(ctx context.Context, ref string) (Task, error) {
	all, short, err := s.all(ctx)
	if err != nil {
		return Task{}, err
	}
	ids := make([]string, len(all))
	byID := make(map[string]index.Task, len(all))
	for i, t := range all {
		ids[i] = t.ID
		byID[t.ID] = t
	}
	id, err := taskid.Resolve(ref, ids)
	var amb *taskid.AmbiguousError
	if errors.As(err, &amb) {
		out := &AmbiguousError{Ref: ref}
		for _, m := range amb.Matches {
			out.Candidates = append(out.Candidates, toTask(byID[m], short))
		}
		return Task{}, out
	}
	if err != nil {
		return Task{}, err
	}
	return toTask(byID[id], short), nil
}

// Rename sets the title of the task ref names. Renaming a task to its
// current title writes nothing.
func (s *Service) Rename(ctx context.Context, ref, title string) (Task, error) {
	title, err := cleanTitle(title)
	if err != nil {
		return Task{}, err
	}
	t, err := s.Resolve(ctx, ref)
	if err != nil || t.Title == title {
		return t, err
	}
	e, err := newEvent(t.ID, event.TaskRenamedData{Title: title})
	if err != nil {
		return Task{}, err
	}
	if err := s.append(ctx, e); err != nil {
		return Task{}, err
	}
	return s.get(ctx, t.ID)
}

// Close closes the task ref names. changed is false, and nothing is
// written, when it was closed already.
func (s *Service) Close(ctx context.Context, ref string) (t Task, changed bool, err error) {
	return s.setClosed(ctx, ref, true)
}

// Reopen reopens the task ref names. changed is false, and nothing is
// written, when it was open already.
func (s *Service) Reopen(ctx context.Context, ref string) (t Task, changed bool, err error) {
	return s.setClosed(ctx, ref, false)
}

func (s *Service) setClosed(ctx context.Context, ref string, closed bool) (Task, bool, error) {
	t, err := s.Resolve(ctx, ref)
	if err != nil || t.Closed == closed {
		return t, false, err
	}
	var p event.Payload = event.TaskReopenedData{}
	if closed {
		p = event.TaskClosedData{}
	}
	e := event.Event{Type: p.EventType(), Task: t.ID}
	if err := s.append(ctx, e); err != nil {
		return Task{}, false, err
	}
	t, err = s.get(ctx, t.ID)
	return t, err == nil, err
}

// Status selects tasks by state.
type Status int

const (
	Open   Status = iota // open tasks only
	Closed               // closed tasks only
	All                  // every task
)

// ListOptions selects and orders the tasks List returns.
type ListOptions struct {
	Status Status
	// Ticket keeps the tasks linked to this ticket key ("BLA-733"), in any
	// case; "provider:key" ("linear:BLA-733") also matches the provider.
	Ticket string
	// Query keeps the tasks full-text search finds (index.Search) and
	// orders them best match first.
	Query string
	// State keeps the tasks in this derived state; empty keeps every
	// state. It applies on top of Status.
	State index.TaskState
	// Limit is the most tasks returned; 0 for no limit.
	Limit int
}

// ParseTaskState reads a derived task state as a person types it: active,
// in-review (or "in review", in_review, review) or done, in any case.
func ParseTaskState(s string) (index.TaskState, error) {
	switch strings.ToLower(strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return r == ' ' || r == '-' || r == '_'
	}), " ")) {
	case "active":
		return index.StateActive, nil
	case "in review", "review":
		return index.StateInReview, nil
	case "done":
		return index.StateDone, nil
	}
	return "", fmt.Errorf("state %q: use active, in-review or done", s)
}

// searchLimit bounds the search hits List filters; it is far more tasks
// than one person looks through.
const searchLimit = 1000

// List returns the tasks opts selects, newest first, or best match first
// with a query.
func (s *Service) List(ctx context.Context, opts ListOptions) ([]Task, error) {
	if err := s.Sync(ctx); err != nil {
		return nil, err
	}
	all, short, err := s.all(ctx)
	if err != nil {
		return nil, err
	}
	keep := func(t index.Task) bool {
		if opts.State != "" && toTask(t, short).Status != opts.State {
			return false
		}
		switch opts.Status {
		case Open:
			return !t.Closed
		case Closed:
			return t.Closed
		}
		return true
	}
	if opts.Ticket != "" {
		provider, key, ok := strings.Cut(opts.Ticket, ":")
		if !ok {
			provider, key = "", opts.Ticket
		}
		linked, err := s.index.TasksWithTicket(ctx, strings.ToLower(provider), key)
		if err != nil {
			return nil, err
		}
		set := make(map[string]bool, len(linked))
		for _, t := range linked {
			set[t.ID] = true
		}
		byStatus := keep
		keep = func(t index.Task) bool { return set[t.ID] && byStatus(t) }
	}

	var order []index.Task
	if opts.Query != "" {
		hits, err := s.index.Search(ctx, opts.Query, searchLimit)
		if err != nil {
			return nil, err
		}
		promptHits, err := s.index.SearchPrompts(ctx, opts.Query, searchLimit, s.indexPromptsEnabled())
		if err != nil {
			return nil, err
		}
		byID := make(map[string]index.Task, len(all))
		for _, t := range all {
			byID[t.ID] = t
		}
		type scoredTask struct {
			task  index.Task
			score float64
		}
		ranked := map[string]scoredTask{}
		addScore := func(id string, score float64) {
			t, ok := byID[id]
			if !ok {
				return
			}
			if cur, exists := ranked[id]; !exists || score < cur.score {
				ranked[id] = scoredTask{task: t, score: score}
			}
		}
		for _, h := range hits {
			if h.Task != "" {
				addScore(h.Task, h.Score)
			}
		}
		if len(promptHits) > 0 {
			segTasks, err := s.index.SegmentTasks(ctx)
			if err != nil {
				return nil, err
			}
			for _, ph := range promptHits {
				for _, tid := range segTasks[index.ThreadKey{Harness: ph.Harness, Session: ph.Session}] {
					addScore(tid, ph.Score)
				}
			}
		}
		scored := make([]scoredTask, 0, len(ranked))
		for _, st := range ranked {
			scored = append(scored, st)
		}
		slices.SortFunc(scored, func(a, b scoredTask) int {
			if a.score < b.score {
				return -1
			}
			if a.score > b.score {
				return 1
			}
			return strings.Compare(a.task.ID, b.task.ID)
		})
		for _, st := range scored {
			order = append(order, st.task)
		}
	} else {
		order = slices.Clone(all)
		slices.Reverse(order) // index order is oldest first
	}

	var out []Task
	for _, t := range order {
		if !keep(t) {
			continue
		}
		out = append(out, toTask(t, short))
		if opts.Limit > 0 && len(out) == opts.Limit {
			break
		}
	}
	return out, nil
}

// Tickets returns the keys of the tickets linked to task, as
// "provider:key" (the key alone when the provider is unspecified), oldest
// link first, each once.
func (s *Service) Tickets(ctx context.Context, task string) ([]string, error) {
	links, err := s.index.TicketLinks(ctx, task)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range links {
		k := TicketName(l.Provider, l.Key)
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out, nil
}

// LinkResult is what Link or Unlink did to a task.
type LinkResult struct {
	Task
	// Changed are the refs linked, or unlinked.
	Changed Refs `json:"changed"`
	// Unchanged are the refs left as they were: already linked, for Link;
	// not linked, for Unlink.
	Unchanged Refs `json:"unchanged"`
}

// Link links the task ref names to refs, in one batch. A ref the task is
// already linked to is left as it is (relinking writes nothing), whatever
// URL it was given.
func (s *Service) Link(ctx context.Context, ref string, refs Refs) (LinkResult, error) {
	t, err := s.Resolve(ctx, ref)
	if err != nil {
		return LinkResult{}, err
	}
	active, err := s.activeLinks(ctx, t.ID)
	if err != nil {
		return LinkResult{}, err
	}
	have := Refs{}
	for _, l := range active.tickets {
		have.Tickets = append(have.Tickets, TicketRef{Provider: l.Provider, Key: l.Key})
	}
	for _, l := range active.prs {
		have.PullRequests = append(have.PullRequests, PRRef{Provider: l.Provider, Repo: l.Repo, Number: l.Number})
	}
	for _, l := range active.commits {
		have.Commits = append(have.Commits, CommitRef{Repo: l.Repo, SHA: l.SHA})
	}
	events, res, err := linkEvents(t.ID, refs, have)
	if err != nil {
		return LinkResult{}, err
	}
	return s.finish(ctx, t, events, res)
}

// linkEvents returns the *.linked events that link task to every ref in
// refs not in have, each once, and what is linked and left.
func linkEvents(task string, refs, have Refs) ([]event.Event, LinkResult, error) {
	var (
		events []event.Event
		res    LinkResult
	)
	res.Changed.init()
	res.Unchanged.init()
	add := func(p event.Payload) error {
		e, err := newEvent(task, p)
		if err == nil {
			events = append(events, e)
		}
		return err
	}
	for _, r := range refs.Tickets {
		if slices.ContainsFunc(have.Tickets, r.same) || slices.ContainsFunc(res.Changed.Tickets, r.same) {
			res.Unchanged.Tickets = append(res.Unchanged.Tickets, r)
			continue
		}
		if err := add(event.TicketLinkedData{Provider: r.Provider, Key: r.Key, URL: r.URL}); err != nil {
			return nil, LinkResult{}, err
		}
		res.Changed.Tickets = append(res.Changed.Tickets, r)
	}
	for _, r := range refs.PullRequests {
		if slices.ContainsFunc(have.PullRequests, r.same) || slices.ContainsFunc(res.Changed.PullRequests, r.same) {
			res.Unchanged.PullRequests = append(res.Unchanged.PullRequests, r)
			continue
		}
		if err := add(event.PRLinkedData{Provider: r.Provider, Repo: r.Repo, Number: r.Number, URL: r.URL}); err != nil {
			return nil, LinkResult{}, err
		}
		res.Changed.PullRequests = append(res.Changed.PullRequests, r)
	}
	for _, r := range refs.Commits {
		if slices.Contains(have.Commits, r) || slices.Contains(res.Changed.Commits, r) {
			res.Unchanged.Commits = append(res.Unchanged.Commits, r)
			continue
		}
		if err := add(event.CommitLinkedData{Repo: r.Repo, SHA: r.SHA}); err != nil {
			return nil, LinkResult{}, err
		}
		res.Changed.Commits = append(res.Changed.Commits, r)
	}
	return events, res, nil
}

// same reports whether o is the same ticket: same provider and key, the key
// in any case.
func (r TicketRef) same(o TicketRef) bool {
	return r.Provider == o.Provider && strings.EqualFold(r.Key, o.Key)
}

// matches reports whether the linked ticket l is the one r names: a ref
// without a provider matches the key from any provider.
func (r TicketRef) matches(l TicketRef) bool {
	return (r.Provider == "" || r.Provider == l.Provider) && strings.EqualFold(r.Key, l.Key)
}

func (r PRRef) same(o PRRef) bool {
	return r.Provider == o.Provider && r.Repo == o.Repo && r.Number == o.Number
}

// Unlink removes refs from the task ref names. Every active link to a ref
// is cancelled, including duplicates that devices added concurrently, in
// one batch; links of other tasks to the same ref are left. A ticket given
// without a provider unlinks that key from any provider. A ref the task is
// not linked to is reported in Unchanged and writes nothing.
func (s *Service) Unlink(ctx context.Context, ref string, refs Refs) (LinkResult, error) {
	t, err := s.Resolve(ctx, ref)
	if err != nil {
		return LinkResult{}, err
	}
	active, err := s.activeLinks(ctx, t.ID)
	if err != nil {
		return LinkResult{}, err
	}
	var (
		res       LinkResult
		events    []event.Event
		cancelled = map[string]bool{}
	)
	res.Changed.init()
	res.Unchanged.init()
	cancel := func(link string, p event.Payload) (bool, error) {
		if cancelled[link] {
			return false, nil
		}
		cancelled[link] = true
		e, err := newEvent(t.ID, p)
		if err == nil {
			events = append(events, e)
		}
		return true, err
	}

	for _, r := range refs.Tickets {
		found := false
		for _, l := range active.tickets {
			lr := TicketRef{Provider: l.Provider, Key: l.Key}
			if !r.matches(lr) {
				continue
			}
			found = true
			first, err := cancel(l.LinkID, event.TicketUnlinkedData{Link: l.LinkID})
			if err != nil {
				return LinkResult{}, err
			}
			if first && !slices.ContainsFunc(res.Changed.Tickets, lr.same) {
				res.Changed.Tickets = append(res.Changed.Tickets, lr)
			}
		}
		if !found {
			res.Unchanged.Tickets = append(res.Unchanged.Tickets, r)
		}
	}
	for _, r := range refs.PullRequests {
		found := false
		for _, l := range active.prs {
			lr := PRRef{Provider: l.Provider, Repo: l.Repo, Number: l.Number}
			if !r.same(lr) {
				continue
			}
			found = true
			first, err := cancel(l.LinkID, event.PRUnlinkedData{Link: l.LinkID})
			if err != nil {
				return LinkResult{}, err
			}
			if first && !slices.ContainsFunc(res.Changed.PullRequests, lr.same) {
				res.Changed.PullRequests = append(res.Changed.PullRequests, lr)
			}
		}
		if !found {
			res.Unchanged.PullRequests = append(res.Unchanged.PullRequests, r)
		}
	}
	for _, r := range refs.Commits {
		found := false
		for _, l := range active.commits {
			lr := CommitRef{Repo: l.Repo, SHA: l.SHA}
			if r != lr {
				continue
			}
			found = true
			first, err := cancel(l.LinkID, event.CommitUnlinkedData{Link: l.LinkID})
			if err != nil {
				return LinkResult{}, err
			}
			if first && !slices.Contains(res.Changed.Commits, lr) {
				res.Changed.Commits = append(res.Changed.Commits, lr)
			}
		}
		if !found {
			res.Unchanged.Commits = append(res.Unchanged.Commits, r)
		}
	}
	return s.finish(ctx, t, events, res)
}

// links are a task's active links.
type links struct {
	tickets []index.TicketLink
	prs     []index.PRLink
	commits []index.CommitLink
}

func (s *Service) activeLinks(ctx context.Context, task string) (links, error) {
	var (
		l   links
		err error
	)
	if l.tickets, err = s.index.TicketLinks(ctx, task); err != nil {
		return links{}, err
	}
	if l.prs, err = s.index.PRLinks(ctx, task); err != nil {
		return links{}, err
	}
	if l.commits, err = s.index.CommitLinks(ctx, task); err != nil {
		return links{}, err
	}
	return l, nil
}

// finish appends events, if any, as one batch and returns res for t.
func (s *Service) finish(ctx context.Context, t Task, events []event.Event, res LinkResult) (LinkResult, error) {
	res.Task = t
	if len(events) == 0 {
		return res, nil
	}
	if err := s.append(ctx, events...); err != nil {
		return LinkResult{}, err
	}
	return res, nil
}
