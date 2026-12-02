package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/allanclempe/skein/internal/gitrepo"
	"github.com/allanclempe/skein/internal/task"
)

// refFlags are the flags that name tickets, pull requests and commits, on
// link, unlink and new.
type refFlags struct {
	tickets, prs, commits []string
	url, repo             string
}

const refFlagsHelp = `--ticket takes provider:key (linear:BLA-733), a bare key (BLA-733, provider
unspecified) or a Linear or Jira issue URL. --pr takes a pull request URL,
owner/repo#N, host/owner/repo#N, or #N in the current repository. --commit
takes a full SHA, a SHA prefix, HEAD, a branch or tag in the current
repository, or <repo>@<sha>. Each may be repeated.

--url links the ticket or pull request at that URL or, with exactly one
--ticket or --pr, records it as that one's URL. --repo is the repository #N
and bare commits refer to, instead of the current one: host/owner/repo,
owner/repo on github.com, or a remote URL.`

func (f *refFlags) register(cmd *cobra.Command) {
	fl := cmd.Flags()
	fl.StringArrayVar(&f.tickets, "ticket", nil, "ticket: provider:key, key or tracker URL (repeatable)")
	fl.StringArrayVar(&f.prs, "pr", nil, "pull request: URL, owner/repo#N or #N (repeatable)")
	fl.StringArrayVar(&f.commits, "commit", nil, "commit: SHA, HEAD, ref or <repo>@<sha> (repeatable)")
	fl.StringVar(&f.url, "url", "", "URL of a ticket or pull request, or of the one --ticket or --pr")
	fl.StringVar(&f.repo, "repo", "", "repository #N and bare commits refer to (default: the current one)")
}

// parse reads the refs the flags name, against the git repository the
// command runs in, or --repo.
func (f *refFlags) parse(ctx context.Context) (task.Refs, error) {
	refs := task.Refs{}
	var here task.Here
	if len(f.prs) > 0 || len(f.commits) > 0 {
		var err error
		if here, err = f.here(ctx); err != nil {
			return refs, err
		}
	}
	for _, s := range f.tickets {
		r, err := task.ParseTicket(s)
		if err != nil {
			return refs, err
		}
		refs.Tickets = append(refs.Tickets, r)
	}
	for _, s := range f.prs {
		r, err := task.ParsePR(s, here)
		if err != nil {
			return refs, err
		}
		refs.PullRequests = append(refs.PullRequests, r)
	}
	for _, s := range f.commits {
		r, err := task.ParseCommit(ctx, s, here)
		if err != nil {
			return refs, err
		}
		refs.Commits = append(refs.Commits, r)
	}
	if f.url != "" {
		if err := f.applyURL(&refs); err != nil {
			return refs, err
		}
	}
	return refs, nil
}

// applyURL adds --url to the one ticket or pull request given, or links
// what it points at.
func (f *refFlags) applyURL(refs *task.Refs) error {
	switch {
	case len(refs.Tickets)+len(refs.PullRequests) > 1:
		return errors.New("--url needs exactly one --ticket or --pr to apply to")
	case len(refs.Tickets) == 1:
		refs.Tickets[0].URL = f.url
	case len(refs.PullRequests) == 1:
		refs.PullRequests[0].URL = f.url
	default:
		if pr, err := task.ParsePR(f.url, task.Here{}); err == nil {
			refs.PullRequests = append(refs.PullRequests, pr)
			return nil
		}
		t, err := task.ParseTicket(f.url)
		if err != nil {
			return fmt.Errorf("--url %q is neither a pull request nor a ticket skein reads", f.url)
		}
		refs.Tickets = append(refs.Tickets, t)
	}
	return nil
}

// here is the repository refs default to: --repo, else the git repository
// of the working directory, if any. Short commit refs resolve only in the
// working directory's repository.
func (f *refFlags) here(ctx context.Context) (task.Here, error) {
	var here task.Here
	if wd, err := os.Getwd(); err == nil {
		if info, err := gitrepo.Inspect(ctx, wd); err == nil {
			here = task.Here{Repo: info.Repo, Dir: wd}
		}
	}
	if f.repo == "" {
		return here, nil
	}
	repo, err := task.ParseRepo(f.repo)
	if err != nil {
		return task.Here{}, err
	}
	if repo != here.Repo {
		here = task.Here{Repo: repo}
	}
	return here, nil
}

func newLinkCmd(opts *options, linking bool) *cobra.Command {
	var (
		asJSON bool
		rf     refFlags
	)
	use, short := "unlink", "Unlink tickets, pull requests or commits from a task"
	long := `Unlink tickets, pull requests or commits from a task. Every link the task has
to each, including ones devices added concurrently, is removed; other tasks
linked to the same ones keep their links. A ticket given without a provider
is unlinked from any provider. Unlinking what is not linked changes nothing.`
	if linking {
		use, short = "link", "Link tickets, pull requests or commits to a task"
		long = `Link tickets, pull requests or commits to a task. A task links to any number
of each, and each to any number of tasks. Linking what is linked already
changes nothing.`
	}
	cmd := &cobra.Command{
		Use:   use + " <id>",
		Short: short,
		Long:  long + "\n\n" + refFlagsHelp,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			refs, err := rf.parse(cmd.Context())
			if err != nil {
				return err
			}
			if refs.Empty() {
				return errors.New("give at least one --ticket, --pr, --commit or --url")
			}
			return withTasks(cmd, opts, func(ctx context.Context, s *task.Service) error {
				op := s.Unlink
				if linking {
					op = s.Link
				}
				res, err := op(ctx, args[0], refs)
				if err != nil {
					return err
				}
				if asJSON {
					return writeJSON(cmd.OutOrStdout(), res)
				}
				return writeLinkResult(cmd.OutOrStdout(), res, linking)
			})
		},
	}
	rf.register(cmd)
	jsonFlag(cmd, &asJSON)
	return cmd
}

// writeLinkResult prints what link or unlink did, one ref per line.
func writeLinkResult(w io.Writer, res task.LinkResult, linking bool) error {
	verb, mark, left := "Unlinked from", "-", "not linked"
	if linking {
		verb, mark, left = "Linked to", "+", "already linked"
	}
	if res.Changed.Empty() {
		verb = "Unchanged"
	}
	tw := newTable(w)
	fmt.Fprintf(tw, "%s %s  %s\n", verb, res.ShortID, res.Title)
	refLines(tw, res.Changed, mark, "")
	refLines(tw, res.Unchanged, "=", "("+left+")")
	return tw.Flush()
}

func refLines(w io.Writer, refs task.Refs, mark, note string) {
	line := func(kind, ref string) {
		fmt.Fprintln(w, strings.TrimRight(fmt.Sprintf("  %s %s\t%s\t%s", mark, kind, ref, note), "\t"))
	}
	for _, t := range refs.Tickets {
		line("ticket", t.String())
	}
	for _, p := range refs.PullRequests {
		line("pr", p.String())
	}
	for _, c := range refs.Commits {
		line("commit", shortSHA(c.SHA)+" "+c.Repo)
	}
}
