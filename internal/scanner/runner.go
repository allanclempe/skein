package scanner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/hlc"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/resolve"
	"github.com/allanclempe/skein/internal/store"
	"github.com/allanclempe/skein/internal/taskid"
)

// Options tune one run.
type Options struct {
	// Roots replace every source's default roots when set.
	Roots []string
	// Full ignores the cache and re-parses every input.
	Full bool
	// DryRun computes what would be written and writes nothing: no event,
	// no cache.
	DryRun bool
}

// SourceResult is what a run did for one source.
type SourceResult struct {
	Source          string   `json:"source"`
	Roots           []string `json:"roots"`
	FilesParsed     int      `json:"files_parsed"`
	FilesUnchanged  int      `json:"files_unchanged"`
	Sessions        int      `json:"sessions"`
	ThreadsSeen     int      `json:"thread_seen"`
	SegmentsStarted int      `json:"segment_started,omitempty"`
	UsageReported   int      `json:"usage_reported"`
	SummaryWritten  int      `json:"summary_written"`
}

// Result is what a run did.
type Result struct {
	Sources []SourceResult `json:"sources"`
	// Events counts the events written, or that would be on a dry run.
	Events int  `json:"events"`
	DryRun bool `json:"dry_run"`
	// Commit is the commit that holds them; empty when nothing was written.
	Commit string `json:"commit,omitempty"`
	// Deferred are the (harness, session) threads whose summary was held
	// back to be written later.
	Deferred [][2]string `json:"-"`
}

// SummaryDecision is what a session's report adds to its handoff summary.
type SummaryDecision struct {
	// Write is the summary.written to add; nil adds none.
	Write *event.SummaryWrittenData
	// Defer is true when a summary is held back for later (the session is
	// still active, or one was written moments ago): the session's files
	// are then left out of the scan cache so they are read again.
	Defer bool
}

// SummaryFunc decides the summary a session's report adds, given the
// thread's current summary (nil when it has none), on the latest log.
type SummaryFunc func(rep SessionReport, have *index.Summary) SummaryDecision

// SummaryPrepareFunc does the slow part of a session's summary (asking an
// LLM, ADR 0029) before the store lock is taken, given the thread's
// current summary then; the SummaryFunc decides under the lock with what
// it found. It is never called on a dry run.
type SummaryPrepareFunc func(ctx context.Context, rep SessionReport, have *index.Summary)

// Runner runs sources and records what they find.
type Runner struct {
	store *store.Store
	index *index.Index
	cache string
	// Summarize, when set, adds each session's summary.written to the
	// batch (ADR 0020); nil writes no summaries.
	Summarize SummaryFunc
	// Prepare, when set with Summarize, runs for each session before the
	// batch is built under the store lock.
	Prepare SummaryPrepareFunc
	// IndexPrompts controls whether scanned transcripts' redacted prompts
	// are written to the local prompt index (ADR 0033); nil means true.
	IndexPrompts *bool
	// Config supplies [tickets] and [resolve] settings for historical branch
	// backfill during scan; nil uses defaults (no ticket prefixes).
	Config *config.Config
	// BackfillBranches enables reconstructing mid-session branch moves from
	// transcript branch timelines (set only by `skein scan`, never by hooks,
	// `thread split`, or `sync`).
	BackfillBranches bool
	// repoCache memoizes gitrepo.Inspect(cwd).Repo across sessions in one run.
	repoCache map[string]string
	// summariesOnly writes summary.written and nothing else.
	summariesOnly bool
}

func (r *Runner) indexPromptsEnabled() bool {
	return r.IndexPrompts == nil || *r.IndexPrompts
}

// NewRunner returns a runner writing to s, deciding on ix, which it keeps
// synced, and caching parsed inputs in home's scan-state.json.
func NewRunner(s *store.Store, ix *index.Index, home string) *Runner {
	return &Runner{store: s, index: ix, cache: filepath.Join(home, StateFile)}
}

// session is the merged report of one thread and the source that read it.
type session struct {
	source int
	SessionReport
}

