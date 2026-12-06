package task

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/live"
	"github.com/allanclempe/skein/internal/resume"
)

// DefaultPSSince is the recency window `skein ps` shows for ended sessions
// when neither --live nor --all is set.
const DefaultPSSince = 24 * time.Hour

// PSOptions configure Service.PS (ADR 0034).
type PSOptions struct {
	LiveDir          string
	LiveOnly         bool
	All              bool
	Since            time.Duration
	IncludeDismissed bool
	Harness          string
	Repo             string
	Branch           string
	Now              func() time.Time
	IsAlive          func(pid int, startTicks uint64) bool
}

// PSReport is the TUI-ready read model of `skein ps --json`.
type PSReport struct {
	GeneratedAt time.Time   `json:"generated_at"`
	LiveCount   int         `json:"live_count"`
	Collisions  int         `json:"collisions"`
	Groups      []PSGroup   `json:"groups"`
	Sessions    []PSSession `json:"sessions"`
}

// PSGroup groups sessions running in the same place (repo, worktree, branch).
type PSGroup struct {
	Repo      string      `json:"repo,omitempty"`
	Worktree  string      `json:"worktree,omitempty"`
	Branch    string      `json:"branch,omitempty"`
	LiveCount int         `json:"live_count"`
	Collision bool        `json:"collision,omitempty"`
	Sessions  []PSSession `json:"sessions"`
}

// PSSession is one live or recent session across harnesses.
type PSSession struct {
	Harness string         `json:"harness"`
	Session string         `json:"session"`
	State   live.TurnState `json:"state"`
	Live    bool           `json:"live"`
	PID     int            `json:"pid,omitempty"`
	TTY     string         `json:"tty,omitempty"`
	Tmux    string         `json:"tmux_pane,omitempty"`
	// FocusHint names where a live session is running (e.g. "tmux %7").
	FocusHint string `json:"focus_hint,omitempty"`
	// ResumeCommand is populated only for ended local sessions (never for
	// live sessions, where `claude -r` would fork a diverging conversation).
	ResumeCommand  string     `json:"resume_command,omitempty"`
	SharedCheckout bool       `json:"shared_checkout,omitempty"`
	Repo           string     `json:"repo,omitempty"`
	Worktree       string     `json:"worktree,omitempty"`
	Branch         string     `json:"branch,omitempty"`
	Cwd            string     `json:"cwd,omitempty"`
	Task           *TaskRef   `json:"task,omitempty"`
	ResolveSource  string     `json:"resolve_source,omitempty"`
	Title          string     `json:"title,omitempty"`
	LastPrompt     string     `json:"last_prompt,omitempty"`
	Summary        string     `json:"summary,omitempty"`
	Cost           Spend      `json:"cost"`
	Local          bool       `json:"local"`
	Device         string     `json:"device,omitempty"`
	StartedAt      *time.Time `json:"started_at,omitempty"`
	LastActivityAt *time.Time `json:"last_activity_at,omitempty"`
}

