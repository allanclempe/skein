package hooks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/inbox"
	"github.com/allanclempe/skein/internal/live"
	"github.com/allanclempe/skein/internal/task"
)

// NudgeBudget is how long the nudge may take on Stop's synchronous path
// (ADR 0024). Past it, the nudge gives up without asking or recording
// anything, and a later Stop tries again.
const NudgeBudget = 15 * time.Millisecond

// nudgeHarnesses are the harnesses known to show the user a Stop hook's
// systemMessage. Codex is left out: its recorded hook contract (ADR 0018)
// does not establish that it renders one on Stop, so it is never nudged
// and its threads are never marked as asked.
var nudgeHarnesses = map[string]bool{event.HarnessClaude: true}

// Stop is the handler of Stop: it updates live state to waiting, nudges the
// user once to attach a substantial unattached session (Nudge), then hands
// the transcript to a detached worker (Detach). A failed nudge or spawn is
// logged and never keeps the other from happening; a nudge past its budget
// is not logged.
func (c *Capture) Stop(ctx context.Context, in HookInput) (HookOutput, error) {
	if in.SessionID != "" {
		c.updateLive(in, func(s *live.State) {
			s.State = live.StateWaiting
			s.Notification = ""
		})
	}
	msg, err := c.Nudge(ctx, in)
	// Running past its own budget is how the nudge degrades on a slow
	// disk: silently, to try again on a later Stop.
	if err != nil && !(errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil) {
		c.Log.Printf("%s %s: nudge: %v", in.Harness, in.NativeEvent, err)
	}
	out, err := c.Detach(ctx, in)
	if err != nil {
		if msg == "" {
			return out, err
		}
		c.Log.Printf("%s %s: %v", in.Harness, in.NativeEvent, err)
	}
	out.SystemMessage = msg
	return out, nil
}

// Nudge returns the one-line message asking the user to attach the
// session in, or "" (ADR 0024). It asks only when the harness shows Stop
// messages, the thread is unattached (seen, not dismissed, no segment),
// it was never asked before (thread_local.attach_prompted_at), and its
// unclaimed cost reaches [inbox] prompt_min_cost_usd or its turns
// prompt_min_turns. It then proposes the open task the thread alone
// matches (inbox.Service.MatchThread) and records that it asked, at most
// once per thread even across concurrent Stops.
//
// It reads the index as it is, within NudgeBudget, without syncing it or
// reading the transcript: cost and turns are what the previous Stop's
// worker recorded, so the nudge lags the session by one turn.
func (c *Capture) Nudge(ctx context.Context, in HookInput) (string, error) {
	if !nudgeHarnesses[in.Harness] || in.SessionID == "" {
		return "", nil
	}
	budget := c.NudgeBudget
	if budget <= 0 {
		budget = NudgeBudget
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	d, closeData, err := c.Open(ctx)
	if err != nil {
		return "", err
	}
	defer closeData()
	th, ok, err := d.Index.UnattachedThread(ctx, in.Harness, in.SessionID)
	if err != nil || !ok {
		return "", err
	}
	local, _, err := d.Index.ThreadLocalOf(ctx, in.Harness, in.SessionID)
	if err != nil || !local.AttachPromptedAt.IsZero() {
		return "", err
	}
	cfg := c.Config
	if cfg == nil {
		cfg = &config.Config{}
	}
	spend, err := d.Tasks.UnclaimedThreadSpend(ctx, task.ThreadRef{Harness: in.Harness, Session: in.SessionID})
	if err != nil {
		return "", err
	}
	byTurns := local.Turns != nil && *local.Turns >= cfg.Inbox.MinTurns()
	byCost := spend.CostUSD != nil && *spend.CostUSD >= cfg.Inbox.MinCostUSD()
	if !byTurns && !byCost {
		return "", nil
	}
	match, err := inbox.New(d.Store, d.Index, d.Tasks, cfg).MatchThread(ctx, th)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if asked, err := d.Index.MarkAttachPrompted(ctx, in.Harness, in.SessionID, c.now()); err != nil || !asked {
		return "", err
	}
	return NudgeMessage(in.SessionID, spend, local.Turns, match), nil
}

func (c *Capture) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// NudgeMessage is the one line asking to attach the session: its cost and
// turns as far as known, and the command attaching it to match, or
// pointing to `skein inbox` when no open task matches.
func NudgeMessage(session string, spend task.Spend, turns *int, match *inbox.TaskMatch) string {
	var facts []string
	if spend.CostUSD != nil {
		approx := ""
		if spend.Estimated {
			approx = "~"
		}
		facts = append(facts, fmt.Sprintf("%s$%.2f", approx, *spend.CostUSD))
	}
	if turns != nil {
		facts = append(facts, plural(*turns, "turn", "turns"))
	}
	msg := "[skein] This session is on no task"
	if len(facts) > 0 {
		msg += " (" + strings.Join(facts, ", ") + ")"
	}
	if match == nil {
		return msg + ". Attach it: skein inbox"
	}
	return fmt.Sprintf("%s. Likely %q: skein inbox attach %s %s", msg, match.Title, ShellQuote(session), match.ShortID)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