// Run scans sources and records what the log is missing, in one batch:
// thread.seen for a thread that is new or whose facts changed, and
// usage.reported for every (segment, model) whose cumulative totals differ
// from the index's. Usage points are partitioned into the thread's
// segments by time: a point belongs to the latest segment.started at or
// before it, and to segment "" (unattached) before the first. The decision
// is taken under the store lock on the latest log, so a rerun over the same
// inputs writes nothing. The cache is saved once the batch is written.
func (r *Runner) Run(ctx context.Context, sources []Source, opts Options) (Result, error) {
	res := Result{DryRun: opts.DryRun, Sources: make([]SourceResult, len(sources))}
	cache, err := LoadCursorStore(r.cache)
	if err != nil {
		return res, err
	}
	if _, err := r.index.Sync(ctx, r.store); err != nil {
		return res, err
	}
	rawHashes, err := r.index.AllThreadSegmentHashes(ctx)
	if err != nil {
		return res, err
	}
	segHashes := make(map[[2]string]string, len(rawHashes))
	for k, h := range rawHashes {
		segHashes[[2]string{k.Harness, k.Session}] = h
	}
	pathToSession, err := r.index.ThreadPathsByHarness(ctx)
	if err != nil {
		return res, err
	}

	var sessions []session
	var scopes []*Scope
	byKey := map[[2]string]int{}
	for i, src := range sources {
		roots := opts.Roots
		if len(roots) == 0 {
			roots = src.DefaultRoots()
		}
		sc := &Scope{
			Roots: roots, source: src.Name(), full: opts.Full, cache: cache,
			segHashes: segHashes, pathToSession: pathToSession,
		}
		scopes = append(scopes, sc)
		if err := src.Scan(ctx, sc); err != nil {
			return res, fmt.Errorf("scan %s: %w", src.Name(), err)
		}
		res.Sources[i] = SourceResult{Source: src.Name(), Roots: roots, FilesParsed: sc.parsed, FilesUnchanged: sc.skipped}
		for _, rep := range sc.reports {
			if err := checkReport(rep); err != nil {
				return res, fmt.Errorf("scan %s: %w", src.Name(), err)
			}
			k := [2]string{rep.Harness, rep.Session}
			if j, ok := byKey[k]; ok {
				sessions[j].SessionReport = merge(sessions[j].SessionReport, rep)
				continue
			}
			byKey[k] = len(sessions)
			sessions = append(sessions, session{source: i, SessionReport: rep})
			res.Sources[i].Sessions++
		}
	}

	if err := r.record(ctx, sessions, &res); err != nil {
		return res, err
	}
	if opts.DryRun {
		return res, nil
	}
	if !r.summariesOnly {
		if err := r.recordLocal(ctx, sessions); err != nil {
			return res, err
		}
		if _, err := PruneDeletedPrompts(ctx, r.index, r.indexPromptsEnabled()); err != nil {
			return res, err
		}
	}
	// Refresh cached segments_hash after recording (in case branch backfill
	// added segments in this scan) so the next scan skips unchanged files.
	if postHashes, err := r.index.AllThreadSegmentHashes(ctx); err == nil {
		for _, sc := range scopes {
			for k, paths := range sc.files {
				h := postHashes[index.ThreadKey{Harness: k[0], Session: k[1]}]
				for _, p := range paths {
					if f, ok := cache.File(sc.source, p); ok {
						f.Session = k[1]
						f.SegmentsHash = h
						cache.SetFile(sc.source, p, f)
					}
				}
			}
		}
	}
	for _, k := range res.Deferred {
		for _, sc := range scopes {
			for _, p := range sc.files[k] {
				cache.Forget(sc.source, p)
			}
		}
	}
	return res, cache.Save()
}

func (r *Runner) recordLocal(ctx context.Context, sessions []session) error {
	indexPrompts := r.indexPromptsEnabled()
	locals := make([]index.ThreadLocal, 0, len(sessions))
	for _, s := range sessions {
		if s.Digest == nil || s.Session == "" {
			continue
		}
		mtime := s.ModTime
		if s.Path != "" {
			if info, err := os.Stat(s.Path); err == nil {
				mtime = info.ModTime()
			}
		}
		locals = append(locals, BuildThreadLocal(s.Harness, s.Session, s.Path, mtime, s.Digest, indexPrompts))
	}
	return r.index.PutThreadLocals(ctx, locals)
}

