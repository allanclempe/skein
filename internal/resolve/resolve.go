// Package resolve finds the task a harness session works on, without
// asking and without writing anything: from the session's own segment,
// else the branch or linked worktree it runs in, else a configured ticket
// key in its branch name. Recording what it finds is the caller's job; the
// resolver only reads the index and git, so it can run inside a
// store.Append callback. See ADR 0009.
package resolve

import (
	"context"
	"errors"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/index"
)

// Source says which step of resolution found the result.
type Source string

const (
	// FromSession: the session already has a segment on an open task.
	FromSession Source = "session"
	// FromPR: an open linked pull request has this branch as its head.
	FromPR Source = "pr"
	// FromBranch: another thread on the same repo and branch is on the task.
	FromBranch Source = "branch"
	// FromWorktree: another thread in the same linked worktree is on it.
	FromWorktree Source = "worktree"
	// FromTicket: the branch names a configured ticket key; Task is the
	// open task linked to it, or nil when one should be created (Create).
	FromTicket Source = "ticket"
	// Unattached: nothing matched.
	Unattached Source = "unattached"
)

// Index is the part of the index resolution reads. *index.Index
// implements it.
type Index interface {
	SessionState(ctx context.Context, harness, session string) (index.SessionState, error)
	LatestOpenTaskByPRHead(ctx context.Context, repo, branch string) (index.Candidate, bool, error)
	LatestOpenTaskByBranch(ctx context.Context, repo, branch string) (index.Candidate, bool, error)
	LatestOpenTaskByWorktree(ctx context.Context, device, worktree string) (index.Candidate, bool, error)
	TasksByTicketKey(ctx context.Context, provider, key string) ([]index.Candidate, error)
}

var _ Index = (*index.Index)(nil)

// Input is the session to resolve and where it runs.
type Input struct {
	// Harness and Session identify the thread; empty skips the session
	// step.
	Harness string
	Session string
	// Device is this device's id; linked worktrees match only on it.
	Device string
	// Cwd is the session's working directory; empty, or outside a git
	// repository, skips every git step.
	Cwd string
	// Branch, when set, replaces the branch git reports for Cwd: a hook
	// that knows the branch it fires for (a checkout in progress). Outside
	// a repository it still names a ticket key.
	Branch string
	// Path is the thread's transcript, when the harness names it (a hook);
	// recorded in thread.seen, unused by resolution.
	Path string
	// DeferPrimaryBranch, when true (set on SessionStart), defers binding
	// via branch in a primary checkout until Stop, while keeping linked
	// worktrees and ticket-key branches eager.
	DeferPrimaryBranch bool
	// Retroactive, when true (set when resolving a deferred session on
	// Stop or a mid-session move from untasked), marks the recorded
	// segment.started retroactive when the thread has never had a segment
	// and is not explicitly detached.
	Retroactive bool
	// FollowMove, when true (set on mid-session cwd or branch moves),
	// allows a tasked session to switch to a new direct anchor (a branch
	// directly bound to another task, a linked worktree on another task,
	// or a ticket key in the branch) and allows a detached session to
	// attach to a new ticket-key branch (never to the task it detached
	// from or via generic branch/worktree).
	FollowMove bool
}

// Resolution is the outcome of Resolve.
type Resolution struct {
	Source Source
	// Via is the segment provenance (explicit, triage, ticket, branch, pr)
	// of the resolved task when known (carried from SessionState on
	// FromSession, or derived from Source).
	Via string
	// Task is the open task found; nil when unattached or when a task is
	// to be created for Ticket.
	Task *index.Task
	// Ticket is the configured ticket key found in the branch, if any,
	// whatever the source.
	Ticket *Ticket
	// Create is the title of the task to create for Ticket: set, with
	// Source FromTicket and no Task, when no open task is linked to the
	// key and [resolve] auto_create is on.
	Create string
	// Deferred is true when a primary-checkout branch match was deferred
	// until Stop (DeferPrimaryBranch was set and no ticket key matched).
	Deferred bool
	// BranchIgnored is true when the checked-out branch matched
	// [resolve] ignore_branches.
	BranchIgnored bool
	// Git is the worktree the session runs in; nil outside a repository.
	Git *gitrepo.Info
}

// Resolver resolves sessions to tasks. It never writes.
type Resolver struct {
	index      Index
	matcher    *Matcher
	autoCreate bool
	ignored    []string
	// inspect reads the git worktree a directory is in; tests replace it.
	inspect func(ctx context.Context, dir string) (gitrepo.Info, error)
}

// New returns a resolver reading ix, with the [tickets] and [resolve]
// settings of cfg. The caller syncs ix first when it needs the latest
// events.
func New(ix Index, cfg *config.Config) *Resolver {
	return &Resolver{
		index:      ix,
		matcher:    NewMatcher(cfg.Tickets.Prefixes),
		autoCreate: cfg.Resolve.AutoCreateEnabled(),
		ignored:    cfg.Resolve.IgnoredBranches(),
		inspect:    gitrepo.Inspect,
	}
}

