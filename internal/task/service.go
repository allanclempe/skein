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
	title, err := cleanTitle(title)
	if err != nil {
		return Task{}, err
	}
	id := taskid.New()
	e, err := newEvent(id, event.TaskCreatedData{Title: title})
	if err != nil {
		return Task{}, err
	}
	if err := s.append(ctx, e); err != nil {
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

// all returns every task in the index and every task's short id.
func (s *Service) all(ctx context.Context) ([]index.Task, map[string]string, error) {
	tasks, err := s.index.Tasks(ctx)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
	}
	return tasks, taskid.Shorten(ids), nil
}

func toTask(t index.Task, short map[string]string) Task {
	out := Task{ID: t.ID, ShortID: short[t.ID], Title: t.Title, Closed: t.Closed}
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
	// Limit is the most tasks returned; 0 for no limit.
	Limit int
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
		byID := make(map[string]index.Task, len(all))
		for _, t := range all {
			byID[t.ID] = t
		}
		for _, h := range hits {
			if t, ok := byID[h.Task]; ok && h.Task != "" {
				order = append(order, t)
			}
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
// "provider:key", oldest link first, each once.
func (s *Service) Tickets(ctx context.Context, task string) ([]string, error) {
	links, err := s.index.TicketLinks(ctx, task)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range links {
		k := l.Provider + ":" + l.Key
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out, nil
}
