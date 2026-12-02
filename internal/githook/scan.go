// Package githook links commits to tasks by their Skein-Task trailers: from
// the commit just made (the post-commit hook) or from a repository's history
// (skein commits scan). It reads commits with git, resolves each trailer to
// a task and appends the commit.linked events that are missing, in one batch
// (ADR 0021). The commit-msg hook adds the trailer to a commit being made,
// and the installer sets up both hooks in one repository, opt-in (ADR
// 0022). It never rewrites history.
package githook

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/taskid"
)

// TrailerKey is the commit trailer that names a task.
const TrailerKey = "Skein-Task"

// Commit is a commit and the values of its Skein-Task trailers, in order.
type Commit struct {
	SHA    string
	Values []string
}

// trailerFormat prints a commit's id, NUL, then its Skein-Task trailer
// values, unfolded and separated by \x1f.
const trailerFormat = "%H%x00%(trailers:key=" + TrailerKey + ",valueonly=true,unfold=true,separator=%x1f)"

// ReadHead returns HEAD's commit and its trailer values, which are none
// when it has no Skein-Task trailer.
func ReadHead(ctx context.Context, repoDir string) (Commit, error) {
	out, err := gitrepo.Git(ctx, repoDir, "log", "-1", "--format="+trailerFormat, "HEAD", "--")
	if err != nil {
		return Commit{}, err
	}
	c, ok := parseCommit(out)
	if !ok {
		return Commit{}, fmt.Errorf("git log printed no commit for HEAD in %s", repoDir)
	}
	return c, nil
}

// ScanOptions selects the history ReadHistory reads.
type ScanOptions struct {
	// All reads every ref (git log --all) instead of HEAD's history.
	All bool
	// Since keeps commits more recent than this date, in any form git log
	// --since reads ("2026-11-01", "2 weeks ago"); "" for all of them.
	Since string
}

// ReadHistory returns the commits in HEAD's history, or every ref's with
// opts.All, that carry at least one Skein-Task trailer, newest first.
func ReadHistory(ctx context.Context, repoDir string, opts ScanOptions) ([]Commit, error) {
	args := []string{"log", "--regexp-ignore-case", "--grep=^" + TrailerKey + ":", "--format=" + trailerFormat + "%x1e"}
	if opts.Since != "" {
		args = append(args, "--since="+opts.Since)
	}
	if opts.All {
		args = append(args, "--all")
	} else {
		args = append(args, "HEAD")
	}
	out, err := gitrepo.Git(ctx, repoDir, append(args, "--")...)
	if err != nil {
		return nil, err
	}
	var commits []Commit
	for _, rec := range strings.Split(out, "\x1e") {
		// --grep matches the line anywhere in the message, so a commit
		// that only mentions it outside the trailer block has no value.
		if c, ok := parseCommit(rec); ok && len(c.Values) > 0 {
			commits = append(commits, c)
		}
	}
	return commits, nil
}

// parseCommit reads one record of trailerFormat. Each value is trimmed and
// cut at its first space, so a note after the id is ignored; empty and
// repeated values are dropped.
func parseCommit(rec string) (Commit, bool) {
	sha, values, ok := strings.Cut(strings.TrimSpace(rec), "\x00")
	sha = strings.ToLower(strings.TrimSpace(sha))
	if !ok || sha == "" {
		return Commit{}, false
	}
	c := Commit{SHA: sha}
	for _, v := range strings.Split(values, "\x1f") {
		f := strings.Fields(v)
		if len(f) == 0 || slices.Contains(c.Values, f[0]) {
			continue
		}
		c.Values = append(c.Values, f[0])
	}
	return c, true
}

// Linker appends commit.linked events for trailers, writing through to the
// index.
type Linker struct {
	Store *store.Store
	Index *index.Index
}

// Link is a commit linked to a task.
type Link struct {
	Task    string `json:"task"`
	ShortID string `json:"short_id"`
	Title   string `json:"title"`
	SHA     string `json:"sha"`
}

// Skipped is a trailer value that names no task, or several.
type Skipped struct {
	SHA    string `json:"sha"`
	Value  string `json:"value"`
	Reason string `json:"reason"`
}

// Result is what a scan or the post-commit hook found and wrote.
type Result struct {
	// Repo is the canonical repo id of the repository read.
	Repo string `json:"repo"`
	// Commits is how many commits carry a Skein-Task trailer.
	Commits int `json:"commits"`
	// Linked are the links written now, in the order of the commits.
	Linked []Link `json:"linked"`
	// AlreadyLinked counts (task, commit) pairs linked already.
	AlreadyLinked int `json:"already_linked"`
	// Unlinked counts (task, commit) pairs that were linked and then
	// unlinked, so are left unlinked.
	Unlinked int `json:"unlinked"`
	// Skipped are the trailer values that resolve to no single task.
	Skipped []Skipped `json:"skipped"`
	// Commit is the event log commit of the batch, "" when nothing was
	// written.
	Commit string `json:"event_commit,omitempty"`
}

