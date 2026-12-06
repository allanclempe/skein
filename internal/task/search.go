package task

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/index"
)

// SearchScope selects which kind of items Service.Search returns.
type SearchScope string

const (
	// ScopeAll returns matching tasks and unattached threads (the default).
	ScopeAll SearchScope = ""
	// ScopeTasks returns matching tasks only.
	ScopeTasks SearchScope = "tasks"
	// ScopeThreads returns every matching thread flat, attached or unattached.
	ScopeThreads SearchScope = "threads"
	// ScopeUnattached returns matching unattached threads only.
	ScopeUnattached SearchScope = "unattached"
)

// ParseSearchScope validates s, accepting "", "all", "tasks", "threads" or
// "unattached".
func ParseSearchScope(s string) (SearchScope, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "all":
		return ScopeAll, nil
	case "tasks":
		return ScopeTasks, nil
	case "threads":
		return ScopeThreads, nil
	case "unattached":
		return ScopeUnattached, nil
	default:
		return "", &InvalidScopeError{Value: s}
	}
}

// InvalidScopeError reports an unrecognized SearchScope.
type InvalidScopeError struct{ Value string }

func (e *InvalidScopeError) Error() string {
	return "invalid scope " + e.Value + ": use all, tasks, threads or unattached"
}

// SearchOptions filter and limit unified search (ADR 0033).
type SearchOptions struct {
	// Query is free-text FTS5 query; empty browses recent work newest first.
	Query string
	// Scope chooses tasks + unattached threads (default), tasks, flat
	// threads, or unattached threads only.
	Scope SearchScope
	// Status filters tasks (Open by default, Closed or All). When Closed in
	// ScopeAll, only closed tasks are returned (unattached threads are skipped).
	// In ScopeThreads, Closed keeps threads of closed tasks while Open and All
	// include every thread so past sessions stay findable after their task closes.
	Status Status
	// IncludeDismissed includes dismissed threads (hidden by default).
	IncludeDismissed bool
	// Harness filters threads (and restricts tasks to those with a thread
	// on that harness).
	Harness string
	// Repo filters threads by case-insensitive substring on Repo (or Cwd
	// when outside a git repository).
	Repo string
	// Branch filters threads by exact branch name or glob (config.MatchBranch).
	Branch string
	// Limit caps returned hits; 0 uses index.DefaultSearchLimit (20).
	Limit int
}

// SearchResult is the structured output of Service.Search (`skein find --json`).
type SearchResult struct {
	Query   string      `json:"query,omitempty"`
	Scope   string      `json:"scope"`
	Results []SearchHit `json:"results"`
}

// SearchHit is one ranked result: either a task (Kind == "task") or a
// standalone thread (Kind == "thread").
type SearchHit struct {
	Kind string `json:"kind"`
	// MatchedBy names which search surfaces matched ("task", "summary",
	// "title", "prompt"); omitted when browsing without a query.
	MatchedBy []string     `json:"matched_by,omitempty"`
	Task      *FoundTask   `json:"task,omitempty"`
	Thread    *FoundThread `json:"thread,omitempty"`
}

// FoundTask is a task search hit with its tickets, cost, and top threads.
type FoundTask struct {
	Task
	State   string        `json:"state"`
	Tickets []string      `json:"tickets"`
	Cost    Spend         `json:"cost"`
	Threads []FoundThread `json:"threads"`
}

// FoundThread is a thread search hit (either standalone or nested under a
// FoundTask) with its computed title, optional current task badge, best
// matched prompt snippet, cost, and resume command.
type FoundThread struct {
	Thread
	// Task is the thread's current task when attached; set on flat thread
	// hits, omitted when nested inside FoundTask.Threads.
	Task *TaskRef `json:"task,omitempty"`
	// MatchedPrompt is the redacted user prompt snippet that best matched
	// the query, when a local prompt matched.
	MatchedPrompt string `json:"matched_prompt,omitempty"`
}

// TaskRef identifies a task attached to a thread.
type TaskRef struct {
	ID      string `json:"id"`
	ShortID string `json:"short_id"`
	Title   string `json:"title"`
}

const searchTaskThreads = 3

