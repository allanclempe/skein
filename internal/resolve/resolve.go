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
	// Stop), marks the recorded segment.started retroactive so turn-1
	// unattached usage is adopted.
	Retroactive bool
}

// Resolution is the outcome of Resolve.
type Resolution struct {
	Source Source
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
		branch = ""
	}
	if branch != "" {
		if t, ok := r.matcher.Find(branch); ok {
			res.Ticket = &t
		}
	}

	// 1. The session's own state.
	if in.Harness != "" && in.Session != "" {
		st, err := r.index.SessionState(ctx, in.Harness, in.Session)
		if err != nil {
			return Resolution{}, err
		}
		if st.Detached {
			res.Source = Unattached
			return res, nil
		}
		if st.HasTask && !st.Task.Closed {
			return res.found(FromSession, st.Task), nil
		}
	}

	// 2. The branch or linked worktree, latest activity across both.
	deferredPrimaryBranch := false
	if res.Git != nil {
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
			return res.found(source, best.Task), nil
		}
	}

	// 3. A configured ticket key in the branch.
	if res.Ticket != nil {
		found, err := r.index.TasksByTicketKey(ctx, res.Ticket.Provider, res.Ticket.Key)
		if err != nil {
			return Resolution{}, err
		}
		for _, c := range found {
			if !c.Closed {
				return res.found(FromTicket, c.Task), nil
			}
		}
		if r.autoCreate {
			res.Source, res.Create = FromTicket, res.Ticket.Title()
			return res, nil
		}
	}

	// 4. Nothing.
	res.Source = Unattached
	res.Deferred = deferredPrimaryBranch
	return res, nil
}

func (res Resolution) found(source Source, t index.Task) Resolution {
	res.Source, res.Task = source, &t
	return res
}