// Report records reports as Run records what sources find, for a caller
// that parsed them itself (a hook worker that knows its transcript): the
// same thread.seen and usage.reported diff against the latest log, in one
// batch. Reports of one session are merged. The result has one source
// per harness, named after it; the scan cache is the caller's business.
func (r *Runner) Report(ctx context.Context, reports []SessionReport) (Result, error) {
	var (
		res      Result
		sessions []session
	)
	byKey := map[[2]string]int{}
	bySource := map[string]int{}
	for _, rep := range reports {
		if err := checkReport(rep); err != nil {
			return res, err
		}
		i, ok := bySource[rep.Harness]
		if !ok {
			i = len(res.Sources)
			bySource[rep.Harness] = i
			res.Sources = append(res.Sources, SourceResult{Source: rep.Harness})
		}
		k := [2]string{rep.Harness, rep.Session}
		if j, ok := byKey[k]; ok {
			sessions[j].SessionReport = merge(sessions[j].SessionReport, rep)
			continue
		}
		byKey[k] = len(sessions)
		sessions = append(sessions, session{source: i, SessionReport: rep})
		res.Sources[i].Sessions++
	}
	return res, r.record(ctx, sessions, &res)
}

// Summaries records the summary.written reports add, as Report would,
// and nothing else: no thread.seen or usage.reported. It is
// `skein summarize`'s.
func (r *Runner) Summaries(ctx context.Context, reports []SessionReport) (Result, error) {
	only := *r
	only.summariesOnly = true
	return only.Report(ctx, reports)
}

// prepare runs r.Prepare for each session on the latest log, before the
// store lock is taken.
func (r *Runner) prepare(ctx context.Context, sessions []session) error {
	if r.Summarize == nil || r.Prepare == nil {
		return nil
	}
	if _, err := r.index.Sync(ctx, r.store); err != nil {
		return err
	}
	for _, s := range sessions {
		var have *index.Summary
		sum, ok, err := r.index.Summary(ctx, s.Harness, s.Session)
		if err != nil {
			return err
		}
		if ok {
			have = &sum
		}
		r.Prepare(ctx, s.SessionReport, have)
	}
	return nil
}

// record writes what sessions add to the log, in one batch under the
// store lock, or only counts it on a dry run.
func (r *Runner) record(ctx context.Context, sessions []session, res *Result) error {
	build := func(clock *hlc.Clock) ([]event.Event, error) {
		for i := range res.Sources {
			res.Sources[i].ThreadsSeen, res.Sources[i].SegmentsStarted, res.Sources[i].UsageReported, res.Sources[i].SummaryWritten = 0, 0, 0, 0
		}
		res.Deferred = nil
		createdTickets := map[string]string{} // "provider:KEY" -> taskID created in this batch
		var events []event.Event
		for _, s := range sessions {
			if !r.summariesOnly {
				evs, seen, segs, usage, err := r.sessionEvents(ctx, clock, s.SessionReport, createdTickets)
				if err != nil {
					return nil, err
				}
				events = append(events, evs...)
				res.Sources[s.source].ThreadsSeen += seen
				res.Sources[s.source].SegmentsStarted += segs
				res.Sources[s.source].UsageReported += usage
			}
			sum, deferred, err := r.summaryEvent(ctx, clock, s.SessionReport)
			if err != nil {
				return nil, err
			}
			if sum != nil {
				events = append(events, *sum)
				res.Sources[s.source].SummaryWritten++
			}
			if deferred {
				res.Deferred = append(res.Deferred, [2]string{s.Harness, s.Session})
			}
		}
		return events, nil
	}

	if res.DryRun {
		if _, err := r.index.Sync(ctx, r.store); err != nil {
			return err
		}
		events, err := build(hlc.New(r.store.Device()))
		res.Events = len(events)
		return err
	}

	if err := r.prepare(ctx, sessions); err != nil {
		return err
	}
	batch, err := r.store.Append(ctx, func(clock *hlc.Clock) ([]event.Event, error) {
		if _, err := r.index.SyncLocked(ctx, r.store, clock); err != nil {
			return nil, err
		}
		return build(clock)
	})
	if err != nil {
		return err
	}
	res.Events, res.Commit = len(batch.Events), batch.Commit
	if res.Events > 0 {
		if _, err := r.index.Sync(ctx, r.store); err != nil {
			return fmt.Errorf("events written, but the index was not updated (run skein reindex): %w", err)
		}
	}
	return nil
}

