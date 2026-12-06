// Package inbox triages unattached threads (ADR 0023): it groups the
// threads no task claims into likely pieces of work, proposes the open task
// each group belongs to, and records what the user confirms (attach to a
// task, new or existing, or dismiss), never anything on its own.
package inbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/resolve"
	"github.com/allanclempe/skein/internal/scanner"
	"github.com/allanclempe/skein/internal/scanner/agy"
	"github.com/allanclempe/skein/internal/scanner/claude"
	"github.com/allanclempe/skein/internal/scanner/codex"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/task"
	"github.com/allanclempe/skein/internal/taskid"
)

// Parser reads a thread's transcript.
type Parser func(ctx context.Context, path string) (scanner.SessionReport, error)

// Service lists proposals and applies what the user confirms.
type Service struct {
	store        *store.Store
	index        *index.Index
	tasks        *task.Service
	opts         Options
	indexPrompts bool
	// Parsers read transcripts by harness; tests replace them.
	Parsers map[string]Parser
}

// New returns the inbox over s and ix. tasks prices usage (its Estimate)
// and finds tasks; cfg gives the default branches and ticket prefixes.
func New(s *store.Store, ix *index.Index, tasks *task.Service, cfg *config.Config) *Service {
	matcher := resolve.NewMatcher(cfg.Tickets.Prefixes)
	return &Service{
		store:        s,
		index:        ix,
		tasks:        tasks,
		indexPrompts: cfg.Index.IndexPromptsEnabled(),
		opts: Options{
			IgnoredBranches: cfg.Resolve.IgnoredBranches(),
			BranchTitle: func(branch string) (string, bool) {
				t, ok := matcher.Find(branch)
				return t.Title(), ok
			},
		},
		Parsers: map[string]Parser{
			event.HarnessClaude: claude.ParseSession,
			event.HarnessCodex:  codex.ParseSession,
			event.HarnessAgy:    agy.ParseTranscript,
		},
	}
}

// Inbox is the list of proposals.
type Inbox struct {
	// Proposals are newest first; every unattached thread is in one.
	Proposals []Proposal `json:"proposals"`
	// Threads is how many unattached threads they hold.
	Threads int `json:"threads"`
	// Cost is the usage of every unattached thread.
	Cost task.Spend `json:"cost"`
}

// Proposal is a group of unattached threads and what to do with it.
type Proposal struct {
	// ID names the proposal in accept and dismiss. It is derived from its
	// threads, so it names the same threads as long as the group holds.
	ID      string   `json:"id"`
	Threads []Thread `json:"threads"`
	// Scores is the average affinity of the pairs of threads; absent for
	// one thread.
	Scores  *Scores  `json:"scores,omitempty"`
	Reasons []string `json:"reasons"`
	// Match is the open task proposed; null when none matches, and accept
	// then creates a task titled Title.
	Match *TaskMatch `json:"match"`
	Title string     `json:"title"`
	// Cost is the usage of its threads, priced at read time (ADR 0015).
	Cost task.Spend `json:"cost"`
}

