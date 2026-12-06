package task

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/format"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/live"
)

// StatusLineOptions configure Service.StatusLine (ADR 0034).
type StatusLineOptions struct {
	LiveDir     string
	Session     string
	Harness     string
	Cwd         string
	TmuxPane    string
	SummaryMode bool
	Now         func() time.Time
	IsAlive     func(pid int, startTicks uint64) bool
}

// StatusLine is the fast (<10 ms) status readout for Claude Code's
// statusLine, tmux status bar, shell prompts, or desktop bar widgets.
type StatusLine struct {
	Found          bool           `json:"found"`
	Harness        string         `json:"harness,omitempty"`
	Session        string         `json:"session,omitempty"`
	State          live.TurnState `json:"state,omitempty"`
	Task           *TaskRef       `json:"task,omitempty"`
	Tickets        []string       `json:"tickets,omitempty"`
	Branch         string         `json:"branch,omitempty"`
	ResolveSource  string         `json:"resolve_source,omitempty"`
	SharedCheckout bool           `json:"shared_checkout,omitempty"`
	Cost           Spend          `json:"cost"`
	// Summary counts (populated in SummaryMode).
	Working  int `json:"working,omitempty"`
	NeedsYou int `json:"needs_you,omitempty"`
	Waiting  int `json:"waiting,omitempty"`
	// Text is the single-line rendered status string.
	Text string `json:"text"`
}

// SummaryStatusLine computes the aggregate live-session statusline directly
// from live runtime files without opening SQLite or reading stdin.
func SummaryStatusLine(liveDir string, nowFn func() time.Time, isAlive func(pid int, startTicks uint64) bool) (StatusLine, error) {
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	states, err := live.List(liveDir)
	if err != nil {
		return StatusLine{}, err
	}
	var out StatusLine
	alive := 0
	for _, st := range states {
		ds := live.DeriveState(st, now, isAlive)
		if ds == live.StateEnded {
			continue
		}
		alive++
		switch ds {
		case live.StateWorking:
			out.Working++
		case live.StateNeedsYou:
			out.NeedsYou++
		case live.StateWaiting:
			out.Waiting++
		}
	}
	out.Found = alive > 0
	var parts []string
	if out.NeedsYou > 0 {
		parts = append(parts, fmt.Sprintf("%d needs you", out.NeedsYou))
	}
	if out.Working > 0 {
		parts = append(parts, fmt.Sprintf("%d working", out.Working))
	}
	if out.Waiting > 0 {
		parts = append(parts, fmt.Sprintf("%d waiting", out.Waiting))
	}
	if len(parts) == 0 {
		out.Text = "0 live"
	} else {
		out.Text = strings.Join(parts, " · ")
	}
	return out, nil
}