// summaryEvent is the summary.written rep adds, if any, and whether a
// summary was deferred, as r.Summarize decides on the index's current
// summary of the thread.
func (r *Runner) summaryEvent(ctx context.Context, clock *hlc.Clock, rep SessionReport) (*event.Event, bool, error) {
	if r.Summarize == nil {
		return nil, false, nil
	}
	var have *index.Summary
	s, ok, err := r.index.Summary(ctx, rep.Harness, rep.Session)
	if err != nil {
		return nil, false, err
	}
	if ok {
		have = &s
	}
	d := r.Summarize(rep, have)
	if d.Write == nil {
		return nil, d.Defer, nil
	}
	w := *d.Write
	w.Harness, w.Session = rep.Harness, rep.Session
	// The envelope names no task, so the summary follows the thread to
	// whatever task it is attached to later.
	e, err := event.New(clock, w.EventType(), "", w)
	if err != nil {
		return nil, false, err
	}
	return &e, d.Defer, nil
}

// checkReport rejects a report that could not become valid events.
func checkReport(rep SessionReport) error {
	switch {
	case !event.KnownHarness(rep.Harness):
		return fmt.Errorf("session %q: unknown harness %q", rep.Session, rep.Harness)
	case rep.Session == "":
		return errors.New("a session without an id")
	case rep.Cwd == "" || !filepath.IsAbs(rep.Cwd):
		return fmt.Errorf("session %s: cwd %q is not absolute", rep.Session, rep.Cwd)
	case rep.StartedAt.IsZero():
		return fmt.Errorf("session %s: no start time", rep.Session)
	}
	for _, p := range rep.Usage {
		if p.Model == "" {
			return fmt.Errorf("session %s: usage without a model", rep.Session)
		}
	}
	return nil
}

// merge folds b, read later, into a: one session spread over several
// inputs. Usage adds up; the start is the earliest; other facts are b's
// where it has them.
func merge(a, b SessionReport) SessionReport {
	if b.StartedAt.Before(a.StartedAt) {
		a.StartedAt = b.StartedAt
	}
	a.Cwd = b.Cwd
	a.Branch = or(b.Branch, a.Branch)
	a.Path = or(b.Path, a.Path)
	a.Repo = or(b.Repo, a.Repo)
	a.Worktree = or(b.Worktree, a.Worktree)
	a.Usage = append(append([]UsagePoint(nil), a.Usage...), b.Usage...)
	if b.ModTime.After(a.ModTime) {
		a.ModTime = b.ModTime
	}
	if b.Digest != nil {
		a.Digest = b.Digest
	}
	if len(b.Turns) > 0 {
		a.Turns = b.Turns
	}
	if len(b.BranchTimeline) > 0 {
		a.BranchTimeline = b.BranchTimeline
	}
	return a
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// sessionEvents builds the events rep adds to the index's state of its
// thread, and how many of them are thread.seen, segment.started and usage.reported.
func (r *Runner) sessionEvents(ctx context.Context, clock *hlc.Clock, rep SessionReport, createdTickets map[string]string) (events []event.Event, seen, segsStarted, usage int, err error) {
	add := func(taskID string, p event.Payload) (event.Event, error) {
		e, err := event.New(clock, p.EventType(), taskID, p)
		if err == nil {
			events = append(events, e)
		}
		return e, err
	}

	if next, changed, err := r.threadSeen(ctx, rep); err != nil {
		return nil, 0, 0, 0, err
	} else if changed {
		if _, err := add("", next); err != nil {
			return nil, 0, 0, 0, err
		}
		seen++
	}

	boundaries, err := r.index.ThreadSegmentBoundaries(ctx, rep.Harness, rep.Session)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	if r.BackfillBranches && len(rep.BranchTimeline) >= 2 {
		bfEvents, bfSegs, err := r.backfillBranchSegments(ctx, clock, rep, &boundaries, createdTickets)
		if err != nil {
			return nil, 0, 0, 0, err
		}
		events = append(events, bfEvents...)
		segsStarted += bfSegs
	}
	have, err := r.index.ThreadUsage(ctx, rep.Harness, rep.Session)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	want, err := partition(rep.Usage, boundaries)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	folded := map[usageKey]index.UsageTotals{}
	for _, u := range have {
		k := usageKey{u.Segment, u.Model}
		folded[k] = u
		// A key the transcript no longer puts usage in (a segment that
		// arrived since moved it elsewhere) is reported as zero, so the
		// thread's totals stay what the transcript says.
		if _, ok := want[k]; !ok {
			want[k] = index.UsageTotals{Segment: u.Segment, Model: u.Model}
		}
	}
	keys := make([]usageKey, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].segment != keys[j].segment {
			return keys[i].segment < keys[j].segment
		}
		return keys[i].model < keys[j].model
	})
	for _, k := range keys {
		w := want[k]
		if f, ok := folded[k]; ok && sameTotals(f, w) {
			continue
		}
		if _, err := add("", event.UsageReportedData{
			Harness: rep.Harness, Session: rep.Session, Segment: w.Segment, Model: w.Model,
			Input: w.Input, Output: w.Output, CacheRead: w.CacheRead, CacheWrite: w.CacheWrite,
			CacheWrite1h: w.CacheWrite1h, RuntimeMs: w.RuntimeMs, CostUSD: w.CostUSD,
		}); err != nil {
			return nil, 0, 0, 0, err
		}
		usage++
	}
	// If a backdated split was pending (or just backfilled in this batch) and
	// re-partitioning produced zero usage delta (e.g. split after the last
	// assistant turn), emit one no-op refresh usage.reported so MAX(usage.hlc)
	// advances past the split's HLC and clears split_pending across devices.
	if usage == 0 && len(have) > 0 {
		needRefresh := segsStarted > 0
		if !needRefresh {
			if pending, perr := r.index.ThreadSplitPending(ctx, rep.Harness, rep.Session); perr == nil && pending {
				needRefresh = true
			}
		}
		if needRefresh {
			u := have[0]
			if _, err := add("", event.UsageReportedData{
				Harness: rep.Harness, Session: rep.Session, Segment: u.Segment, Model: u.Model,
				Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite,
				CacheWrite1h: u.CacheWrite1h, RuntimeMs: u.RuntimeMs, CostUSD: u.CostUSD,
			}); err != nil {
				return nil, 0, 0, 0, err
			}
			usage++
		}
	}
	return events, seen, segsStarted, usage, nil
}