// Search searches tasks, unattached threads, and (when enabled) local
// redacted prompts in one ranked pass, or lists recent work newest first
// when opts.Query is empty (ADR 0033).
func (s *Service) Search(ctx context.Context, opts SearchOptions) (SearchResult, error) {
	scope, err := ParseSearchScope(string(opts.Scope))
	if err != nil {
		return SearchResult{}, err
	}
	if opts.Branch != "" {
		if err := config.ValidateGlobPattern(opts.Branch); err != nil {
			return SearchResult{}, fmt.Errorf("invalid branch pattern %q: %w", opts.Branch, err)
		}
	}
	if err := s.Sync(ctx); err != nil {
		return SearchResult{}, err
	}
	query := strings.TrimSpace(opts.Query)
	limit := opts.Limit
	if limit <= 0 {
		limit = index.DefaultSearchLimit
	}
	scopeName := string(scope)
	if scopeName == "" {
		scopeName = "all"
	}
	out := SearchResult{Query: query, Scope: scopeName, Results: []SearchHit{}}

	allTasks, names, err := s.all(ctx)
	if err != nil {
		return SearchResult{}, err
	}
	taskByID := make(map[string]index.Task, len(allTasks))
	for _, t := range allTasks {
		taskByID[t.ID] = t
	}
	allThreads, err := s.index.Threads(ctx, index.ThreadFilter{Dismissed: true})
	if err != nil {
		return SearchResult{}, err
	}
	threadByKey := make(map[index.ThreadKey]index.Thread, len(allThreads))
	for _, th := range allThreads {
		threadByKey[index.ThreadKey{Harness: th.Harness, Session: th.Session}] = th
	}
	segTasks, err := s.index.SegmentTasks(ctx)
	if err != nil {
		return SearchResult{}, err
	}

	// Build threads per task from segTasks + threadByKey, newest first.
	threadsOfTask := map[string][]index.Thread{}
	for k, tids := range segTasks {
		th, ok := threadByKey[k]
		if !ok {
			th = index.Thread{Harness: k.Harness, Session: k.Session}
		}
		for _, tid := range tids {
			threadsOfTask[tid] = append(threadsOfTask[tid], th)
		}
	}
	for tid := range threadsOfTask {
		slices.SortFunc(threadsOfTask[tid], compareThreadsNewest)
	}

	hasThreadFilter := opts.Harness != "" || opts.Repo != "" || opts.Branch != ""
	matchThreadFilter := func(th index.Thread) bool {
		if opts.Harness != "" && !strings.EqualFold(th.Harness, opts.Harness) {
			return false
		}
		if opts.Repo != "" {
			hay := th.Repo
			if hay == "" {
				hay = th.Cwd
			}
			if !strings.Contains(strings.ToLower(hay), strings.ToLower(opts.Repo)) {
				return false
			}
		}
		if opts.Branch != "" && !config.MatchBranch(opts.Branch, th.Branch) {
			return false
		}
		return true
	}
	keepTaskStatus := func(t index.Task) bool {
		switch opts.Status {
		case Closed:
			return t.Closed
		case All:
			return true
		default:
			return !t.Closed
		}
	}
	isUnattached := func(k index.ThreadKey) bool {
		return len(segTasks[k]) == 0
	}
	eligibleThreads := func(taskID string) []index.Thread {
		ths := threadsOfTask[taskID]
		if !hasThreadFilter {
			return ths
		}
		var out []index.Thread
		for _, th := range ths {
			if matchThreadFilter(th) {
				out = append(out, th)
			}
		}
		return out
	}
	taskEligible := func(t index.Task) bool {
		if !keepTaskStatus(t) {
			return false
		}
		return !hasThreadFilter || len(eligibleThreads(t.ID)) > 0
	}
	taskRecency := func(t index.Task) time.Time {
		var latest time.Time
		if created := toTask(t, names).CreatedAt; created != nil {
			latest = *created
		}
		for _, th := range threadsOfTask[t.ID] {
			if th.StartedAt.After(latest) {
				latest = th.StartedAt
			}
		}
		return latest
	}

	includeTasks := scope == ScopeAll || scope == ScopeTasks
	includeThreads := (scope == ScopeAll && opts.Status != Closed) ||
		scope == ScopeThreads ||
		(scope == ScopeUnattached && opts.Status != Closed)

	threadEligible := func(th index.Thread) bool {
		k := index.ThreadKey{Harness: th.Harness, Session: th.Session}
		if th.Dismissed && !opts.IncludeDismissed {
			return false
		}
		if !matchThreadFilter(th) {
			return false
		}
		if (scope == ScopeAll || scope == ScopeUnattached) && !isUnattached(k) {
			return false
		}
		if scope == ScopeThreads && opts.Status == Closed {
			if th.Task == "" {
				return false
			}
			if t, ok := taskByID[th.Task]; !ok || !t.Closed {
				return false
			}
		}
		return true
	}

	// Lazy per-thread local lookup cache so we never scan the whole
	// thread_local table (with every prompt JSON) when only a few rows are
	// needed.
	localCache := map[index.ThreadKey]index.ThreadLocal{}
	localOf := func(k index.ThreadKey) (index.ThreadLocal, error) {
		if l, ok := localCache[k]; ok {
			return l, nil
		}
		l, _, err := s.index.ThreadLocalOf(ctx, k.Harness, k.Session)
		if err != nil {
			return index.ThreadLocal{}, err
		}
		localCache[k] = l
		return l, nil
	}

	// Lightweight candidates ranked and truncated to limit BEFORE hydrating
	// tickets, costs, titles, and resume commands.
	type candidate struct {
		score          float64
		recency        time.Time
		kindOrd        int // 0 = task, 1 = thread
		tieKey         string
		taskID         string
		threadKey      index.ThreadKey
		matchedBy      []string
		matchedThreads map[index.ThreadKey]string
		snippet        string
	}
	var candidates []candidate

	var summaries map[index.ThreadKey]string
	loadSummaries := func() error {
		if summaries != nil {
			return nil
		}
		var err error
		summaries, err = s.index.Summaries(ctx)
		return err
	}

	if query == "" {
		// Browse recent work newest first.
		if includeTasks {
			for _, t := range allTasks {
				if !taskEligible(t) {
					continue
				}
				candidates = append(candidates, candidate{
					recency: taskRecency(t),
					kindOrd: 0,
					tieKey:  t.ID,
					taskID:  t.ID,
				})
			}
		}
		if includeThreads {
			for _, th := range allThreads {
				if !threadEligible(th) {
					continue
				}
				k := index.ThreadKey{Harness: th.Harness, Session: th.Session}
				candidates = append(candidates, candidate{
					recency:   th.StartedAt,
					kindOrd:   1,
					tieKey:    th.Harness + "\x00" + th.Session,
					threadKey: k,
				})
			}
		}
		slices.SortFunc(candidates, func(a, b candidate) int {
			if a.recency.After(b.recency) {
				return -1
			}
			if b.recency.After(a.recency) {
				return 1
			}
			if a.kindOrd != b.kindOrd {
				return a.kindOrd - b.kindOrd
			}
			return strings.Compare(b.tieKey, a.tieKey)
		})
	} else {
		// Search mode across tasks_fts, threads_fts, and local prompts_fts.
		ftsHits, err := s.index.Search(ctx, query, searchLimit)
		if err != nil {
			return SearchResult{}, err
		}
		promptHits, err := s.index.SearchPrompts(ctx, query, searchLimit, s.indexPromptsEnabled())
		if err != nil {
			return SearchResult{}, err
		}

		// Classify each local prompt/title hit and pick its best prompt snippet.
		type promptMatch struct {
			score   float64
			snippet string
			sources map[string]bool
		}
		promptMatches := map[index.ThreadKey]*promptMatch{}
		for _, ph := range promptHits {
			k := index.ThreadKey{Harness: ph.Harness, Session: ph.Session}
			loc, err := localOf(k)
			if err != nil {
				return SearchResult{}, err
			}
			sources := map[string]bool{}
			snippet := ""
			if s.indexPromptsEnabled() {
				if sn := bestMatchedPrompt(loc.Prompts, query); sn != "" {
					snippet = sn
					sources["prompt"] = true
				}
			}
			if loc.Title != "" && bestMatchedPrompt([]string{loc.Title}, query) != "" {
				sources["title"] = true
			}
			if len(sources) == 0 {
				if s.indexPromptsEnabled() && len(loc.Prompts) > 0 {
					sources["prompt"] = true
				} else {
					sources["title"] = true
				}
			}
			promptMatches[k] = &promptMatch{score: ph.Score, snippet: snippet, sources: sources}
		}

		if includeTasks {
			type taskMatch struct {
				score          float64
				sources        map[string]bool
				matchedThreads map[index.ThreadKey]string
			}
			tMatches := map[string]*taskMatch{}
			addTask := func(id string, score float64, src string) *taskMatch {
				m, ok := tMatches[id]
				if !ok {
					m = &taskMatch{score: score, sources: map[string]bool{}, matchedThreads: map[index.ThreadKey]string{}}
					tMatches[id] = m
				} else if score < m.score {
					m.score = score
				}
				m.sources[src] = true
				return m
			}
			for _, h := range ftsHits {
				if h.Task != "" {
					addTask(h.Task, h.Score, "task")
				}
			}
			for k, pm := range promptMatches {
				if hasThreadFilter {
					th, ok := threadByKey[k]
					if !ok || !matchThreadFilter(th) {
						continue
					}
				}
				for _, tid := range segTasks[k] {
					for src := range pm.sources {
						m := addTask(tid, pm.score, src)
						m.matchedThreads[k] = pm.snippet
					}
				}
			}
			for tid, tm := range tMatches {
				t, ok := taskByID[tid]
				if !ok || !taskEligible(t) {
					continue
				}
				candidates = append(candidates, candidate{
					score:          tm.score,
					recency:        taskRecency(t),
					kindOrd:        0,
					tieKey:         t.ID,
					taskID:         t.ID,
					matchedBy:      orderedSources(tm.sources),
					matchedThreads: tm.matchedThreads,
				})
			}
		}

		if includeThreads {
			if scope == ScopeThreads && len(ftsHits) > 0 {
				if err := loadSummaries(); err != nil {
					return SearchResult{}, err
				}
			}
			type threadMatch struct {
				score   float64
				sources map[string]bool
				snippet string
			}
			thMatches := map[index.ThreadKey]*threadMatch{}
			addThread := func(k index.ThreadKey, score float64, src, snippet string) {
				m, ok := thMatches[k]
				if !ok {
					m = &threadMatch{score: score, sources: map[string]bool{}, snippet: snippet}
					thMatches[k] = m
				} else {
					if score < m.score {
						m.score = score
					}
					if m.snippet == "" && snippet != "" {
						m.snippet = snippet
					}
				}
				m.sources[src] = true
			}
			for _, h := range ftsHits {
				if h.Task == "" {
					addThread(index.ThreadKey{Harness: h.Harness, Session: h.Session}, h.Score, "summary", "")
				} else if scope == ScopeThreads {
					// In flat thread mode, surface matching threads of matched tasks:
					// prefer threads whose own summary matched, else every thread on the task
					// (e.g. searching by ticket key BLA-733).
					ths := threadsOfTask[h.Task]
					var sumMatched []index.Thread
					for _, th := range ths {
						k := index.ThreadKey{Harness: th.Harness, Session: th.Session}
						if summaries[k] != "" && bestMatchedPrompt([]string{summaries[k]}, query) != "" {
							sumMatched = append(sumMatched, th)
						}
					}
					if len(sumMatched) > 0 {
						for _, th := range sumMatched {
							addThread(index.ThreadKey{Harness: th.Harness, Session: th.Session}, h.Score, "summary", "")
						}
					} else {
						for _, th := range ths {
							addThread(index.ThreadKey{Harness: th.Harness, Session: th.Session}, h.Score, "task", "")
						}
					}
				}
			}
			for k, pm := range promptMatches {
				for src := range pm.sources {
					addThread(k, pm.score, src, pm.snippet)
				}
			}
			for k, tm := range thMatches {
				th, ok := threadByKey[k]
				if !ok || !threadEligible(th) {
					continue
				}
				candidates = append(candidates, candidate{
					score:     tm.score,
					recency:   th.StartedAt,
					kindOrd:   1,
					tieKey:    th.Harness + "\x00" + th.Session,
					threadKey: k,
					matchedBy: orderedSources(tm.sources),
					snippet:   tm.snippet,
				})
			}
		}

		slices.SortFunc(candidates, func(a, b candidate) int {
			if a.score < b.score {
				return -1
			}
			if a.score > b.score {
				return 1
			}
			if a.kindOrd != b.kindOrd {
				return a.kindOrd - b.kindOrd
			}
			if a.recency.After(b.recency) {
				return -1
			}
			if b.recency.After(a.recency) {
				return 1
			}
			return strings.Compare(a.tieKey, b.tieKey)
		})
	}

	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	if len(candidates) == 0 {
		return out, nil
	}

	// Hydrate summaries, costs, tickets, and local titles only for the
	// surviving candidates.
	if err := loadSummaries(); err != nil {
		return SearchResult{}, err
	}
	usageRows, err := s.usage(ctx, index.UsageFilter{})
	if err != nil {
		return SearchResult{}, err
	}
	taskCosts := sumBy(usageRows, func(r pricedRow) string { return r.Task })
	threadCosts := sumBy(usageRows, threadKey)
	taskThreadCosts := map[string]map[string]Spend{}
	for _, r := range usageRows {
		if r.Task == "" {
			continue
		}
		if taskThreadCosts[r.Task] == nil {
			taskThreadCosts[r.Task] = map[string]Spend{}
		}
		tk := threadKey(r)
		sp := taskThreadCosts[r.Task][tk]
		sp.Add(r.Spend)
		taskThreadCosts[r.Task][tk] = sp
	}

	makeFoundThread := func(th index.Thread, forTask string, includeTaskRef bool, matchedPrompt string) (FoundThread, error) {
		k := index.ThreadKey{Harness: th.Harness, Session: th.Session}
		loc, err := localOf(k)
		if err != nil {
			return FoundThread{}, err
		}
		currentTask := forTask
		if includeTaskRef {
			currentTask = th.Task
		}
		built := s.buildThread(th, currentTask, summaries[k], loc)
		if forTask != "" {
			built.Cost = taskThreadCosts[forTask][th.Harness+"\x00"+th.Session]
		} else {
			built.Cost = threadCosts[th.Harness+"\x00"+th.Session]
		}
		ft := FoundThread{Thread: built, MatchedPrompt: matchedPrompt}
		if includeTaskRef && th.Task != "" {
			if t, ok := taskByID[th.Task]; ok {
				ft.Task = &TaskRef{ID: t.ID, ShortID: names.short[t.ID], Title: t.Title}
			}
		}
		return ft, nil
	}

	for _, c := range candidates {
		if c.kindOrd == 0 {
			t := taskByID[c.taskID]
			tickets, err := s.Tickets(ctx, t.ID)
			if err != nil {
				return SearchResult{}, err
			}
			if tickets == nil {
				tickets = []string{}
			}
			eligible := eligibleThreads(t.ID)
			var promoted, rest []index.Thread
			for _, th := range eligible {
				k := index.ThreadKey{Harness: th.Harness, Session: th.Session}
				if _, ok := c.matchedThreads[k]; ok {
					promoted = append(promoted, th)
				} else {
					rest = append(rest, th)
				}
			}
			ordered := append(promoted, rest...)
			maxThreads := max(searchTaskThreads, len(promoted))
			if len(ordered) > maxThreads {
				ordered = ordered[:maxThreads]
			}
			fts := make([]FoundThread, 0, len(ordered))
			for _, th := range ordered {
				k := index.ThreadKey{Harness: th.Harness, Session: th.Session}
				ft, err := makeFoundThread(th, t.ID, false, c.matchedThreads[k])
				if err != nil {
					return SearchResult{}, err
				}
				fts = append(fts, ft)
			}
			tk := toTask(t, names)
			ft := FoundTask{
				Task:    tk,
				State:   tk.State(),
				Tickets: tickets,
				Cost:    taskCosts[t.ID],
				Threads: fts,
			}
			out.Results = append(out.Results, SearchHit{Kind: "task", MatchedBy: c.matchedBy, Task: &ft})
		} else {
			th := threadByKey[c.threadKey]
			ft, err := makeFoundThread(th, "", true, c.snippet)
			if err != nil {
				return SearchResult{}, err
			}
			out.Results = append(out.Results, SearchHit{Kind: "thread", MatchedBy: c.matchedBy, Thread: &ft})
		}
	}
	return out, nil
}

func compareThreadsNewest(a, b index.Thread) int {
	if a.StartedAt.After(b.StartedAt) {
		return -1
	}
	if b.StartedAt.After(a.StartedAt) {
		return 1
	}
	if c := strings.Compare(a.Harness, b.Harness); c != 0 {
		return c
	}
	return strings.Compare(a.Session, b.Session)
}

func orderedSources(m map[string]bool) []string {
	var out []string
	for _, k := range []string{"task", "summary", "title", "prompt"} {
		if m[k] {
			out = append(out, k)
		}
	}
	return out
}
