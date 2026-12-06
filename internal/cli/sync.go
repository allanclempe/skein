package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/hooks"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/scanner"
	"github.com/allanclempe/skein/internal/store"
	skeinsync "github.com/allanclempe/skein/internal/sync"
	"github.com/allanclempe/skein/internal/task"
)

// probeClient is the HTTP client of the public-repository probe; tests
// replace it.
var probeClient = &http.Client{Timeout: skeinsync.ProbeTimeout}

func newSyncCmd(opts *options) *cobra.Command {
	var (
		quiet      bool
		pushOnly   bool
		fetchOnly  bool
		background bool
	)
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Push this device's events to the sync remote and fetch other devices'",
		Long: `Sync the event log through the git remote set with ` + "`skein sync remote set`" + `
(ADR 0002, ADR 0025). skein pushes this device's ref, refs/skein/dev/<device>,
fast-forward only, to refs/skein/dev/<device> on the remote (ref mode custom)
or to the branch skein/dev/<device> (ref mode branch); fetches every device's
ref from the remote into refs/skein/remote/*; and folds the new events into the
index. git runs with your credentials and never prompts; each call times out
after 30 seconds. Only one sync runs at a time. A sync that reaches the remote
ends with ` + "`skein pr refresh`" + `, at most once every 5 minutes, which never fails
the sync (ADR 0028).

--background is the sync a session end starts on its own when auto_sync is on
(ADR 0026): it prints nothing and always exits 0. It does nothing when no
remote is set, another sync is running, or a sync started within
min_interval_secs; what a sync it runs ends with, an offline or refused remote
included, goes to sync.state in the data directory, which
` + "`skein sync status`" + ` shows.`,
		Args: cobra.NoArgs,
		// --background must stay silent even before `skein init`; every
		// other use keeps the init guard.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if f := cmd.Flags().Lookup("background"); f != nil && f.Changed {
				return nil
			}
			return requireInit(cmd, opts)
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if background {
				runBackgroundSync(cmd.Context(), opts)
				return nil
			}
			home, err := config.ResolveHome(opts.home)
			if err != nil {
				return err
			}
			res, err := skeinsync.Run(cmd.Context(), home, skeinsync.Options{PushOnly: pushOnly, FetchOnly: fetchOnly})
			stderr := cmd.ErrOrStderr()
			for _, w := range res.Index.Warnings {
				fmt.Fprintf(stderr, "skein: warning: %s\n", w)
			}
			for _, r := range res.Index.Rejected {
				fmt.Fprintf(stderr, "skein: warning: not folded: %v\n", r)
			}
			if err != nil {
				return err
			}
			var out io.Writer
			if !quiet {
				out = cmd.OutOrStdout()
				if err := printSync(out, res); err != nil {
					return err
				}
			}
			if res.Fetched && len(res.Updated) > 0 {
				repartitionPendingAfterSync(cmd.Context(), home)
			}
			refreshAfterSync(cmd.Context(), home, out)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "print nothing but warnings and errors")
	cmd.Flags().BoolVar(&pushOnly, "push-only", false, "only push this device's events")
	cmd.Flags().BoolVar(&fetchOnly, "fetch-only", false, "only fetch other devices' events")
	cmd.Flags().BoolVar(&background, "background", false, "sync silently, at most once per min_interval_secs, recording the outcome in sync.state")
	cmd.MarkFlagsMutuallyExclusive("push-only", "fetch-only")
	cmd.MarkFlagsMutuallyExclusive("background", "push-only")
	cmd.MarkFlagsMutuallyExclusive("background", "fetch-only")
	cmd.AddCommand(newSyncRemoteCmd(opts), newSyncStatusCmd(opts))
	return cmd
}

// repartitionPendingAfterSync re-partitions any local threads on this device
// that have a backdated split awaiting re-partitioning (e.g. created on another
// device and just fetched). Best-effort: never fails the sync.
func repartitionPendingAfterSync(ctx context.Context, home string) {
	s, err := store.Open(home)
	if err != nil {
		return
	}
	ix, err := index.Open(ctx, index.Path(home))
	if err != nil {
		return
	}
	defer ix.Close()
	if _, err := ix.Sync(ctx, s); err != nil {
		return
	}
	pending, err := ix.SplitPendingThreads(ctx)
	if err != nil || len(pending) == 0 {
		return
	}
	dev := s.Device()
	var reports []scanner.SessionReport
	var paths []struct {
		ref  task.ThreadRef
		path string
	}
	for k := range pending {
		th, ok, err := ix.Thread(ctx, k.Harness, k.Session)
		if err != nil || !ok || th.Device != dev {
			continue
		}
		rep, err := hooks.ReadSession(ctx, k.Harness, k.Session, th.Path)
		if err != nil {
			continue
		}
		reports = append(reports, rep)
		paths = append(paths, struct {
			ref  task.ThreadRef
			path string
		}{ref: task.ThreadRef{Harness: k.Harness, Session: k.Session}, path: th.Path})
	}
	if len(reports) == 0 {
		return
	}
	runner := scanner.NewRunner(s, ix, home)
	if _, err := runner.Report(ctx, reports); err != nil {
		return
	}
	for _, p := range paths {
		updateSplitCacheHash(ctx, home, ix, p.ref, p.path)
	}
}

