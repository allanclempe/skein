// Package cli holds skein's commands.
package cli

import (
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
)

// skipInitCheck is the annotation that lets a command, and every command
// below it, run before `skein init`. Hooks and the MCP server set it so they
// do nothing instead of failing on a machine where skein is not set up.
const skipInitCheck = "skipInitCheck"

// skipInit returns the annotations that exempt a command from the init
// guard. init, version, help, completion, hook and mcp carry them; mcp
// reports a missing init as a tool error instead.
func skipInit() map[string]string { return map[string]string{skipInitCheck: "true"} }

// options holds the global flags.
type options struct {
	home string
}

// Execute runs skein with args and returns the process exit code. version is
// the build's -ldflags version ("dev" when unset).
func Execute(args []string, stdout, stderr io.Writer, version string) int {
	root := newRootCmd(version, stdout, stderr)
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		fmt.Fprintf(stderr, "skein: %v\n", err)
		return 1
	}
	return 0
}

func newRootCmd(version string, stdout, stderr io.Writer) *cobra.Command {
	opts := &options{}
	v := resolveVersion(version, readBuildInfo)
	root := &cobra.Command{
		Use:               "skein",
		Short:             "skein bundles AI harness threads into tasks.",
		Version:           v,
		SilenceUsage:      true,
		SilenceErrors:     true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error { return requireInit(cmd, opts) },
	}
	// Set before InitDefaultCompletionCmd, which captures the output writer.
	root.SetOut(stdout)
	root.SetErr(stderr)
	root.SetVersionTemplate("skein {{.Version}}\n")
	root.PersistentFlags().StringVar(&opts.home, "home", "", "data directory (default $"+config.EnvHome+" or ~/"+config.DirName+")")

	root.AddCommand(newCommitsCmd(opts), newCostCmd(opts), newFindCmd(opts), newHookCmd(opts), newHooksCmd(), newInboxCmd(opts), newInitCmd(opts), newLogCmd(opts), newMCPCmd(opts, v), newPricesCmd(opts), newPRCmd(opts), newPSCmd(opts), newReindexCmd(opts), newResolveCmd(opts), newScanCmd(opts), newSkillCmd(), newStatusLineCmd(opts), newSummarizeCmd(opts), newSyncCmd(opts), newThreadCmd(opts), newVersionCmd(v))
	root.AddCommand(newTaskCmds(opts)...)

	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	for _, c := range root.Commands() {
		if c.Name() == "help" || c.Name() == "completion" {
			c.Annotations = skipInit()
		}
	}
	return root
}

// requireInit fails unless the data directory holds a config, for commands
// that do not carry the skipInitCheck annotation themselves or on an ancestor.
func requireInit(cmd *cobra.Command, opts *options) error {
	for c := cmd; c != nil; c = c.Parent() {
		if c.Annotations[skipInitCheck] == "true" {
			return nil
		}
	}
	home, err := config.ResolveHome(opts.home)
	if err != nil {
		return err
	}
	if _, err := config.Load(home); err != nil {
		if errors.Is(err, config.ErrNotInitialized) {
			return fmt.Errorf("%w in %s; run `skein init` first", config.ErrNotInitialized, home)
		}
		return err
	}
	return nil
}