// LinkHead links HEAD of the repository repoDir is in to the tasks its
// Skein-Task trailers name. A commit without one writes nothing and opens
// nothing beyond git.
func (l *Linker) LinkHead(ctx context.Context, repoDir string) (Result, error) {
	c, err := ReadHead(ctx, repoDir)
	if err != nil {
		return emptyResult(""), err
	}
	return l.LinkCommit(ctx, repoDir, c)
}

// LinkCommit links c, a commit of the repository repoDir is in, to the
// tasks its trailer values name. Without values it writes nothing and opens
// nothing beyond git.
func (l *Linker) LinkCommit(ctx context.Context, repoDir string, c Commit) (Result, error) {
	if len(c.Values) == 0 {
		return emptyResult(""), nil
	}
	repo, err := repoOf(ctx, repoDir)
	if err != nil {
		return emptyResult(""), err
	}
	return l.link(ctx, repo, []Commit{c})
}

// ScanHistory links every commit ReadHistory finds to the tasks its
// trailers name, in one batch.
func (l *Linker) ScanHistory(ctx context.Context, repoDir string, opts ScanOptions) (Result, error) {
	repo, err := repoOf(ctx, repoDir)
	if err != nil {
		return emptyResult(""), err
	}
	commits, err := ReadHistory(ctx, repoDir, opts)
	if err != nil {
		return emptyResult(repo), err
	}
	return l.link(ctx, repo, commits)
}

func repoOf(ctx context.Context, dir string) (string, error) {
	info, err := gitrepo.Inspect(ctx, dir)
	if err != nil {
		return "", err
	}
	return info.Repo, nil
}

func emptyResult(repo string) Result {
	return Result{Repo: repo, Linked: []Link{}, Skipped: []Skipped{}}
}

// link appends a commit.linked for every (task, commit) the trailers of
// commits name that was never linked in repo, under the store lock after
// folding what others appended, so concurrent hooks and scans write each
// link once, and an unlinked commit is never linked again.
func (l *Linker) link(ctx context.Context, repo string, commits []Commit) (Result, error) {
	var res Result
	batch, err := l.Store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		res = emptyResult(repo)
		res.Commits = len(commits)
		if _, err := l.Index.SyncLocked(ctx, l.Store, clock); err != nil {
			return nil, err
		}
		tasks, err := l.Index.Tasks(ctx)
		if err != nil {
			return nil, err
		}
		ids := make([]string, len(tasks))
		titles := make(map[string]string, len(tasks))
		for i, t := range tasks {
			ids[i], titles[t.ID] = t.ID, t.Title
		}
		short := taskid.Shorten(ids)
		history, err := l.Index.CommitLinkHistory(ctx, repo)
		if err != nil {
			return nil, err
		}

		var events []event.Event
		for _, c := range commits {
			for _, v := range c.Values {
				id, err := taskid.Resolve(v, ids)
				if err != nil {
					res.Skipped = append(res.Skipped, Skipped{SHA: c.SHA, Value: v, Reason: reason(err)})
					continue
				}
				key := index.CommitKey{Task: id, SHA: c.SHA}
				if active, ok := history[key]; ok {
					if active {
						res.AlreadyLinked++
					} else {
						res.Unlinked++
					}
					continue
				}
				history[key] = true
				e, err := event.New(clock, event.CommitLinked, id, event.CommitLinkedData{Repo: repo, SHA: c.SHA})
				if err != nil {
					return nil, err
				}
				events = append(events, e)
				res.Linked = append(res.Linked, Link{Task: id, ShortID: short[id], Title: titles[id], SHA: c.SHA})
			}
		}
		return events, nil
	})
	if err != nil {
		return emptyResult(repo), err
	}
	res.Commit = batch.Commit
	if len(batch.Events) > 0 {
		if _, err := l.Index.Sync(ctx, l.Store); err != nil {
			return res, fmt.Errorf("events written, but the index was not updated (run skein reindex): %w", err)
		}
	}
	return res, nil
}

// reason says in a few words why a trailer value names no single task.
func reason(err error) string {
	var amb *taskid.AmbiguousError
	switch {
	case errors.As(err, &amb):
		return fmt.Sprintf("matches %d tasks", len(amb.Matches))
	case errors.Is(err, taskid.ErrNotFound):
		return "no such task"
	default:
		return err.Error()
	}
}