// runBackgroundSync runs `skein sync --background`: whatever happens, it
// prints nothing. A sync that runs records its own outcome in sync.state;
// anything that fails before then is dropped, as nobody is there to read it.
func runBackgroundSync(ctx context.Context, opts *options) {
	defer func() { _ = recover() }()
	home, err := config.ResolveHome(opts.home)
	if err != nil {
		return
	}
	if outcome, err := skeinsync.Background(ctx, home, time.Now()); outcome == skeinsync.Synced && err == nil {
		repartitionPendingAfterSync(ctx, home)
		refreshAfterSync(ctx, home, nil)
	}
}

// spawnSync starts `skein sync --background` detached, for the data
// directory home. Tests replace it.
var spawnSync = func(home string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	_, err = hooks.SpawnDetached(exe, []string{"--home", home, "sync", "--background"}, "", nil)
	return err
}

// startBackgroundSync is the last step of a Stop or SessionEnd worker: once
// the session's usage is recorded, it starts a background sync, so the
// freshest events are pushed, when a sync remote is set, auto_sync is on and
// no sync started within min_interval_secs (ADR 0026).
func startBackgroundSync(home string, cfg *config.Config, log *hooks.Logger) {
	if !cfg.Sync.AutoSyncEnabled() || !skeinsync.Due(home, cfg, time.Now()) {
		return
	}
	if err := spawnSync(home); err != nil {
		log.Printf("start background sync: %v", err)
	}
}

func newSyncStatusCmd(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show the sync remote and how the last sync went",
		Long: `Show the sync remote, its ref mode, whether sessions sync on their own, and,
from sync.state, when the last sync started, when the last one succeeded and
why the last one failed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, cfg, err := loadConfig(opts)
			if err != nil {
				return err
			}
			st, err := skeinsync.LoadState(home)
			if err != nil {
				return err
			}
			return printSyncStatus(cmd.OutOrStdout(), cfg.Sync, st)
		},
	}
}

func printSyncStatus(out io.Writer, s config.Sync, st skeinsync.State) error {
	if s.RemoteURL == "" {
		if _, err := fmt.Fprintln(out, "No sync remote is set; run `skein sync remote set <url>`."); err != nil {
			return err
		}
	} else {
		auto := "off"
		if s.AutoSyncEnabled() {
			auto = fmt.Sprintf("on, at most every %ds", s.MinInterval())
		}
		if _, err := fmt.Fprintf(out, "remote        %s\nref mode      %s\nauto sync     %s\n", s.RemoteURL, s.Mode(), auto); err != nil {
			return err
		}
	}
	when := func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		return t.Local().Format(time.RFC3339)
	}
	lastErr := st.LastError
	if lastErr == "" {
		lastErr = "none"
	}
	_, err := fmt.Fprintf(out, "last attempt  %s\nlast success  %s\nlast error    %s\n", when(st.LastAttemptAt), when(st.LastSuccessAt), lastErr)
	return err
}

func printSync(out io.Writer, res skeinsync.Result) error {
	var lines []string
	switch res.Push {
	case skeinsync.Pushed:
		lines = append(lines, fmt.Sprintf("Pushed this device's events to %s (%s).", res.Remote, res.RemoteRef))
	case skeinsync.PushUpToDate:
		lines = append(lines, fmt.Sprintf("%s is up to date with this device's events.", res.Remote))
	case skeinsync.PushNothing:
		lines = append(lines, "Nothing to push: this device has written no events yet.")
	}
	if res.Fetched {
		if len(res.Updated) == 0 {
			lines = append(lines, "No new events from other devices.")
		} else {
			line := fmt.Sprintf("Fetched new events from %s; folded %d events", strings.Join(res.Updated, ", "), res.Index.Events)
			if res.Index.Rebuilt {
				line += " (index rebuilt)"
			}
			lines = append(lines, line+".")
		}
	}
	_, err := fmt.Fprintln(out, strings.Join(lines, "\n"))
	return err
}

func newSyncRemoteCmd(opts *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remote",
		Short: "Set, show or remove the sync remote",
		Long: `The sync remote is one git repository, ideally a dedicated private one such as
me/skein-data, that every device pushes its events to and fetches the others'
from. It is kept in config.toml as [sync] remote_url and ref_mode.`,
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(newSyncRemoteSetCmd(opts), newSyncRemoteShowCmd(opts), newSyncRemoteRemoveCmd(opts))
	return cmd
}

func newSyncRemoteSetCmd(opts *options) *cobra.Command {
	var (
		refMode     string
		allowPublic bool
	)
	cmd := &cobra.Command{
		Use:   "set <url>",
		Short: "Set the git remote to sync through",
		Long: `Set the git remote skein sync pushes to and fetches from: any URL git accepts,
such as git@github.com:me/skein-data.git, an https URL, or a path to a bare
repository.

--ref-mode custom (the default) keeps device refs under refs/skein/dev/ on the
remote, out of sight in hosting UIs; --ref-mode branch pushes them as branches
skein/dev/<device>, for hosts that accept only branches and tags.

skein first asks the host, without credentials, whether the repository is
public (https URLs, and SSH URLs on github.com, gitlab.com and bitbucket.org),
and refuses a public one unless --allow-public: every device's events would be
readable by anyone. It also warns when the remote holds branches that are not
skein's, since a dedicated data repository is expected. Neither check stops
an unreachable remote from being set.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			url := args[0]
			if err := config.ValidateRemoteURL(url); err != nil {
				return err
			}
			if err := config.ValidateRefMode(refMode); err != nil {
				return fmt.Errorf("--ref-mode: %w", err)
			}
			home, cfg, err := loadConfig(opts)
			if err != nil {
				return err
			}
			out, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()
			if err := checkPublic(cmd.Context(), stderr, url, allowPublic); err != nil {
				return err
			}
			warnForeignRefs(cmd.Context(), stderr, home, url)

			cfg.Sync.RemoteURL = url
			cfg.Sync.RefMode = refMode
			if refMode == config.RefModeCustom {
				cfg.Sync.RefMode = "" // the default is not written
			}
			if err := config.Save(home, cfg); err != nil {
				return err
			}
			_, err = fmt.Fprintf(out, "Sync remote set to %s (ref mode %s). Run `skein sync` to sync.\n", url, refMode)
			return err
		},
	}
	cmd.Flags().StringVar(&refMode, "ref-mode", config.RefModeCustom, "where device refs live on the remote: custom or branch")
	cmd.Flags().BoolVar(&allowPublic, "allow-public", false, "set the remote even if it is a public repository")
	return cmd
}

