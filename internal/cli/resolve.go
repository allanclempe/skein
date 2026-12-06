package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/resolve"
)

func newResolveCmd(opts *options) *cobra.Command {
	var (
		in       resolve.Input
		readOnly bool
		format   string
	)
	cmd := &cobra.Command{
		Use:   "resolve",
		Short: "Find and record the task a harness session works on",
		Long: `Find the task a harness session works on, in order: the task the session is
already on, the task of the branch or linked worktree it runs in, or the task
linked to a configured ticket key in its branch name, created when none is
(ADR 0009). It records the outcome in one batch: the task it creates, the
thread when it is new or its cwd or branch changed, and a segment when the
session moves onto the task. Running it again records nothing new.

--format json (the default) prints the resolution, what was recorded, the task
at a glance and the context line; --format context prints only the context
line, nothing when the session is unattached. --read-only records nothing.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "json" && format != "context" {
				return fmt.Errorf("--format %q: want json or context", format)
			}
			if in.Cwd == "" {
				wd, err := os.Getwd()
				if err != nil {
					return err
				}
				in.Cwd = wd
			}
			abs, err := filepath.Abs(in.Cwd)
			if err != nil {
				return err
			}
			in.Cwd = abs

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
			in.Device = d.store.Device()

			rec := resolve.NewRecorder(d.store, d.index, cfg)
			var (
				res      resolve.Resolution
				recorded resolve.Recorded
			)
			if readOnly {
				res, err = rec.Peek(ctx, in)
			} else {
				res, recorded, err = rec.Record(ctx, in)
			}
			if err != nil {
				return err
			}
			// Hooks fail open: a broken price table only shows in the JSON.
			tasks, pricingErr, err := d.pricedTasks()
			if err != nil {
				return err
			}
			report, err := resolve.NewReport(ctx, tasks, d.index, in, res, recorded)
			if err != nil {
				return err
			}
			if pricingErr != nil {
				report.PricingError = pricingErr.Error()
			}
			if format == "json" {
				return writeJSON(cmd.OutOrStdout(), report)
			}
			if report.Context == "" {
				return nil
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), report.Context)
			return err
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&in.Cwd, "cwd", "", "the session's working directory (default: the current one)")
	fl.StringVar(&in.Branch, "branch", "", "the branch, instead of the one checked out in --cwd")
	fl.StringVar(&in.Session, "session", "", "the harness's session id")
	fl.StringVar(&in.Harness, "harness", "", "the harness: claude, codex or agy")
	fl.BoolVar(&readOnly, "read-only", false, "resolve without recording anything")
	fl.StringVar(&format, "format", "json", "output: json or context")
	return cmd
}