// backfillBranchSegments reconstructs mid-session branch moves from a
// transcript's per-entry gitBranch timeline (e.g. Claude Code) by creating
// backdated segment.started events whenever the branch changes to a direct
// anchor (open PR head, configured ticket key, or directly bound branch).
func (r *Runner) backfillBranchSegments(
	ctx context.Context,
	clock *hlc.Clock,
	rep SessionReport,
	boundaries *[]index.SegmentBoundary,
	createdTickets map[string]string,
) (events []event.Event, segsStarted int, err error) {
	st, err := r.index.SessionState(ctx, rep.Harness, rep.Session)
	if err != nil {
		return nil, 0, err
	}
	// Respect explicit detach: never backfill over a detached session.
	if st.Detached {
		return nil, 0, nil
	}
	existingSegs, err := r.index.ThreadSegments(ctx, rep.Harness, rep.Session)
	if err != nil {
		return nil, 0, err
	}
	segTask := map[string]string{}
	segOrigTask := map[string]string{}
	for _, s := range existingSegs {
		segTask[s.ID] = s.Task
		segOrigTask[s.ID] = s.OriginalTask
	}

	cfg := r.Config
	if cfg == nil {
		cfg = &config.Config{}
	}
	ignored := cfg.Resolve.IgnoredBranches()
	matcher := resolve.NewMatcher(cfg.Tickets.Prefixes)
	autoCreate := cfg.Resolve.AutoCreateEnabled()
	repo := r.sessionRepo(ctx, rep)
	nowMs := time.Now().UTC().UnixMilli()

	add := func(taskID string, p event.Payload) (event.Event, error) {
		e, err := event.New(clock, p.EventType(), taskID, p)
		if err == nil {
			events = append(events, e)
		}
		return e, err
	}

	for _, bc := range rep.BranchTimeline {
		if bc.At.IsZero() || bc.Branch == "" || config.BranchIgnored(bc.Branch, ignored) {
			continue
		}
		atUTC := bc.At.UTC()
		atMs := atUTC.UnixMilli()
		if atMs > nowMs {
			continue
		}

		// Inspect existing boundaries before resolving anchors so we skip exact
		// duplicates and respect historical detaches (ADR 0037).
		bs := *boundaries
		skip := false
		var covering *index.SegmentBoundary
		var lastTaskBeforeDetach string
		for i := range bs {
			if bs[i].EffectiveMs == atMs {
				skip = true
				break
			}
			if bs[i].EffectiveMs <= atMs {
				covering = &bs[i]
				if !bs[i].Detached {
					if tid := segTask[bs[i].ID]; tid != "" {
						lastTaskBeforeDetach = tid
					} else if orig := segOrigTask[bs[i].ID]; orig != "" {
						lastTaskBeforeDetach = orig
					}
				}
			}
		}
		if skip {
			continue
		}
		coveredByDetach := covering != nil && (covering.Detached || segTask[covering.ID] == "")

		// Resolve bc.Branch against direct anchors: PR head, ticket key, direct branch.
		// When covered by a historical detach, skip PR and branch anchors and only
		// allow a new ticket-key branch whose task differs from the detached-from task.
		var taskID, via string
		if !coveredByDetach && repo != "" {
			if c, ok, err := r.index.LatestOpenTaskByPRHead(ctx, repo, bc.Branch); err != nil {
				return nil, 0, err
			} else if ok {
				taskID, via = c.ID, event.ViaPR
			}
		}
		if taskID == "" {
			if tk, ok := matcher.Find(bc.Branch); ok {
				tkey := tk.Provider + ":" + strings.ToUpper(tk.Key)
				if id, ok := createdTickets[tkey]; ok {
					taskID, via = id, event.ViaTicket
				} else {
					found, err := r.index.TasksByTicketKey(ctx, tk.Provider, tk.Key)
					if err != nil {
						return nil, 0, err
					}
					for i := range found {
						if !found[i].Closed {
							taskID, via = found[i].ID, event.ViaTicket
							break
						}
					}
					// Only auto-create when no task (open or closed) has ever been
					// linked to this ticket key, so upgrading never spawns duplicate
					// open tasks for already-closed historical tickets.
					if taskID == "" && len(found) == 0 && autoCreate {
						id := taskid.New()
						if _, err := add(id, event.TaskCreatedData{Title: tk.Title()}); err != nil {
							return nil, 0, err
						}
						if _, err := add(id, event.TicketLinkedData{Provider: tk.Provider, Key: tk.Key}); err != nil {
							return nil, 0, err
						}
						createdTickets[tkey] = id
						taskID, via = id, event.ViaTicket
					}
				}
				if coveredByDetach && lastTaskBeforeDetach != "" && taskID == lastTaskBeforeDetach {
					taskID, via = "", ""
				}
			}
		}
		if taskID == "" && !coveredByDetach && repo != "" {
			if c, ok, err := r.index.LatestOpenTaskByBranch(ctx, repo, bc.Branch); err != nil {
				return nil, 0, err
			} else if ok {
				taskID, via = c.ID, event.ViaBranch
			}
		}
		if taskID == "" {
			continue
		}
		if covering != nil && !covering.Detached && segTask[covering.ID] == taskID {
			continue
		}

		e, err := add(taskID, event.SegmentStartedData{
			Harness: rep.Harness,
			Session: rep.Session,
			Via:     via,
			At:      &atUTC,
		})
		if err != nil {
			return nil, 0, err
		}
		segsStarted++
		segTask[e.ID] = taskID
		*boundaries = append(*boundaries, index.SegmentBoundary{
			ID:          e.ID,
			HLC:         e.HLC,
			EffectiveMs: atMs,
			At:          atUTC.Format(time.RFC3339Nano),
		})
		sort.Slice(*boundaries, func(i, j int) bool {
			if (*boundaries)[i].EffectiveMs != (*boundaries)[j].EffectiveMs {
				return (*boundaries)[i].EffectiveMs < (*boundaries)[j].EffectiveMs
			}
			return (*boundaries)[i].HLC < (*boundaries)[j].HLC
		})
	}
	return events, segsStarted, nil
}

