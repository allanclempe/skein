package cli

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/hooks"
	"github.com/allanclempe/skein/internal/scanner"
	"github.com/allanclempe/skein/internal/summary"
	// Built-in scan sources register themselves.
	_ "github.com/allanclempe/skein/internal/scanner/agy"
	_ "github.com/allanclempe/skein/internal/scanner/claude"
	_ "github.com/allanclempe/skein/internal/scanner/codex"
)

// scanSources is the registry `skein scan` runs; tests replace it.
var scanSources = scanner.Sources

func newScanCmd(opts *options) *cobra.Command {
	var (
		names   []string
		paths   []string
		run     scanner.Options
		jsonOut bool
	)
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Backfill harness sessions from their transcripts",
		Long: `Read the sessions harnesses left on disk and record what the event log is
missing: threads hooks never saw, usage totals that changed (ADR 0011), and
the handoff summary of sessions idle for [summary] idle_minutes (default 5)
whose summary is missing or out of date (ADR 0020). A session still active is
read again by the next scan; a summary an LLM wrote is never replaced by the
heuristic. With [summary] mode = "llm", idle sessions are summarized by the
LLM instead, falling back to the heuristic when it fails (ADR 0029); a dry
run never calls it.

Files parsed before and unchanged since (same size and modification time) are
skipped, using the local cache scan-state.json; --full re-parses everything.
Either way, only what differs from the index is written, in one batch, so
running scan again records nothing new. Cost is never estimated here.

--source limits the scan to some sources (comma separated); --path scans
these directories instead of each source's default ones; --dry-run reports
what would be recorded and writes nothing.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			sources, err := scanSources.Select(names)
			if err != nil {
				return err
			}
			for _, p := range paths {
				abs, err := filepath.Abs(p)
				if err != nil {
					return err
				}
				run.Roots = append(run.Roots, abs)
			}
			out := cmd.OutOrStdout()
			if len(sources) == 0 {
				const msg = "No scan sources are registered yet; nothing to scan."
				if jsonOut {
					fmt.Fprintln(cmd.ErrOrStderr(), msg)
					return writeJSON(out, scanner.Result{Sources: []scanner.SourceResult{}, DryRun: run.DryRun})
				}
				_, err := fmt.Fprintln(out, msg)
				return err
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
			runner := scanner.NewRunner(d.store, d.index, d.home)
			runner.Config = cfg
			runner.BackfillBranches = true
			indexPrompts := cfg.Index.IndexPromptsEnabled()
			runner.IndexPrompts = &indexPrompts
			runner.Summarize, runner.Prepare = summary.New(cfg.Summary, hooks.NewLogger(d.home).Printf).Funcs(summary.Scan)
			res, err := runner.Run(ctx, sources, run)
			if err != nil {
				return err
			}
			if jsonOut {
				return writeJSON(out, res)
			}
			for _, s := range res.Sources {
				fmt.Fprintf(out, "%s: %d files parsed, %d unchanged, %d sessions: %d thread.seen, %d usage.reported, %d summary.written\n",
					s.Source, s.FilesParsed, s.FilesUnchanged, s.Sessions, s.ThreadsSeen, s.UsageReported, s.SummaryWritten)
			}
			switch {
			case res.Events == 0:
				_, err = fmt.Fprintln(out, "Nothing new to record.")
			case res.DryRun:
				_, err = fmt.Fprintf(out, "Dry run: would record %d events.\n", res.Events)
			default:
				_, err = fmt.Fprintf(out, "Recorded %d events.\n", res.Events)
			}
			return err
		},
	}
	fl := cmd.Flags()
	fl.StringSliceVar(&names, "source", nil, "sources to scan, comma separated (default: all)")
	fl.StringArrayVar(&paths, "path", nil, "directory to scan instead of the sources' defaults (repeatable)")
	fl.BoolVar(&run.Full, "full", false, "ignore the cache and re-parse every input")
	fl.BoolVar(&run.DryRun, "dry-run", false, "report what would be recorded without writing")
	fl.BoolVar(&jsonOut, "json", false, "print the result as JSON")
	return cmd
}