// PS returns live and recent sessions across harnesses, grouped by
// repo/worktree/branch with shared-checkout collision flags (ADR 0034).
func (s *Service) PS(ctx context.Context, opts PSOptions) (PSReport, error) {
	if opts.Branch != "" {
		if err := config.ValidateGlobPattern(opts.Branch); err != nil {
			return PSReport{}, fmt.Errorf("invalid branch pattern %q: %w", opts.Branch, err)
		}
	}
	if err := s.Sync(ctx); err != nil {
		return PSReport{}, err
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	since := opts.Since
	if since <= 0 {
		since = DefaultPSSince
	}
	cutoff := now.Add(-since)

	liveStates, err := live.List(opts.LiveDir)
	if err != nil {
		return PSReport{}, err
	}
	liveByKey := make(map[index.ThreadKey]live.State, len(liveStates))
	for _, st := range liveStates {
		liveByKey[index.ThreadKey{Harness: st.Harness, Session: st.Session}] = st
	}

	allTasks, names, err := s.all(ctx)
	if err != nil {
		return PSReport{}, err
	}
	taskByID := make(map[string]index.Task, len(allTasks))
	for _, t := range allTasks {
		taskByID[t.ID] = t
	}
	allThreads, err := s.index.Threads(ctx, index.ThreadFilter{Dismissed: true})
	if err != nil {
		return PSReport{}, err
	}
	threadByKey := make(map[index.ThreadKey]index.Thread, len(allThreads))
	for _, th := range allThreads {
		threadByKey[index.ThreadKey{Harness: th.Harness, Session: th.Session}] = th
	}
	summaries, err := s.index.Summaries(ctx)
	if err != nil {
		return PSReport{}, err
	}
	usageRows, err := s.usage(ctx, index.UsageFilter{})
	if err != nil {
		return PSReport{}, err
	}
	threadCosts := sumBy(usageRows, threadKey)
	lastUsage, err := s.index.ThreadLastUsage(ctx)
	if err != nil {
		return PSReport{}, err
	}

	// Precompute derived liveness and unfiltered shared-checkout counts so
	// filters (--harness/--repo/--branch) never hide a real checkout collision.
	derivedState := make(map[index.ThreadKey]live.TurnState, len(liveByKey))
	checkoutLive := map[string]int{}
	for k, ls := range liveByKey {
		st := live.DeriveState(ls, now, opts.IsAlive)
		derivedState[k] = st
		if st != live.StateEnded {
			th := threadByKey[k]
			ck := firstNonEmpty(firstNonEmpty(ls.Worktree, th.Worktree), firstNonEmpty(ls.Cwd, th.Cwd))
			if ck != "" {
				checkoutLive[ck]++
			}
		}
	}

	// Union keys from index threads and live runtime files.
	keys := make(map[index.ThreadKey]struct{}, len(threadByKey)+len(liveByKey))
	for k := range threadByKey {
		keys[k] = struct{}{}
	}
	for k := range liveByKey {
		keys[k] = struct{}{}
	}

	dev := s.store.Device()
	var sessions []PSSession
	for k := range keys {
		th, hasThread := threadByKey[k]
		ls, hasLive := liveByKey[k]

		state := live.StateEnded
		if hasLive {
			state = derivedState[k]
		}
		isLive := state != live.StateEnded
		if hasThread && th.Dismissed && !opts.IncludeDismissed && !isLive {
			continue
		}
		if opts.LiveOnly && !isLive {
			continue
		}

		// Merge facts (live file overrides volatile branch/cwd).
		cwd := firstNonEmpty(ls.Cwd, th.Cwd)
		repo := firstNonEmpty(ls.Repo, th.Repo)
		worktree := firstNonEmpty(ls.Worktree, th.Worktree)
		branch := firstNonEmpty(ls.Branch, th.Branch)
		device := th.Device
		if device == "" && hasLive {
			device = dev
		}
		isLocal := (device != "" && device == dev) || hasLive

		if opts.Harness != "" && !strings.EqualFold(k.Harness, opts.Harness) {
			continue
		}
		if opts.Repo != "" {
			hay := firstNonEmpty(repo, cwd)
			if !strings.Contains(strings.ToLower(hay), strings.ToLower(opts.Repo)) {
				continue
			}
		}
		if opts.Branch != "" && !config.MatchBranch(opts.Branch, branch) {
			continue
		}

		var startedAt *time.Time
		if hasThread && !th.StartedAt.IsZero() {
			t := th.StartedAt
			startedAt = &t
		}
		var lastAt *time.Time
		if hasLive && !ls.UpdatedAt.IsZero() {
			t := ls.UpdatedAt
			lastAt = &t
		}
		if startedAt != nil && (lastAt == nil || startedAt.After(*lastAt)) {
			t := *startedAt
			lastAt = &t
		}
		if ut, ok := lastUsage[k]; ok && !ut.IsZero() && (lastAt == nil || ut.After(*lastAt)) {
			t := ut
			lastAt = &t
		}

		if !isLive && !opts.All {
			if lastAt == nil || lastAt.Before(cutoff) {
				continue
			}
		}

		// Resolve current task from index first, falling back to live file cache
		// unless the thread has been explicitly detached in the log.
		var taskRef *TaskRef
		if th.Task != "" {
			if t, ok := taskByID[th.Task]; ok {
				taskRef = &TaskRef{ID: t.ID, ShortID: names.short[t.ID], Title: t.Title}
			}
		} else if !th.Detached && ls.TaskID != "" {
			short := names.short[ls.TaskID]
			if short == "" {
				short = ls.TaskShortID
			}
			title := ls.TaskTitle
			if t, ok := taskByID[ls.TaskID]; ok {
				title = t.Title
			}
			taskRef = &TaskRef{ID: ls.TaskID, ShortID: short, Title: title}
		}

		loc, _, err := s.index.ThreadLocalOf(ctx, k.Harness, k.Session)
		if err != nil {
			return PSReport{}, err
		}
		firstPrompt := ""
		if s.indexPromptsEnabled() && len(loc.Prompts) > 0 {
			firstPrompt = loc.Prompts[0]
		}
		if firstPrompt == "" {
			firstPrompt = ls.LastPrompt
		}
		sumText := summaries[k]
		title := ThreadTitle(loc.Title, sumText, firstPrompt, branch, cwd, s.ignoredBranches())

		ps := PSSession{
			Harness:        k.Harness,
			Session:        k.Session,
			State:          state,
			Live:           isLive,
			Repo:           repo,
			Worktree:       worktree,
			Branch:         branch,
			Cwd:            cwd,
			Task:           taskRef,
			ResolveSource:  ls.ResolveSource,
			Title:          title,
			LastPrompt:     ls.LastPrompt,
			Summary:        sumText,
			Cost:           threadCosts[k.Harness+"\x00"+k.Session],
			Local:          isLocal,
			Device:         device,
			StartedAt:      startedAt,
			LastActivityAt: lastAt,
		}
		if isLive {
			ps.PID = ls.PID
			ps.TTY = ls.TTY
			ps.Tmux = ls.TmuxPane
			ps.FocusHint = live.FocusHint(ls)
			// Never populate ResumeCommand for a live session.
		} else if isLocal {
			ps.ResumeCommand = resume.LocalCommand(k.Harness, k.Session, cwd, device, dev)
		}
		sessions = append(sessions, ps)
	}

	// Count visible live sessions and flag shared-checkout collisions using
	// the unfiltered checkoutLive map computed before --harness/--repo/--branch.
	liveCount := 0
	collidingCheckouts := map[string]struct{}{}
	for i := range sessions {
		if !sessions[i].Live {
			continue
		}
		liveCount++
		ck := firstNonEmpty(sessions[i].Worktree, sessions[i].Cwd)
		if ck != "" && checkoutLive[ck] > 1 {
			sessions[i].SharedCheckout = true
			collidingCheckouts[ck] = struct{}{}
		}
	}
	collisions := len(collidingCheckouts)

	slices.SortFunc(sessions, comparePSSessions)

	// Group by (Repo, Worktree, Branch), preserving highest-priority order.
	type groupKey struct{ repo, worktree, branch string }
	groupIdx := map[groupKey]int{}
	groups := []PSGroup{}
	for _, ps := range sessions {
		gk := groupKey{ps.Repo, firstNonEmpty(ps.Worktree, ps.Cwd), ps.Branch}
		idx, ok := groupIdx[gk]
		if !ok {
			idx = len(groups)
			groupIdx[gk] = idx
			groups = append(groups, PSGroup{
				Repo:     ps.Repo,
				Worktree: gk.worktree,
				Branch:   ps.Branch,
			})
		}
		groups[idx].Sessions = append(groups[idx].Sessions, ps)
		if ps.Live {
			groups[idx].LiveCount++
		}
		if ps.SharedCheckout {
			groups[idx].Collision = true
		}
	}

	if sessions == nil {
		sessions = []PSSession{}
	}
	return PSReport{
		GeneratedAt: now,
		LiveCount:   liveCount,
		Collisions:  collisions,
		Groups:      groups,
		Sessions:    sessions,
	}, nil
}

func stateRank(st live.TurnState) int {
	switch st {
	case live.StateNeedsYou:
		return 0
	case live.StateWorking:
		return 1
	case live.StateWaiting:
		return 2
	default:
		return 3
	}
}

func comparePSSessions(a, b PSSession) int {
	if ra, rb := stateRank(a.State), stateRank(b.State); ra != rb {
		return ra - rb
	}
	var ta, tb time.Time
	if a.LastActivityAt != nil {
		ta = *a.LastActivityAt
	}
	if b.LastActivityAt != nil {
		tb = *b.LastActivityAt
	}
	if ta.After(tb) {
		return -1
	}
	if tb.After(ta) {
		return 1
	}
	if c := strings.Compare(a.Harness, b.Harness); c != 0 {
		return c
	}
	return strings.Compare(a.Session, b.Session)
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