// StatusLine reads live runtime files and the local SQLite index WITHOUT
// syncing the event log, keeping latency well under 10 ms (ADR 0034).
func (s *Service) StatusLine(ctx context.Context, opts StatusLineOptions) (StatusLine, error) {
	if opts.SummaryMode {
		return SummaryStatusLine(opts.LiveDir, opts.Now, opts.IsAlive)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	states, err := live.List(opts.LiveDir)
	if err != nil {
		return StatusLine{}, err
	}

	// Derive state for every live file and count checkouts for collision detection.
	type activeItem struct {
		st    live.State
		state live.TurnState
	}
	var aliveItems []activeItem
	checkoutCount := map[string]int{}
	for _, st := range states {
		ds := live.DeriveState(st, now, opts.IsAlive)
		if ds == live.StateEnded {
			continue
		}
		aliveItems = append(aliveItems, activeItem{st: st, state: ds})
		if ck := firstNonEmpty(st.Worktree, st.Cwd); ck != "" {
			checkoutCount[ck]++
		}
	}

	// Pick the matching session: explicit session id > tmux pane > cwd.
	var picked *activeItem
	if opts.Session != "" {
		for i := range aliveItems {
			a := &aliveItems[i]
			if a.st.Session == opts.Session && (opts.Harness == "" || a.st.Harness == opts.Harness) {
				picked = a
				break
			}
		}
		if picked == nil {
			// Fall back to any live file (even if ended) or index thread.
			for _, st := range states {
				if st.Session == opts.Session && (opts.Harness == "" || st.Harness == opts.Harness) {
					ds := live.DeriveState(st, now, opts.IsAlive)
					picked = &activeItem{st: st, state: ds}
					break
				}
			}
		}
	}
	if picked == nil && opts.TmuxPane != "" {
		for i := range aliveItems {
			a := &aliveItems[i]
			if a.st.TmuxPane == opts.TmuxPane && (picked == nil || a.st.UpdatedAt.After(picked.st.UpdatedAt)) {
				picked = a
			}
		}
	}
	if picked == nil && opts.Cwd != "" {
		cleanCwd := filepath.Clean(opts.Cwd)
		for i := range aliveItems {
			a := &aliveItems[i]
			if sameOrUnder(cleanCwd, a.st.Cwd) || sameOrUnder(cleanCwd, a.st.Worktree) {
				if picked == nil || a.st.UpdatedAt.After(picked.st.UpdatedAt) {
					picked = a
				}
			}
		}
	}

	var out StatusLine
	if picked != nil {
		out.Found = true
		out.Harness = picked.st.Harness
		out.Session = picked.st.Session
		out.State = picked.state
		out.Branch = picked.st.Branch
		out.ResolveSource = picked.st.ResolveSource
		if ck := firstNonEmpty(picked.st.Worktree, picked.st.Cwd); ck != "" && checkoutCount[ck] > 1 {
			out.SharedCheckout = true
		}
		if picked.st.TaskID != "" {
			out.Task = &TaskRef{ID: picked.st.TaskID, ShortID: picked.st.TaskShortID, Title: picked.st.TaskTitle}
		}
	} else if opts.Session != "" {
		// Try reading directly from SQLite without syncing.
		var th index.Thread
		var ok bool
		if opts.Harness != "" {
			th, ok, _ = s.index.Thread(ctx, opts.Harness, opts.Session)
		} else {
			threads, _ := s.index.Threads(ctx, index.ThreadFilter{Dismissed: true})
			for _, t := range threads {
				if t.Session == opts.Session {
					th, ok = t, true
					break
				}
			}
		}
		if !ok {
			return out, nil
		}
		out.Found = true
		out.Harness = th.Harness
		out.Session = th.Session
		out.State = live.StateEnded
		out.Branch = th.Branch
	} else {
		return out, nil
	}

	// Enrich task + tickets + spend from SQLite without syncing.
	if st, err := s.index.SessionState(ctx, out.Harness, out.Session); err == nil {
		if st.Detached {
			out.Task = nil
		} else if st.HasTask {
			short := ""
			if out.Task != nil && out.Task.ID == st.Task.ID {
				short = out.Task.ShortID
			}
			if short == "" && len(st.Task.ID) >= 8 {
				short = strings.ToLower(st.Task.ID[len(st.Task.ID)-8:])
			}
			out.Task = &TaskRef{ID: st.Task.ID, ShortID: short, Title: st.Task.Title}
		}
	}
	if out.Task != nil {
		if links, err := s.index.TicketLinks(ctx, out.Task.ID); err == nil {
			for _, l := range links {
				out.Tickets = append(out.Tickets, l.Key)
			}
		}
		if rows, err := s.usage(ctx, index.UsageFilter{Task: out.Task.ID}); err == nil {
			out.Cost = total(rows)
		}
	} else {
		if rows, err := s.usage(ctx, index.UsageFilter{Harness: out.Harness, Session: out.Session}); err == nil {
			out.Cost = total(rows)
		}
	}

	out.Text = formatStatusLineText(out)
	return out, nil
}

func formatStatusLineText(sl StatusLine) string {
	var parts []string
	if sl.Task != nil {
		label := sl.Task.ShortID
		if len(sl.Tickets) > 0 {
			label = sl.Tickets[0]
		} else if sl.Task.Title != "" {
			label = sl.Task.ShortID + " " + clipTitle(sl.Task.Title, 32)
		}
		if sl.ResolveSource == "branch" && sl.Branch != "" {
			label += " (via branch " + sl.Branch + ")"
		}
		parts = append(parts, label)
	} else {
		parts = append(parts, "⚠ untasked")
	}
	if sl.Cost != (Spend{}) {
		parts = append(parts, format.USD(sl.Cost.CostUSD, sl.Cost.Estimated, sl.Cost.Unknown))
	}
	if sl.SharedCheckout {
		parts = append(parts, "⚠ shared")
	}
	return strings.Join(parts, " · ")
}

func sameOrUnder(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	root = filepath.Clean(root)
	if path == root {
		return true
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
