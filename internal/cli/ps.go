package cli

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/live"
	"github.com/allanclempe/skein/internal/task"
)

func newPSCmd(opts *options) *cobra.Command {
	var (
		asJSON   bool
		sinceStr string
		po       task.PSOptions
	)
	cmd := &cobra.Command{
		Use:   "ps",
		Short: "Show live and recent coding-agent sessions grouped by workspace",
		Long: `Show live and recent harness sessions across repositories, worktrees and
branches, with live execution state (working, needs you, waiting, ended),
current task or (no task), cost, focus anchor or resume command, and
shared-checkout collision warnings (ADR 0034).

Live sessions never show a resume command (running claude -r on a live
session forks a diverging conversation); they show their terminal/pane
anchor instead.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if sinceStr != "" {
				d, err := parseDurationDays(sinceStr)
				if err != nil {
					return err
				}
				po.Since = d
			}
			return withPricedTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				home, err := resolveHomeForCmd(opts)
				if err != nil {
					return err
				}
				po.LiveDir = live.Dir(home)
				rep, err := s.PS(ctx, po)
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), rep)
				}
				if len(rep.Sessions) == 0 {
					_, err := fmt.Fprintln(cmd.ErrOrStderr(), "No sessions.")
					return err
				}
				return writePSReport(cmd.OutOrStdout(), rep)
			})
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&po.LiveOnly, "live", "l", false, "show live sessions only")
	f.BoolVarP(&po.All, "all", "a", false, "include all ended sessions regardless of age")
	f.StringVar(&sinceStr, "since", "", "include ended sessions active within this window (e.g. 24h, 7d; default 24h)")
	f.BoolVar(&po.IncludeDismissed, "dismissed", false, "include dismissed ended sessions")
	f.StringVar(&po.Harness, "harness", "", "only sessions from this harness (claude, codex, agy)")
	f.StringVar(&po.Repo, "repo", "", "only sessions matching this repository substring")
	f.StringVar(&po.Branch, "branch", "", "only sessions matching this branch or glob")
	cmd.MarkFlagsMutuallyExclusive("live", "all")
	jsonFlag(cmd, &asJSON)
	return cmd
}

func parseDurationDays(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if strings.HasSuffix(s, "d") {
		if days, err := strconv.Atoi(strings.TrimSuffix(s, "d")); err == nil && days > 0 {
			return time.Duration(days) * 24 * time.Hour, nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid --since %q: use a positive duration such as 24h or 7d", s)
	}
	return d, nil
}

func writePSReport(w io.Writer, rep task.PSReport) error {
	for i, g := range rep.Groups {
		if i > 0 {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
		var hdr []string
		if g.Repo != "" {
			hdr = append(hdr, g.Repo)
		}
		if g.Worktree != "" {
			hdr = append(hdr, g.Worktree)
		}
		if g.Branch != "" {
			hdr = append(hdr, "("+g.Branch+")")
		}
		if g.Collision {
			hdr = append(hdr, "[⚠ shared checkout]")
		}
		if len(hdr) == 0 {
			hdr = append(hdr, "(unknown workspace)")
		}
		if _, err := fmt.Fprintln(w, strings.Join(hdr, "  ")); err != nil {
			return err
		}
		tw := newTable(w)
		for _, s := range g.Sessions {
			badge := "(no task)"
			if s.Task != nil {
				badge = "[" + s.Task.ShortID + " " + s.Task.Title + "]"
			}
			where := s.FocusHint
			if !s.Live {
				if !s.Local && s.Device != "" {
					where = "on " + s.Device
				} else {
					where = "ended"
				}
			}
			label := s.Title
			if s.Live && s.LastPrompt != "" && label == "" {
				label = s.LastPrompt
			}
			costStr := none
			if s.Cost != (task.Spend{}) {
				costStr = cost(s.Cost)
			}
			fmt.Fprintf(tw, "  %s\t%s %s\t%s\t%s\t%s\t%s\n",
				psStateBadge(s.State, s.LastActivityAt, rep.GeneratedAt),
				s.Harness, s.Session, badge, costStr, orNone(where), orNone(label))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		for _, s := range g.Sessions {
			if s.ResumeCommand != "" {
				if _, err := fmt.Fprintf(w, "    resume (%s %s): %s\n", s.Harness, s.Session, s.ResumeCommand); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func psStateBadge(st live.TurnState, last *time.Time, now time.Time) string {
	switch st {
	case live.StateNeedsYou:
		return "! needs you"
	case live.StateWorking:
		return "● working"
	case live.StateWaiting:
		return "◐ waiting"
	default:
		if last != nil && !last.IsZero() && now.After(*last) {
			return "○ " + shortAge(now.Sub(*last))
		}
		return "○ ended"
	}
}

func shortAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}