// Resolve finds in strict order: the open task of the session's current
// segment; else the open task, latest activity first, that a thread on
// the same repo and branch (unless the branch is ignored) or in the same
// linked worktree of this device is on; else a configured ticket key in
// the branch (unless ignored) and the open task linked to it, latest
// activity first, or a task to create for it; else unattached. Closed
// tasks never match. It reads the index and git, and writes nothing.
func (r *Resolver) Resolve(ctx context.Context, in Input) (Resolution, error) {
	var res Resolution
	if in.Cwd != "" {
		info, err := r.inspect(ctx, in.Cwd)
		switch {
		case errors.Is(err, gitrepo.ErrNotRepo):
		case err != nil && info.Worktree == "":
			return Resolution{}, err
		default:
			// A repository without a name still has a branch and worktree.
			res.Git = &info
		}
	}
	if in.Branch != "" && res.Git != nil {
		res.Git.Branch = in.Branch
	}
	branch := in.Branch
	if res.Git != nil {
		branch = res.Git.Branch
	}
	if config.BranchIgnored(branch, r.ignored) {
		res.BranchIgnored = true
		branch = ""
	}
	if branch != "" {
		if t, ok := r.matcher.Find(branch); ok {
			res.Ticket = &t
		}
	}

	// 1. The session's own state.
	var (
		currentTask  *index.Task
		currentVia   string
		wasDetached  bool
		detachedFrom string
	)
	if in.Harness != "" && in.Session != "" {
		st, err := r.index.SessionState(ctx, in.Harness, in.Session)
		if err != nil {
			return Resolution{}, err
		}
		if st.Detached {
			if !in.FollowMove {
				res.Source = Unattached
				return res, nil
			}
			wasDetached = true
			detachedFrom = st.LastTaskID
		}
		if st.HasTask && !st.Task.Closed {
			if !in.FollowMove {
				res.Via = st.Via
				return res.found(FromSession, st.Task), nil
			}
			t := st.Task
			currentTask = &t
			currentVia = st.Via
		}
	}

	// 2. Direct PR head anchor, else branch or linked worktree.
	// Skipped for detached sessions even on FollowMove (ADR 0035, ADR 0037).
	deferredPrimaryBranch := false
	if res.Git != nil && !wasDetached {
		if branch != "" {
			c, ok, err := r.index.LatestOpenTaskByPRHead(ctx, res.Git.Repo, branch)
			if err != nil {
				return Resolution{}, err
			}
			if ok {
				if currentTask != nil && c.ID == currentTask.ID {
					res.Via = currentVia
					return res.found(FromSession, *currentTask), nil
				}
				res.Via = segmentVia(FromPR)
				return res.found(FromPR, c.Task), nil
			}
		}
		var best index.Candidate
		source := Unattached
		if branch != "" {
			c, ok, err := r.index.LatestOpenTaskByBranch(ctx, res.Git.Repo, branch)
			if err != nil {
				return Resolution{}, err
			}
			if ok {
				best, source = c, FromBranch
			}
		}
		// The primary checkout is shared by whatever branch is checked
		// out; only a linked worktree stands for one line of work.
		if res.Git.Linked {
			c, ok, err := r.index.LatestOpenTaskByWorktree(ctx, in.Device, res.Git.Worktree)
			if err != nil {
				return Resolution{}, err
			}
			if ok && (source == Unattached || c.Activity > best.Activity) {
				best, source = c, FromWorktree
			}
		}
		if source == FromBranch && !res.Git.Linked && in.DeferPrimaryBranch {
			// Primary-checkout branch binding is deferred until Stop;
			// fall through so an explicit ticket key in the branch still
			// binds eagerly on SessionStart.
			deferredPrimaryBranch = true
		} else if source != Unattached {
			if currentTask == nil || best.ID != currentTask.ID {
				res.Via = segmentVia(source)
				return res.found(source, best.Task), nil
			}
		}
	}

	// 3. A configured ticket key in the branch.
	if res.Ticket != nil {
		found, err := r.index.TasksByTicketKey(ctx, res.Ticket.Provider, res.Ticket.Key)
		if err != nil {
			return Resolution{}, err
		}
		var open *index.Candidate
		for i := range found {
			if !found[i].Closed {
				open = &found[i]
				break
			}
		}
		switch {
		case open != nil:
			if currentTask != nil && open.ID == currentTask.ID {
				res.Via = currentVia
				return res.found(FromSession, *currentTask), nil
			}
			if wasDetached && detachedFrom != "" && open.ID == detachedFrom {
				// Stay detached rather than re-attaching to the task we detached from.
				res.Source = Unattached
				return res, nil
			}
			res.Via = segmentVia(FromTicket)
			return res.found(FromTicket, open.Task), nil
		case r.autoCreate:
			res.Source, res.Create, res.Via = FromTicket, res.Ticket.Title(), segmentVia(FromTicket)
			return res, nil
		}
	}

	// 4. Keep current task on FollowMove when no new direct anchor matched.
	if currentTask != nil {
		res.Via = currentVia
		return res.found(FromSession, *currentTask), nil
	}

	// 5. Nothing.
	res.Source = Unattached
	res.Deferred = deferredPrimaryBranch
	return res, nil
}

func (res Resolution) found(source Source, t index.Task) Resolution {
	res.Source, res.Task = source, &t
	return res
}