func (r *Runner) sessionRepo(ctx context.Context, rep SessionReport) string {
	if rep.Repo != "" {
		return rep.Repo
	}
	if th, ok, err := r.index.Thread(ctx, rep.Harness, rep.Session); err == nil && ok && th.Repo != "" {
		return th.Repo
	}
	if rep.Cwd == "" {
		return ""
	}
	if r.repoCache == nil {
		r.repoCache = map[string]string{}
	}
	if repo, ok := r.repoCache[rep.Cwd]; ok {
		return repo
	}
	repo := ""
	if info, err := gitrepo.Inspect(ctx, rep.Cwd); err == nil {
		repo = info.Repo
	}
	r.repoCache[rep.Cwd] = repo
	return repo
}

// threadSeen merges rep into the index's facts about its thread: the
// earliest start, and rep's other facts where it has them, so what a hook
// recorded (repo, worktree) is kept. changed is false when that is what
// the index holds.
func (r *Runner) threadSeen(ctx context.Context, rep SessionReport) (next event.ThreadSeenData, changed bool, err error) {
	th, ok, err := r.index.Thread(ctx, rep.Harness, rep.Session)
	if err != nil {
		return next, false, err
	}
	start := rep.StartedAt.UTC()
	if ok && !th.StartedAt.IsZero() && th.StartedAt.Before(start) {
		start = th.StartedAt.UTC()
	}
	next = event.ThreadSeenData{
		Harness: rep.Harness, Session: rep.Session, StartedAt: start,
		Cwd: or(rep.Cwd, th.Cwd), Branch: or(rep.Branch, th.Branch), Path: or(rep.Path, th.Path),
		Repo: or(rep.Repo, th.Repo), Worktree: or(rep.Worktree, th.Worktree),
	}
	changed = !ok || !th.StartedAt.Equal(start) || th.Cwd != next.Cwd || th.Branch != next.Branch ||
		th.Path != next.Path || th.Repo != next.Repo || th.Worktree != next.Worktree
	return next, changed, nil
}

