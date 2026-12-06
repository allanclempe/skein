package pr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/store"
)

// ErrRateLimited is the reason a refresh did not ask the forge while
// pr.state says its rate limit holds requests off.
var ErrRateLimited = errors.New("GitHub rate limit still in effect")

// Refresher discovers and refreshes pull requests, writing through to the
// index.
type Refresher struct {
	Home     string
	Store    *store.Store
	Index    *index.Index
	Provider Provider
	// Now returns the current time; nil uses time.Now.
	Now func() time.Time
	// Log, when not nil, receives a line for everything skipped and why.
	Log io.Writer
}

// Options choose the tasks a refresh covers. The zero value covers every
// open task.
type Options struct {
	// Task limits the refresh to this task id.
	Task string
	// All includes closed tasks.
	All bool
}

// Linked is a pull request linked by discovery.
type Linked struct {
	Task   string `json:"task"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	URL    string `json:"url,omitempty"`
}

// Refreshed is a pull request whose state, draft flag or title changed.
type Refreshed struct {
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	// Status is open, draft, merged or closed.
	Status string `json:"status"`
	Title  string `json:"title,omitempty"`
}

// Result is what a refresh found and wrote.
type Result struct {
	Linked    []Linked    `json:"linked"`
	Refreshed []Refreshed `json:"refreshed"`
	// Asked reports whether the forge was asked at all.
	Asked bool `json:"asked"`
	// Skipped is why the refresh stopped short of asking about every
	// repository (no credentials, offline, rate limited); nil otherwise.
	// It is never a failure.
	Skipped error `json:"-"`
	// Commit is the event log commit of the batch, "" when nothing was
	// written.
	Commit string `json:"event_commit,omitempty"`
}

func (r *Refresher) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Refresher) logf(format string, args ...any) {
	if r.Log != nil {
		fmt.Fprintf(r.Log, format+"\n", args...)
	}
}

// target is what one repository is asked about.
type target struct {
	// branches holds, per branch, the tasks whose threads ran on it and,
	// for each, since when: the earliest started_at of those threads, else
	// the task's creation time, zero when neither is known.
	branches map[string]map[string]time.Time
	numbers  map[int]bool // linked pull requests to refresh
}

// Refresh discovers the pull requests of the branches the covered tasks'
// threads ran on and refreshes the state of the pull requests linked to
// them, then appends, in one batch, a pr.linked for every pull request
// newly found for a task and a pr.refreshed for every one whose state,
// draft flag or title differs from the folded one. It never links a pull
// request to a task it was unlinked from, links a merged or closed one only
// when it was opened once the task's work on the branch had started, skips
// main, master and the default branch, and does not ask about pull
// requests already merged. Missing credentials, network failures and rate
// limits end it early with Result.Skipped set and no error; the error is
// for local failures only.
func (r *Refresher) Refresh(ctx context.Context, opts Options) (Result, error) {
	res := Result{Linked: []Linked{}, Refreshed: []Refreshed{}}
	if _, err := r.Index.Sync(ctx, r.Store); err != nil {
		return res, err
	}
	targets, err := r.targets(ctx, opts)
	if err != nil {
		return res, err
	}
	if len(targets) == 0 {
		r.logf("nothing to ask %s about", r.Provider.Name())
		return res, nil
	}

	st, _ := LoadState(r.Home) // an unreadable state is started afresh
	now := r.now()
	if st.RateLimited(now) {
		res.Skipped = ErrRateLimited
		r.logf("skipped: %v until %s", ErrRateLimited, st.RateLimitedUntil.Local().Format(time.RFC3339))
		return res, nil
	}
	st.LastAttemptAt, st.LastError = now, ""
	res.Asked = true

	answers := map[string]Answer{}
	for _, repo := range slices.Sorted(maps.Keys(targets)) {
		t := targets[repo]
		q := Query{Repo: repo, Branches: slices.Sorted(maps.Keys(t.branches)), Numbers: slices.Sorted(maps.Keys(t.numbers))}
		ans, err := r.Provider.Fetch(ctx, q)
		if errors.Is(err, ErrRepoNotFound) {
			r.logf("%s: not found with these credentials", repo)
			continue
		}
		if err != nil {
			res.Skipped = err
			var rl *RateLimitError
			if errors.As(err, &rl) {
				st.RateLimitedUntil = rl.Reset
			}
			r.logf("%s: stopped: %v", repo, err)
			break
		}
		answers[repo] = ans
	}
	if res.Skipped != nil {
		st.LastError = res.Skipped.Error()
	}
	_ = SaveState(r.Home, st) // bookkeeping never fails a refresh

	if len(answers) == 0 {
		return res, nil
	}
	return r.write(ctx, targets, answers, res)
}

// targets collects, per repository, the branches of the covered tasks'
// threads and their linked pull requests that are not merged.
func (r *Refresher) targets(ctx context.Context, opts Options) (map[string]*target, error) {
	tasks, err := r.Index.Tasks(ctx)
	if err != nil {
		return nil, err
	}
	covered := map[string]bool{}
	created := map[string]time.Time{}
	for _, t := range tasks {
		if (opts.Task == "" || t.ID == opts.Task) && (!t.Closed || opts.All || opts.Task != "") {
			covered[t.ID] = true
			if ts, err := hlc.Parse(t.CreatedHLC); err == nil {
				created[t.ID] = time.UnixMilli(ts.WallMs)
			}
		}
	}
	out := map[string]*target{}
	get := func(repo string) *target {
		t := out[repo]
		if t == nil {
			t = &target{branches: map[string]map[string]time.Time{}, numbers: map[int]bool{}}
			out[repo] = t
		}
		return t
	}

	threads, err := r.Index.Threads(ctx, index.ThreadFilter{Dismissed: true})
	if err != nil {
		return nil, err
	}
	origins := map[string]string{} // cwd -> repo from its origin remote
	for _, th := range threads {
		if !covered[th.Task] || th.Branch == "" {
			continue
		}
		repo := th.Repo
		if repo == "" {
			repo = r.originRepo(ctx, th.Cwd, origins)
		}
		if !r.Provider.Supports(repo) {
			continue
		}
		if th.Branch == "main" || th.Branch == "master" {
			r.logf("%s: skipped branch %s", repo, th.Branch)
			continue
		}
		t := get(repo)
		if t.branches[th.Branch] == nil {
			t.branches[th.Branch] = map[string]time.Time{}
		}
		since, ok := t.branches[th.Branch][th.Task]
		if !ok || (!th.StartedAt.IsZero() && (since.IsZero() || th.StartedAt.Before(since))) {
			since = th.StartedAt
		}
		t.branches[th.Branch][th.Task] = since
	}
	for _, t := range out {
		for _, tasks := range t.branches {
			for id, since := range tasks {
				if since.IsZero() {
					tasks[id] = created[id]
				}
			}
		}
	}

	for _, id := range slices.Sorted(maps.Keys(covered)) {
		links, err := r.Index.PRLinks(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, l := range links {
			if l.Provider != r.Provider.Name() || !r.Provider.Supports(l.Repo) || l.State == event.PRMerged {
				continue
			}
			get(l.Repo).numbers[l.Number] = true
		}
	}
	return out, nil
}

// originRepo names the repository a thread ran in from the origin remote
// of its working directory, for threads seen without a repo; "" when it has
// none or the directory is gone.
func (r *Refresher) originRepo(ctx context.Context, cwd string, cache map[string]string) string {
	if cwd == "" {
		return ""
	}
	if repo, ok := cache[cwd]; ok {
		return repo
	}
	repo := ""
	if fi, err := os.Stat(cwd); err == nil && fi.IsDir() {
		if u, err := gitrepo.Git(ctx, cwd, "remote", "get-url", "origin"); err == nil {
			repo, _ = gitrepo.NormalizeRemote(u)
		}
	}
	cache[cwd] = repo
	return repo
}

// write appends what the answers change, under the store lock after
// folding what others appended, so concurrent refreshes write each link
// and each state change once.
func (r *Refresher) write(ctx context.Context, targets map[string]*target, answers map[string]Answer, res Result) (Result, error) {
	provider := r.Provider.Name()
	batch, err := r.Store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		res.Linked, res.Refreshed = []Linked{}, []Refreshed{}
		if _, err := r.Index.SyncLocked(ctx, r.Store, clock); err != nil {
			return nil, err
		}
		history, err := r.Index.PRLinkHistory(ctx)
		if err != nil {
			return nil, err
		}
		var events []event.Event
		for _, repo := range slices.Sorted(maps.Keys(answers)) {
			ans, t := answers[repo], targets[repo]
			observed := map[int]PullRequest{}
			for _, b := range slices.Sorted(maps.Keys(t.branches)) {
				if b == ans.DefaultBranch {
					r.logf("%s: skipped default branch %s", repo, b)
					continue
				}
				for _, p := range ans.ByBranch[b] {
					observed[p.Number] = p
					for _, task := range slices.Sorted(maps.Keys(t.branches[b])) {
						since := t.branches[b][task]
						key := index.PRLinkKey{Task: task, Provider: provider, Repo: repo, Number: p.Number}
						if active, ok := history[key]; ok {
							if !active {
								r.logf("%s#%d: not linked to %s again, it was unlinked", repo, p.Number, task)
							}
							continue
						}
						if p.State != event.PROpen && (since.IsZero() || p.CreatedAt.IsZero() || p.CreatedAt.Before(since)) {
							r.logf("%s#%d: not linked to %s, %s and opened before its work on %s started", repo, p.Number, task, p.State, b)
							continue
						}
						history[key] = true
						e, err := event.New(clock, event.PRLinked, task, event.PRLinkedData{Provider: provider, Repo: repo, Number: p.Number, URL: p.URL})
						if err != nil {
							return nil, err
						}
						events = append(events, e)
						res.Linked = append(res.Linked, Linked{Task: task, Repo: repo, Number: p.Number, URL: p.URL})
					}
				}
			}
			for n, p := range ans.ByNumber {
				observed[n] = p
			}
			for _, n := range slices.Sorted(maps.Keys(observed)) {
				p := observed[n]
				if !activeLink(history, provider, repo, n) {
					continue
				}
				folded, _, err := r.Index.PullRequest(ctx, provider, repo, n)
				if err != nil {
					return nil, err
				}
				draft := p.Draft && p.State == event.PROpen
				headUnchanged := p.Branch == "" || folded.Head == p.Branch
				if folded.State == p.State && folded.Draft == draft && folded.Title == p.Title && headUnchanged {
					continue
				}
				data := event.PRRefreshedData{Provider: provider, Repo: repo, Number: n, State: p.State, Draft: draft, Title: p.Title, Head: p.Branch}
				e, err := event.New(clock, event.PRRefreshed, linkedTask(history, provider, repo, n), data)
				if err != nil {
					return nil, err
				}
				events = append(events, e)
				res.Refreshed = append(res.Refreshed, Refreshed{Repo: repo, Number: n, Status: index.PRStatus(p.State, draft), Title: p.Title})
			}
		}
		return events, nil
	})
	if err != nil {
		return res, err
	}
	res.Commit = batch.Commit
	if len(batch.Events) > 0 {
		if _, err := r.Index.Sync(ctx, r.Store); err != nil {
			return res, fmt.Errorf("events written, but the index was not updated (run skein reindex): %w", err)
		}
	}
	return res, nil
}

// activeLink reports whether any task has an active link to the pull
// request.
func activeLink(history map[index.PRLinkKey]bool, provider, repo string, number int) bool {
	return linkedTask(history, provider, repo, number) != ""
}

// linkedTask returns the smallest id of a task with an active link to the
// pull request, the task a pr.refreshed envelope names; "" when none has.
func linkedTask(history map[index.PRLinkKey]bool, provider, repo string, number int) string {
	task := ""
	for k, active := range history {
		if active && k.Provider == provider && k.Repo == repo && k.Number == number && (task == "" || k.Task < task) {
			task = k.Task
		}
	}
	return task
}
