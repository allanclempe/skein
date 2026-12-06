package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/hooks"
	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/scanner"
	"github.com/allanclempe/skein/internal/task"
)

func newThreadCmd(opts *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "thread",
		Short: "Detach, move, inspect turns, or split harness threads",
		Long: `Manage how harness threads are attributed to tasks.

  skein thread detach <session>                             detach a session back to acknowledged ad-hoc
  skein thread move <session> <task>                        reassign a session's segments to another task
  skein thread move <session> --untasked                    reassign a session's segments to ad-hoc
  skein thread turns <session>                              list a local session's turns with timestamps
  skein thread split <session> --at <turn|rfc3339> <task>   backdate a segment split at a turn or timestamp`,
	}
	cmd.AddCommand(
		newThreadDetachCmd(opts),
		newThreadMoveCmd(opts),
		newThreadTurnsCmd(opts),
		newThreadSplitCmd(opts),
	)
	return cmd
}

func newThreadDetachCmd(opts *options) *cobra.Command {
	var (
		harness string
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "detach <session>",
		Short: "Detach a thread from its task (keep untasked across resumes)",
		Long: `End the thread's current segment and mark it detached (acknowledged ad-hoc).
Future turns and resumes keep the session untasked instead of re-binding to a
branch. Usage reported after detaching counts in the ad-hoc bucket.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				th, err := s.ResolveThread(ctx, harness, args[0])
				if err != nil {
					return err
				}
				res, err := s.DetachThread(ctx, th)
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				if !res.Detached {
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s is already detached\n", res.Thread.Harness, res.Thread.Session)
					return err
				}
				if res.Previous != nil {
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "Detached %s %s from %s  %s\n", res.Thread.Harness, res.Thread.Session, res.Previous.ShortID, res.Previous.Title)
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Detached %s %s\n", res.Thread.Harness, res.Thread.Session)
				return err
			})
		},
	}
	harnessFlag(cmd, &harness)
	jsonFlag(cmd, &asJSON)
	return cmd
}

func newThreadMoveCmd(opts *options) *cobra.Command {
	var (
		harness  string
		segment  string
		untasked bool
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "move <session> [<task>]",
		Short: "Reassign a thread's segments to another task or to ad-hoc",
		Long: `Reassign a thread's existing segments to another task (its id, short id or
linked ticket key) or to acknowledged ad-hoc (--untasked), preserving reported
usage and harness cost without needing the transcript.

With --segment <id>, only that segment is reassigned. Moving an unattached or
detached thread onto a task also starts a retroactive explicit segment.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := ""
			if len(args) == 2 {
				target = args[1]
			}
			return withTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				th, err := s.ResolveThread(ctx, harness, args[0])
				if err != nil {
					return err
				}
				res, err := s.MoveThread(ctx, task.MoveOptions{
					Thread:   th,
					Task:     target,
					Untasked: untasked,
					Segment:  segment,
				})
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				if !res.Changed {
					if res.Task != nil {
						_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s is already on %s  %s\n", res.Thread.Harness, res.Thread.Session, res.Task.ShortID, res.Task.Title)
					} else {
						_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s is already untasked\n", res.Thread.Harness, res.Thread.Session)
					}
					return err
				}
				if res.Task != nil {
					_, err = fmt.Fprintf(cmd.OutOrStdout(), "Moved %s %s to %s  %s (%d %s)\n",
						res.Thread.Harness, res.Thread.Session, res.Task.ShortID, res.Task.Title,
						len(res.Reassigned), plural(len(res.Reassigned), "segment reassigned", "segments reassigned"))
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Moved %s %s to ad-hoc (%d %s)\n",
					res.Thread.Harness, res.Thread.Session,
					len(res.Reassigned), plural(len(res.Reassigned), "segment reassigned", "segments reassigned"))
				return err
			})
		},
	}
	harnessFlag(cmd, &harness)
	cmd.Flags().StringVar(&segment, "segment", "", "reassign only this segment id")
	cmd.Flags().BoolVar(&untasked, "untasked", false, "reassign segment(s) to acknowledged ad-hoc and detach")
	jsonFlag(cmd, &asJSON)
	return cmd
}

