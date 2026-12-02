package cli

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/hooks"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/scanner"
	"github.com/allanclempe/skein/internal/summary"
)

// SummarizeResult is what `skein summarize` did.
type SummarizeResult struct {
	Mode string `json:"mode"`
	// Sessions is how many sessions were read.
	Sessions int `json:"sessions"`
	// Written counts the summary.written recorded, by source in LLM and
	// Heuristic.
	Written   int `json:"written"`
	LLM       int `json:"llm"`
	Heuristic int `json:"heuristic"`
	// UpToDate counts the sessions whose summary needed nothing.
	UpToDate int `json:"up_to_date"`
	// Unreadable counts the sessions whose transcript is gone or holds
	// nothing yet.
	Unreadable int    `json:"unreadable"`
	Commit     string `json:"commit,omitempty"`
}

func newSummarizeCmd(opts *options) *cobra.Command {
	var (
		missing bool
		mode    string
		harness string
		jsonOut bool
	)
	cmd := &cobra.Command{
		Use:   "summarize [<session-id> | --missing]",
		Short: "Write or upgrade the handoff summary of sessions",
		Long: `Write the handoff summary of one session, or with --missing of every
session the index knows whose summary is missing or out of date, from its
transcript (ADR 0020, ADR 0029). Only summary.written is recorded.

--mode is [summary] mode of config.toml by default; --mode llm asks the LLM
configured in [summary] (provider, model, base_url, api_key_env), and
--mode heuristic uses the offline heuristic. An LLM summary is written over
no summary, a heuristic one, or an LLM one older than the session's last
change; when the LLM fails (offline, no key, rate limit, timeout) the
heuristic writes it and the reason is printed and logged to hook.log. The
heuristic never replaces an LLM's summary. A session whose summary is up to
date is skipped, so running it again writes nothing.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if (len(args) == 1) == missing {
				return errors.New("name one session, or pass --missing")
			}
			ctx := cmd.Context()
			d, err := openData(ctx, opts)
			if err != nil {
				return err
			}
			defer d.Close()
			cfg, err := config.Load(d.home)
			if err != nil {
				return err
			}
			sc := cfg.Summary
			switch mode {
			case "":
				if !sc.Enabled() {
					return errors.New("summaries are off in config.toml ([summary] mode = \"off\"); pass --mode heuristic or --mode llm")
				}
			case config.SummaryHeuristic, config.SummaryLLM:
				sc.Mode = mode
			default:
				return fmt.Errorf("invalid --mode %q: use %q or %q", mode, config.SummaryHeuristic, config.SummaryLLM)
			}
			res := SummarizeResult{Mode: config.SummaryHeuristic}
			if sc.LLM() {
				res.Mode = config.SummaryLLM
			}

			if _, err := d.index.Sync(ctx, d.store); err != nil {
				return err
			}
			threads, err := d.index.Threads(ctx, index.ThreadFilter{Dismissed: true})
			if err != nil {
				return err
			}
			if len(args) == 1 {
				if threads, err = pickThread(threads, args[0], harness); err != nil {
					return err
				}
			} else if harness != "" {
				threads = filterHarness(threads, harness)
			}

			var reports []scanner.SessionReport
			for _, th := range threads {
				rep, err := hooks.ReadSession(ctx, th.Harness, th.Session, th.Path)
				if err != nil || rep.Digest == nil {
					if len(args) == 1 {
						if err == nil || hooks.IsNoSession(err) {
							return fmt.Errorf("session %s has nothing to summarize yet", th.Session)
						}
						return fmt.Errorf("read session %s: %w", th.Session, err)
					}
					res.Unreadable++
					continue
				}
				reports = append(reports, rep)
			}
			res.Sessions = len(reports)

			log := hooks.NewLogger(d.home)
			errOut := cmd.ErrOrStderr()
			p := summary.New(sc, func(format string, a ...any) {
				log.Printf(format, a...)
				fmt.Fprintf(errOut, "skein: "+format+"\n", a...)
			})
			decide, prepare := p.Funcs(summary.Manual)
			var mu sync.Mutex
			sources := map[[2]string]string{}
			runner := scanner.NewRunner(d.store, d.index, d.home)
			runner.Prepare = prepare
			runner.Summarize = func(rep scanner.SessionReport, have *index.Summary) scanner.SummaryDecision {
				dec := decide(rep, have)
				mu.Lock()
				defer mu.Unlock()
				if dec.Write != nil {
					sources[[2]string{rep.Harness, rep.Session}] = dec.Write.Source
				} else {
					delete(sources, [2]string{rep.Harness, rep.Session})
				}
				return dec
			}
			if len(reports) > 0 {
				run, err := runner.Summaries(ctx, reports)
				if err != nil {
					return err
				}
				res.Commit = run.Commit
			}
			for _, src := range sources {
				res.Written++
				if src == summary.SourceLLM {
					res.LLM++
				} else {
					res.Heuristic++
				}
			}
			res.UpToDate = res.Sessions - res.Written

			out := cmd.OutOrStdout()
			if jsonOut {
				return writeJSON(out, res)
			}
			if res.Written == 0 {
				fmt.Fprintf(out, "Nothing to summarize: %d sessions up to date", res.UpToDate)
			} else {
				fmt.Fprintf(out, "Wrote %d summaries (%d by the LLM, %d by the heuristic); %d sessions up to date",
					res.Written, res.LLM, res.Heuristic, res.UpToDate)
			}
			if res.Unreadable > 0 {
				fmt.Fprintf(out, ", %d without a readable transcript", res.Unreadable)
			}
			_, err = fmt.Fprintln(out, ".")
			return err
		},
	}
	fl := cmd.Flags()
	fl.BoolVar(&missing, "missing", false, "summarize every session whose summary is missing or out of date")
	fl.StringVar(&mode, "mode", "", "heuristic or llm (default: [summary] mode)")
	fl.StringVar(&harness, "harness", "", "only sessions of this harness (claude, codex, agy)")
	fl.BoolVar(&jsonOut, "json", false, "print the result as JSON")
	return cmd
}

// pickThread returns the thread whose session id is session, of harness
// when given.
func pickThread(threads []index.Thread, session, harness string) ([]index.Thread, error) {
	var found []index.Thread
	for _, th := range threads {
		if th.Session == session && (harness == "" || th.Harness == harness) {
			found = append(found, th)
		}
	}
	switch len(found) {
	case 0:
		return nil, fmt.Errorf("no session %s in the index (run skein scan first)", session)
	case 1:
		return found, nil
	}
	var names []string
	for _, th := range found {
		names = append(names, th.Harness)
	}
	return nil, fmt.Errorf("session %s exists in %s: pass --harness", session, strings.Join(names, " and "))
}

func filterHarness(threads []index.Thread, harness string) []index.Thread {
	var out []index.Thread
	for _, th := range threads {
		if th.Harness == harness {
			out = append(out, th)
		}
	}
	return out
}
