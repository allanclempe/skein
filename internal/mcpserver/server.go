// Package mcpserver is skein's MCP server: seven tools that let an agent
// find, show, start, link, switch to, detach from and resume tasks (ADR 0019,
// ADR 0037).
//
// The server is stateless between calls: every call opens the data
// directory, folds what other processes and devices appended since the
// index was last synced, answers and closes it again, so another process's
// write is visible to the next call. Writes go through the task service,
// under the store lock.
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/task"
)

// Backend is the opened data directory one call works on.
type Backend struct {
	// Tasks is the task service, estimating cost from the price table.
	Tasks *task.Service
	// Config is the data directory's config.toml.
	Config *config.Config
	// PricingWarning says why the price table could not be loaded in
	// full (ADR 0015); nil when it was.
	PricingWarning error
	// Close releases the backend.
	Close func() error
}

// Options configure the server.
type Options struct {
	// Version is skein's version, reported to clients.
	Version string
	// Open opens the data directory for one call. It fails with an error
	// wrapping config.ErrNotInitialized before `skein init`.
	Open func(ctx context.Context) (*Backend, error)
	// Logger receives the server's logs; nil discards them. It must never
	// write to the transport's stdout.
	Logger *slog.Logger
}

// instructions tell the client what the tools are for.
const instructions = `skein bundles AI harness threads (Claude Code, Codex and Antigravity CLI sessions) into tasks.
Use find_tasks to look for earlier work, show_task to read a task's threads and their handoff summaries,
start_task to create (or reuse, for a ticket) the task this session works on, link_ticket to link a ticket,
switch_task to move this session onto another task, detach to detach this session back to untasked/ad-hoc
when it is unrelated to the bound task, and resume_thread to get the command that resumes a thread.
This session's id is in the [skein] context line at session start, as session:<id>.`

// New returns the server with its seven tools.
func New(opts Options) *mcp.Server {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "skein", Title: "skein", Version: opts.Version},
		&mcp.ServerOptions{Instructions: instructions, Logger: opts.Logger})
	h := &handlers{open: opts.Open, log: opts.Logger}
	h.register(s)
	return s
}

type handlers struct {
	open func(ctx context.Context) (*Backend, error)
	log  *slog.Logger
}

// call wraps a typed tool handler: it opens the backend, runs fn, closes
// the backend and turns errors into tool errors the agent can read.
func call[In, Out any](h *handlers, name string, fn func(context.Context, *Backend, In) (Out, error)) mcp.ToolHandlerFor[In, Out] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		start := time.Now()
		var zero Out
		out, err := func() (Out, error) {
			if h.open == nil {
				return zero, errors.New("skein: the MCP server has no data directory")
			}
			b, err := h.open(ctx)
			if err != nil {
				return zero, err
			}
			defer func() {
				if b.Close != nil {
					if err := b.Close(); err != nil {
						h.log.Warn("close data directory", "err", err)
					}
				}
			}()
			if b.PricingWarning != nil {
				h.log.Warn("price table", "warning", b.PricingWarning)
			}
			return fn(ctx, b, in)
		}()
		if err != nil {
			err = explain(err)
			h.log.Debug("tool call failed", "tool", name, "ms", time.Since(start).Milliseconds(), "err", err)
			return nil, zero, err
		}
		h.log.Debug("tool call", "tool", name, "ms", time.Since(start).Milliseconds())
		return nil, out, nil
	}
}

// explain makes errors actionable for an agent.
func explain(err error) error {
	var amb *task.AmbiguousError
	switch {
	case errors.As(err, &amb):
		var b strings.Builder
		fmt.Fprintf(&b, "%q matches %d tasks; call again with one of these ids:", amb.Ref, len(amb.Candidates))
		for _, c := range amb.Candidates {
			fmt.Fprintf(&b, "\n- %s %q (%s)", c.ShortID, c.Title, c.State())
		}
		return errors.New(b.String())
	case errors.Is(err, config.ErrNotInitialized):
		return fmt.Errorf("%w; ask the user to run `skein init` on this machine", err)
	}
	return err
}