type threadTurnView struct {
	Number   int       `json:"number"`
	At       time.Time `json:"at"`
	Segment  string    `json:"segment,omitempty"`
	Task     string    `json:"task,omitempty"`
	TaskID   string    `json:"task_id,omitempty"`
	Title    string    `json:"title,omitempty"`
	Detached bool      `json:"detached,omitempty"`
	Branch   string    `json:"branch,omitempty"`
	Prompt   string    `json:"prompt"`
}

type threadTurnsOutput struct {
	Thread       task.ThreadRef   `json:"thread"`
	Device       string           `json:"device,omitempty"`
	Local        bool             `json:"local"`
	SplitPending bool             `json:"split_pending"`
	Turns        []threadTurnView `json:"turns"`
}

func newThreadTurnsCmd(opts *options) *cobra.Command {
	var (
		harness string
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "turns <session>",
		Short: "List a thread's user turns with timestamps from its local transcript",
		Long: `List the user prompt turns of a local thread with their UTC timestamps,
current segment/task attribution, and redacted prompt previews, so you can
pick a turn boundary for ` + "`skein thread split`" + `.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			d, err := openData(ctx, opts)
			if err != nil {
				return err
			}
			defer d.Close()
			s := task.New(d.store, d.index)
			th, err := s.ResolveThread(ctx, harness, args[0])
			if err != nil {
				return err
			}
			thread, _, err := d.index.Thread(ctx, th.Harness, th.Session)
			if err != nil {
				return err
			}
			dev := d.store.Device()
			isLocal := thread.Device != "" && thread.Device == dev
			rep, err := hooks.ReadTranscript(ctx, th.Harness, th.Session, thread.Path)
			if err != nil {
				if !isLocal && thread.Device != "" {
					return fmt.Errorf("transcript for %s %s is not on this device (owned by %s): %w", th.Harness, th.Session, thread.Device, err)
				}
				return fmt.Errorf("read transcript for %s %s: %w", th.Harness, th.Session, err)
			}
			boundaries, err := d.index.ThreadSegmentBoundaries(ctx, th.Harness, th.Session)
			if err != nil {
				return err
			}
			segs, err := d.index.ThreadSegments(ctx, th.Harness, th.Session)
			if err != nil {
				return err
			}
			pending, err := d.index.ThreadSplitPending(ctx, th.Harness, th.Session)
			if err != nil {
				return err
			}
			allTasks, err := s.List(ctx, task.ListOptions{Status: task.All})
			if err != nil {
				return err
			}
			taskByID := make(map[string]task.Task, len(allTasks))
			for _, t := range allTasks {
				taskByID[t.ID] = t
			}
			segTask := make(map[string]string, len(segs))
			for _, sg := range segs {
				segTask[sg.ID] = sg.Task
			}

			out := threadTurnsOutput{
				Thread:       th,
				Device:       thread.Device,
				Local:        isLocal,
				SplitPending: pending,
				Turns:        make([]threadTurnView, 0, len(rep.Turns)),
			}
			// Mirror attributed_usage retroactive adoption for turn attribution:
			// unattached turns (before any boundary) are adopted by the thread's
			// latest retroactive segment by HLC; post-detach turns are adopted by
			// a later retroactive segment (both effective order and write HLC).
			var latestRetro *index.Segment
			for i := range segs {
				if segs[i].Retroactive && (latestRetro == nil || segs[i].HLC > latestRetro.HLC) {
					latestRetro = &segs[i]
				}
			}
			for _, turn := range rep.Turns {
				tv := threadTurnView{
					Number: turn.Number,
					At:     turn.At.UTC(),
					Branch: turn.Branch,
					Prompt: turn.Prompt,
				}
				atMs := turn.At.UTC().UnixMilli()
				var active *index.SegmentBoundary
				for i := range boundaries {
					if boundaries[i].EffectiveMs <= atMs {
						active = &boundaries[i]
					}
				}
				var attrSegID string
				switch {
				case active == nil:
					if latestRetro != nil {
						attrSegID = latestRetro.ID
					}
				case active.Detached:
					var adopter *index.Segment
					for i := range segs {
						sg := &segs[i]
						if !sg.Retroactive || sg.HLC <= active.HLC {
							continue
						}
						if sg.EffectiveMs > active.EffectiveMs || (sg.EffectiveMs == active.EffectiveMs && sg.HLC > active.HLC) {
							if adopter == nil || sg.EffectiveMs > adopter.EffectiveMs || (sg.EffectiveMs == adopter.EffectiveMs && sg.HLC > adopter.HLC) {
								adopter = sg
							}
						}
					}
					if adopter != nil {
						attrSegID = adopter.ID
					} else {
						tv.Segment = active.ID
						tv.Detached = true
					}
				default:
					attrSegID = active.ID
				}
				if attrSegID != "" {
					tv.Segment = attrSegID
					if tid := segTask[attrSegID]; tid != "" {
						tv.TaskID = tid
						if t, ok := taskByID[tid]; ok {
							tv.Task = t.ShortID
							tv.Title = t.Title
						}
					} else {
						tv.Detached = true
					}
				}
				out.Turns = append(out.Turns, tv)
			}

			if asJSON {
				return writeJSON(cmd.OutOrStdout(), out)
			}
			w := cmd.OutOrStdout()
			if len(out.Turns) == 0 {
				_, err = fmt.Fprintf(w, "No turns found in %s %s\n", th.Harness, th.Session)
				return err
			}
			tw := newTable(w)
			fmt.Fprintln(tw, "TURN\tAT (UTC)\tTASK\tBRANCH\tPROMPT")
			for _, tv := range out.Turns {
				taskCol := "(unattached)"
				switch {
				case tv.Task != "":
					taskCol = tv.Task
				case tv.Detached:
					taskCol = "(ad-hoc)"
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n",
					tv.Number, tv.At.Format(time.RFC3339), taskCol, orNone(tv.Branch), tv.Prompt)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			if out.SplitPending {
				_, err = fmt.Fprintln(w, "\nNote: split pending re-partition (run `skein scan` on the owning device).")
			}
			return err
		},
	}
	harnessFlag(cmd, &harness)
	jsonFlag(cmd, &asJSON)
	return cmd
}

func newThreadSplitCmd(opts *options) *cobra.Command {
	var (
		harness  string
		atFlag   string
		untasked bool
		asJSON   bool
	)
	cmd := &cobra.Command{
		Use:   "split <session> --at <turn|rfc3339> [<task>]",
		Short: "Backdate a segment split at a turn boundary or UTC timestamp",
		Long: `Insert a backdated segment boundary into a thread at a 1-based turn number
(from the local transcript) or an RFC 3339 timestamp (works for both local
and remote threads).

When the transcript is available locally, skein immediately re-partitions its
usage across the updated boundaries. For remote threads, the split is marked
split_pending until the owning device runs ` + "`skein scan`" + ` or ` + "`skein sync`" + `.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(atFlag) == "" {
				return errors.New("--at <turn|rfc3339> is required")
			}
			target := ""
			if len(args) == 2 {
				target = args[1]
			}
			ctx := cmd.Context()
			d, err := openData(ctx, opts)
			if err != nil {
				return err
			}
			defer d.Close()
			s := task.New(d.store, d.index)
			th, err := s.ResolveThread(ctx, harness, args[0])
			if err != nil {
				return err
			}
			thread, _, err := d.index.Thread(ctx, th.Harness, th.Session)
			if err != nil {
				return err
			}

			splitAt, localRep, err := parseSplitAt(ctx, atFlag, th, thread)
			if err != nil {
				return err
			}

			res, err := s.SplitThread(ctx, task.SplitOptions{
				Thread:   th,
				Task:     target,
				Untasked: untasked,
				At:       splitAt,
			})
			if err != nil {
				return err
			}

			// Re-partition immediately when the transcript is readable locally.
			if localRep == nil {
				if rep, rerr := hooks.ReadSession(ctx, th.Harness, th.Session, thread.Path); rerr == nil {
					localRep = &rep
				}
			}
			if localRep != nil {
				runner := scanner.NewRunner(d.store, d.index, d.home)
				if _, rerr := runner.Report(ctx, []scanner.SessionReport{*localRep}); rerr != nil {
					return fmt.Errorf("split recorded, but re-partition failed: %w", rerr)
				}
				updateSplitCacheHash(ctx, d.home, d.index, th, thread.Path)
				res.Repartitioned = true
				if pending, perr := d.index.ThreadSplitPending(ctx, th.Harness, th.Session); perr == nil {
					res.SplitPending = pending
				}
			}

			if asJSON {
				return writeJSON(cmd.OutOrStdout(), res)
			}
			status := ""
			switch {
			case res.Repartitioned:
				status = " (re-partitioned)"
			case res.SplitPending && res.Device != "":
				status = fmt.Sprintf(" (split pending on %s)", res.Device)
			case res.SplitPending:
				status = " (split pending)"
			}
			if res.Task != nil {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Split %s %s at %s -> %s  %s%s\n",
					res.Thread.Harness, res.Thread.Session, res.At.Format(time.RFC3339),
					res.Task.ShortID, res.Task.Title, status)
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Split %s %s at %s -> ad-hoc%s\n",
				res.Thread.Harness, res.Thread.Session, res.At.Format(time.RFC3339), status)
			return err
		},
	}
	harnessFlag(cmd, &harness)
	cmd.Flags().StringVar(&atFlag, "at", "", "turn number (1-based) or RFC 3339 timestamp to split at")
	cmd.Flags().BoolVar(&untasked, "untasked", false, "split into acknowledged ad-hoc (backdated detach)")
	jsonFlag(cmd, &asJSON)
	return cmd
}