// checkPublic refuses a remote the probe finds public unless allowed, and
// says when it could not tell.
func checkPublic(ctx context.Context, stderr io.Writer, url string, allow bool) error {
	res := skeinsync.Probe(ctx, probeClient, url)
	switch res.Visibility {
	case skeinsync.Public:
		if !allow {
			return fmt.Errorf("%s is a public repository: every device's events pushed there would be readable by anyone; use a private repository, or pass --allow-public", url)
		}
		fmt.Fprintf(stderr, "skein: warning: %s is a public repository; its events are readable by anyone\n", url)
	case skeinsync.Unknown:
		fmt.Fprintf(stderr, "skein: warning: could not check whether %s is public (%v); make sure it is private\n", url, res.Err)
	}
	return nil
}

// warnForeignRefs warns when the remote has refs that are not skein's, or
// cannot be listed.
func warnForeignRefs(ctx context.Context, stderr io.Writer, home, url string) {
	refs, err := skeinsync.ListRemote(ctx, home, url)
	if err != nil {
		fmt.Fprintf(stderr, "skein: warning: could not list %s, so it is set without checking it: %v\n", url, err)
		return
	}
	if foreign := skeinsync.ForeignRefs(refs); len(foreign) > 0 {
		fmt.Fprintf(stderr, "skein: warning: %s has %d refs that are not skein's (such as %s); skein expects a dedicated data repository\n", url, len(foreign), foreign[0])
	}
}

func newSyncRemoteShowCmd(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:   "show",
		Short: "Show the sync remote and settings",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, cfg, err := loadConfig(opts)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			s := cfg.Sync
			if s.RemoteURL == "" {
				_, err = fmt.Fprintln(out, "No sync remote is set; run `skein sync remote set <url>`.")
				return err
			}
			_, err = fmt.Fprintf(out, "remote_url         %s\nref_mode           %s\nauto_sync          %t\nmin_interval_secs  %d\n",
				s.RemoteURL, s.Mode(), s.AutoSyncEnabled(), s.MinInterval())
			return err
		},
	}
}

func newSyncRemoteRemoveCmd(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:   "remove",
		Short: "Stop syncing through the sync remote",
		Long: `Remove the sync remote from config.toml. Nothing on the remote is deleted, and
the events already fetched from other devices stay in the local store.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, cfg, err := loadConfig(opts)
			if err != nil {
				return err
			}
			if cfg.Sync.RemoteURL == "" {
				return errors.New("no sync remote is set")
			}
			cfg.Sync.RemoteURL, cfg.Sync.RefMode = "", ""
			if err := config.Save(home, cfg); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Sync remote removed. Events fetched from other devices stay in the local store.")
			return err
		},
	}
}
