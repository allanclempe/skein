package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/mcpserver"
)

func newMCPCmd(opts *options, version string) *cobra.Command {
	var debug bool
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the MCP server for agents on stdin and stdout",
		Long: `Run skein's MCP server over stdio, for an agent harness to start. Its tools
find, show, start, link, switch to and resume tasks. Register it once:

  claude mcp add -s user skein -- skein mcp
  codex mcp add skein -- skein mcp

Standard output carries only JSON-RPC; logs go to standard error (--debug
logs every call). Before skein init, every tool call fails with a message
saying so, rather than the server failing to start.`,
		Args:        cobra.NoArgs,
		Annotations: skipInit(),
		RunE: func(cmd *cobra.Command, _ []string) error {
			level := slog.LevelWarn
			if debug {
				level = slog.LevelDebug
			}
			logger := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), &slog.HandlerOptions{Level: level}))
			srv := mcpserver.New(mcpserver.Options{
				Version: version,
				Open:    func(ctx context.Context) (*mcpserver.Backend, error) { return openBackend(ctx, opts) },
				Logger:  logger,
			})

			out := cmd.OutOrStdout()
			if out == os.Stdout {
				// The transport keeps the real stdout; anything else
				// printed in this process lands on stderr instead of
				// corrupting the JSON-RPC stream.
				os.Stdout = os.Stderr
				defer func() { os.Stdout = out.(*os.File) }()
			}
			t := &mcp.IOTransport{Reader: io.NopCloser(cmd.InOrStdin()), Writer: nopCloser{out}}
			logger.Debug("skein mcp started", "version", version)
			err := srv.Run(cmd.Context(), t)
			if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		},
	}
	cmd.Flags().BoolVar(&debug, "debug", false, "log every tool call to stderr")
	return cmd
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

// openBackend opens the data directory for one MCP tool call, with the
// task service estimating cost from the price table.
func openBackend(ctx context.Context, opts *options) (*mcpserver.Backend, error) {
	home, err := config.ResolveHome(opts.home)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(home)
	if err != nil {
		if errors.Is(err, config.ErrNotInitialized) {
			return nil, fmt.Errorf("%w in %s", config.ErrNotInitialized, home)
		}
		return nil, err
	}
	d, err := openData(ctx, opts)
	if err != nil {
		return nil, err
	}
	s, warning, err := d.pricedTasks()
	if err != nil {
		d.Close()
		return nil, err
	}
	return &mcpserver.Backend{Tasks: s, Config: cfg, PricingWarning: warning, Close: d.Close}, nil
}
