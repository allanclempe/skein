package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/live"
	"github.com/allanclempe/skein/internal/task"
)

func newStatusLineCmd(opts *options) *cobra.Command {
	var (
		asJSON bool
		so     task.StatusLineOptions
	)
	cmd := &cobra.Command{
		Use:   "statusline",
		Short: "Print a fast one-line status for Claude Code, tmux, or shell prompts",
		Long: `Print a single-line status of the current coding-agent session (or a
live summary across all sessions with --summary), reading runtime files and
the local index without syncing the event log so it stays under ~10 ms
(ADR 0034).

When stdin is piped JSON (as Claude Code's statusLine command sends),
session_id and cwd are read from it automatically. Exits 0 silently before
skein init so status bars never display errors.`,
		Args:        cobra.NoArgs,
		Annotations: skipInit(),
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := config.ResolveHome(opts.home)
			if err != nil {
				return nil
			}
			cfg, err := config.Load(home)
			if err != nil {
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), task.StatusLine{})
				}
				return nil
			}
			so.LiveDir = live.Dir(home)
			if so.SummaryMode {
				// Summary mode only inspects live runtime files: never block on
				// stdin or open SQLite/price tables.
				sl, err := task.SummaryStatusLine(so.LiveDir, nil, nil)
				if err != nil {
					return nil
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), sl)
				}
				if sl.Text != "" {
					_, err = fmt.Fprintln(cmd.OutOrStdout(), sl.Text)
					return err
				}
				return nil
			}
			// Read piped JSON stdin (e.g. Claude Code statusLine payload) when present.
			if so.Session == "" || so.Cwd == "" {
				readStatusLineStdin(cmd.InOrStdin(), &so)
			}
			if so.Session == "" {
				so.Session = firstEnv("CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "AGY_CONVERSATION_ID", "SKEIN_SESSION")
			}
			if so.Harness == "" {
				so.Harness = strings.TrimSpace(os.Getenv("SKEIN_HARNESS"))
			}
			if so.TmuxPane == "" {
				so.TmuxPane = strings.TrimSpace(os.Getenv("TMUX_PANE"))
			}
			if so.Cwd == "" {
				so.Cwd, _ = os.Getwd()
			}

			d, err := openData(cmd.Context(), opts)
			if err != nil {
				return nil
			}
			defer d.Close()
			s := d.tasks()
			s.IgnoredBranches = cfg.Resolve.IgnoredBranches()
			if prices, _ := loadPricesLeniently(home, cfg); prices != nil {
				s.Estimate = task.TableEstimator(prices)
			}
			sl, err := s.StatusLine(cmd.Context(), so)
			if err != nil {
				return nil
			}
			if asJSON {
				return writeJSON(cmd.OutOrStdout(), sl)
			}
			if sl.Text != "" {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), sl.Text)
				return err
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&so.Session, "session", "", "session id (defaults to stdin JSON or harness env vars)")
	f.StringVar(&so.Harness, "harness", "", "harness name (claude, codex, agy)")
	f.StringVar(&so.Cwd, "cwd", "", "working directory to match a live session")
	f.StringVar(&so.TmuxPane, "pane", "", "tmux pane id (defaults to $TMUX_PANE)")
	f.BoolVar(&so.SummaryMode, "summary", false, "summarize live session counts instead of one session")
	jsonFlag(cmd, &asJSON)
	return cmd
}

func readStatusLineStdin(r io.Reader, so *task.StatusLineOptions) {
	if f, ok := r.(*os.File); ok {
		info, err := f.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice != 0 {
			return
		}
	}
	raw, err := io.ReadAll(io.LimitReader(r, 64<<10))
	if err != nil || len(raw) == 0 {
		return
	}
	var payload struct {
		SessionID      string `json:"session_id"`
		ConversationID string `json:"conversationId"`
		Cwd            string `json:"cwd"`
		Workspace      struct {
			CurrentDir string `json:"current_dir"`
		} `json:"workspace"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return
	}
	if so.Session == "" {
		if payload.SessionID != "" {
			so.Session = payload.SessionID
		} else if payload.ConversationID != "" {
			so.Session = payload.ConversationID
		}
	}
	if so.Cwd == "" {
		if payload.Cwd != "" {
			so.Cwd = payload.Cwd
		} else if payload.Workspace.CurrentDir != "" {
			so.Cwd = payload.Workspace.CurrentDir
		}
	}
}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

func resolveHomeForCmd(opts *options) (string, error) {
	return config.ResolveHome(opts.home)
}