type usageKey struct{ segment, model string }

// partition sums points into cumulative totals per (segment, model): a
// point belongs to the latest segment boundary (segment.started or
// segment.detached) at or before it, by effective_ms (at when set, else the
// wall time of its HLC), breaking ties by HLC, and to "" before the first.
// Points are summed in time order so the totals, costs included, are the
// same on every run. Harness costs are dropped when the points span several
// segments.
func partition(points []UsagePoint, boundaries []index.SegmentBoundary) (map[usageKey]index.UsageTotals, error) {
	starts := make([]int64, len(boundaries))
	for i, b := range boundaries {
		if b.EffectiveMs > 0 {
			starts[i] = b.EffectiveMs
			continue
		}
		ts, err := hlc.Parse(b.HLC)
		if err != nil {
			return nil, fmt.Errorf("segment %s: %w", b.ID, err)
		}
		starts[i] = ts.WallMs
	}
	sorted := append([]UsagePoint(nil), points...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].At.Before(sorted[j].At) })

	out := map[usageKey]index.UsageTotals{}
	for _, p := range sorted {
		seg := ""
		at := p.At.UnixMilli()
		// boundaries are sorted by (effective_ms, hlc), so starts ascend.
		if i := sort.Search(len(starts), func(i int) bool { return starts[i] > at }); i > 0 {
			seg = boundaries[i-1].ID
		}
		k := usageKey{seg, p.Model}
		t := out[k]
		t.Segment, t.Model = seg, p.Model
		t.Input += p.Input
		t.Output += p.Output
		t.CacheRead += p.CacheRead
		t.CacheWrite += p.CacheWrite
		t.CacheWrite1h += p.CacheWrite1h
		t.RuntimeMs += p.RuntimeMs
		if p.CostUSD != nil {
			c := *p.CostUSD
			if t.CostUSD != nil {
				c += *t.CostUSD
			}
			t.CostUSD = &c
		}
		out[k] = t
	}
	// A harness cost covers the whole session (ADR 0012), so it is kept
	// only while the usage sits in one segment; split across several, each
	// segment's cost is estimated at read time instead (ADR 0017).
	if len(out) > 0 {
		segs := map[string]bool{}
		for k := range out {
			segs[k.segment] = true
		}
		if len(segs) > 1 {
			for k, t := range out {
				t.CostUSD = nil
				out[k] = t
			}
		}
	}
	return out, nil
}

func sameTotals(a, b index.UsageTotals) bool {
	if (a.CostUSD == nil) != (b.CostUSD == nil) || (a.CostUSD != nil && *a.CostUSD != *b.CostUSD) {
		return false
	}
	a.CostUSD, b.CostUSD = nil, nil
	return a == b
}