func parseSplitAt(ctx context.Context, raw string, th task.ThreadRef, thread index.Thread) (time.Time, *scanner.SessionReport, error) {
	raw = strings.TrimSpace(raw)
	turnStr := strings.TrimPrefix(raw, "turn:")
	if n, err := strconv.Atoi(turnStr); err == nil {
		if n < 1 {
			return time.Time{}, nil, fmt.Errorf("turn %d must be >= 1", n)
		}
		rep, err := hooks.ReadTranscript(ctx, th.Harness, th.Session, thread.Path)
		if err != nil {
			return time.Time{}, nil, fmt.Errorf("turn-based split requires local transcript for %s %s: %w", th.Harness, th.Session, err)
		}
		if n > len(rep.Turns) {
			return time.Time{}, nil, fmt.Errorf("turn %d out of range (session has %d %s)", n, len(rep.Turns), plural(len(rep.Turns), "turn", "turns"))
		}
		// Return nil for localRep so split re-partitioning always runs strict
		// ReadSession and never writes partial subagent usage.
		return rep.Turns[n-1].At.UTC(), nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, nil, fmt.Errorf("invalid --at %q: give a 1-based turn number or RFC 3339 timestamp", raw)
	}
	return t.UTC(), nil, nil
}

// updateSplitCacheHash refreshes segments_hash in scan-state.json for a
// locally re-partitioned thread so the next `skein scan` skips it.
func updateSplitCacheHash(ctx context.Context, home string, ix *index.Index, th task.ThreadRef, transcriptPath string) {
	if transcriptPath == "" {
		return
	}
	segHash, err := ix.ThreadSegmentsHash(ctx, th.Harness, th.Session)
	if err != nil {
		return
	}
	cache, err := scanner.LoadCursorStore(filepath.Join(home, scanner.StateFile))
	if err != nil {
		return
	}
	if f, ok := cache.File(th.Harness, transcriptPath); ok {
		f.Session = th.Session
		f.SegmentsHash = segHash
		cache.SetFile(th.Harness, transcriptPath, f)
		_ = cache.Save()
	}
}