// Thread is an unattached thread in a proposal.
type Thread struct {
	Harness   string     `json:"harness"`
	Session   string     `json:"session"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	Cwd       string     `json:"cwd,omitempty"`
	Branch    string     `json:"branch,omitempty"`
	Repo      string     `json:"repo,omitempty"`
	Device    string     `json:"device,omitempty"`
	Summary   string     `json:"summary,omitempty"`
	// Turns is how many prompts the user typed; absent when its
	// transcript is not on this device.
	Turns *int `json:"turns,omitempty"`
	// Files is how many files it edited, as far as this device knows.
	Files int `json:"files"`
	// Local is true when its transcript was read on this device; touched
	// files and turns are known only then.
	Local bool       `json:"local"`
	Cost  task.Spend `json:"cost"`
}

// TaskMatch is the open task a proposal likely belongs to.
type TaskMatch struct {
	ID      string   `json:"id"`
	ShortID string   `json:"short_id"`
	Title   string   `json:"title"`
	Scores  Scores   `json:"scores"`
	Reasons []string `json:"reasons"`
}

// snapshot is what proposals are computed from, read from the index.
type snapshot struct {
	threads []index.Thread
	inputs  []ThreadInput
	local   map[index.ThreadKey]index.ThreadLocal
	tasks   []index.Task // open tasks, in the order of taskIn
	taskIn  []TaskInput
	short   map[string]string
}

// load reads the snapshot from the index as it is.
func (s *Service) load(ctx context.Context) (snapshot, error) {
	var snap snapshot
	threads, err := s.index.UnattachedThreads(ctx)
	if err != nil {
		return snap, err
	}
	input, local, err := s.inputs(ctx)
	if err != nil {
		return snap, err
	}
	snap.local = local
	snap.threads = threads
	for _, t := range threads {
		snap.inputs = append(snap.inputs, input(t))
	}
	snap.tasks, snap.taskIn, snap.short, err = s.openTasks(ctx, input)
	return snap, err
}

// inputs returns how a thread of the index becomes the input of Propose,
// with its summary and the files this device saw it edit, and the
// thread_local rows that come from.
func (s *Service) inputs(ctx context.Context) (func(index.Thread) ThreadInput, map[index.ThreadKey]index.ThreadLocal, error) {
	summaries, err := s.index.Summaries(ctx)
	if err != nil {
		return nil, nil, err
	}
	local, err := s.index.ThreadLocals(ctx)
	if err != nil {
		return nil, nil, err
	}
	return func(t index.Thread) ThreadInput {
		k := index.ThreadKey{Harness: t.Harness, Session: t.Session}
		return ThreadInput{
			Harness: t.Harness, Session: t.Session, Repo: t.Repo, Cwd: t.Cwd, Worktree: t.Worktree,
			Branch: t.Branch, StartedAt: t.StartedAt, Summary: summaries[k], Files: local[k].Files,
		}
	}, local, nil
}

// openTasks returns the open tasks with their inputs to Propose, in the
// same order, and the short ids of every task.
func (s *Service) openTasks(ctx context.Context, input func(index.Thread) ThreadInput) ([]index.Task, []TaskInput, map[string]string, error) {
	all, err := s.index.Tasks(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	ids := make([]string, len(all))
	for i, t := range all {
		ids[i] = t.ID
	}
	short := taskid.Shorten(ids)
	docs, err := s.index.OpenTaskDocs(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	docOf := make(map[string]index.TaskDoc, len(docs))
	for _, d := range docs {
		docOf[d.Task] = d
	}
	taskThreads, err := s.index.OpenTaskThreads(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	threadsOf := map[string][]ThreadInput{}
	for _, tt := range taskThreads {
		threadsOf[tt.Task] = append(threadsOf[tt.Task], input(tt.Thread))
	}
	var tasks []index.Task
	var taskIn []TaskInput
	for _, t := range all {
		if t.Closed {
			continue
		}
		links, err := s.index.TicketLinks(ctx, t.ID)
		if err != nil {
			return nil, nil, nil, err
		}
		var keys []string
		for _, l := range links {
			keys = append(keys, l.Key)
		}
		d := docOf[t.ID]
		tasks = append(tasks, t)
		taskIn = append(taskIn, TaskInput{
			ID: t.ID, Title: t.Title, Text: d.TicketTitles + "\n" + d.Summaries,
			Tickets: keys, Threads: threadsOf[t.ID],
		})
	}
	return tasks, taskIn, short, nil
}

// MatchThread returns the open task the thread th alone likely belongs to,
// with the same features and threshold as List, or nil when none reaches
// MatchThreshold. It reads the index as it is, without syncing it or
// reading transcripts, so it is fast enough for a Stop hook (SKE-27).
// Text similarity is weighted over th and the open tasks only, rather
// than over every unattached thread, so a borderline match can differ
// from the one List proposes for th's group.
func (s *Service) MatchThread(ctx context.Context, th index.Thread) (*TaskMatch, error) {
	input, _, err := s.inputs(ctx)
	if err != nil {
		return nil, err
	}
	tasks, taskIn, short, err := s.openTasks(ctx, input)
	if err != nil || len(tasks) == 0 {
		return nil, err
	}
	groups := Propose([]ThreadInput{input(th)}, taskIn, s.opts)
	if len(groups) == 0 || groups[0].Match == nil {
		return nil, nil
	}
	m := groups[0].Match
	t := tasks[m.Task]
	return &TaskMatch{ID: t.ID, ShortID: short[t.ID], Title: t.Title, Scores: m.Scores, Reasons: m.Reasons}, nil
}

// propose computes the groups of snap.
func (s *Service) propose(snap snapshot) []Group {
	return Propose(snap.inputs, snap.taskIn, s.opts)
}

// List returns the proposals. It syncs the index and reads the transcripts
// of this device's threads that changed since they were last read into
// thread_local; it writes no event.
func (s *Service) List(ctx context.Context) (Inbox, error) {
	if err := s.tasks.Sync(ctx); err != nil {
		return Inbox{}, err
	}
	if err := s.refreshLocal(ctx); err != nil {
		return Inbox{}, err
	}
	snap, err := s.load(ctx)
	if err != nil {
		return Inbox{}, err
	}
	groups := s.propose(snap)
	spend, err := s.tasks.UnclaimedSpend(ctx)
	if err != nil {
		return Inbox{}, err
	}
	out := Inbox{Proposals: []Proposal{}, Threads: len(snap.threads)}
	for _, g := range groups {
		p := Proposal{ID: g.ID, Threads: []Thread{}, Reasons: g.Reasons, Title: g.Title}
		if p.Reasons == nil {
			p.Reasons = []string{}
		}
		if len(g.Members) > 1 {
			sc := g.Scores
			p.Scores = &sc
		}
		if g.Match != nil {
			t := snap.tasks[g.Match.Task]
			p.Match = &TaskMatch{ID: t.ID, ShortID: snap.short[t.ID], Title: t.Title, Scores: g.Match.Scores, Reasons: g.Match.Reasons}
		}
		for _, m := range g.Members {
			th := snap.threads[m]
			k := index.ThreadKey{Harness: th.Harness, Session: th.Session}
			row := Thread{
				Harness: th.Harness, Session: th.Session, Cwd: th.Cwd, Branch: th.Branch, Repo: th.Repo,
				Device: th.Device, Summary: snap.inputs[m].Summary,
				Cost: spend[task.ThreadRef{Harness: th.Harness, Session: th.Session}],
			}
			if !th.StartedAt.IsZero() {
				at := th.StartedAt
				row.StartedAt = &at
			}
			if l, ok := snap.local[k]; ok {
				row.Local, row.Turns, row.Files = true, l.Turns, len(l.Files)
			}
			p.Cost.Add(row.Cost)
			p.Threads = append(p.Threads, row)
		}
		out.Cost.Add(p.Cost)
		out.Proposals = append(out.Proposals, p)
	}
	return out, nil
}

// refreshLocal reads into thread_local the transcripts on this device of
// the unattached threads and of the open tasks' threads, when they changed
// since they were last read. A transcript that cannot be parsed is
// recorded with no files and unknown turns, so it is not read again until
// it changes.
func (s *Service) refreshLocal(ctx context.Context) error {
	threads, err := s.index.UnattachedThreads(ctx)
	if err != nil {
		return err
	}
	taskThreads, err := s.index.OpenTaskThreads(ctx)
	if err != nil {
		return err
	}
	for _, tt := range taskThreads {
		threads = append(threads, tt.Thread)
	}
	local, err := s.index.ThreadLocals(ctx)
	if err != nil {
		return err
	}
	for _, t := range threads {
		parse, ok := s.Parsers[t.Harness]
		if !ok || t.Path == "" || t.Device != s.store.Device() {
			continue
		}
		info, err := os.Stat(t.Path)
		if err != nil {
			continue
		}
		k := index.ThreadKey{Harness: t.Harness, Session: t.Session}
		if l, ok := local[k]; ok && l.SourceMtime.Equal(info.ModTime()) {
			continue
		}
		l := index.ThreadLocal{Harness: t.Harness, Session: t.Session, SourcePath: t.Path, SourceMtime: info.ModTime()}
		if rep, err := parse(ctx, t.Path); err == nil && rep.Digest != nil {
			l = scanner.BuildThreadLocal(t.Harness, t.Session, t.Path, info.ModTime(), rep.Digest, s.indexPrompts)
		} else if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.index.PutThreadLocal(ctx, l); err != nil {
			return err
		}
		local[k] = l
	}
	return nil
}

// ErrUnknownProposal is returned for a proposal ID the inbox does not
// list (any more).
var ErrUnknownProposal = errors.New("no such proposal in the inbox")

// selectGroups returns the groups ids name, in the order given, or every
// group for all.
func selectGroups(groups []Group, ids []string, all bool) ([]Group, error) {
	if all {
		if len(groups) == 0 {
			return nil, errors.New("the inbox is empty")
		}
		return groups, nil
	}
	byID := make(map[string]Group, len(groups))
	for _, g := range groups {
		byID[g.ID] = g
	}
	var out []Group
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
		g, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("%w: %s (new threads may have changed its group); run skein inbox again", ErrUnknownProposal, id)
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, g)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no proposal given")
	}
	return out, nil
}
