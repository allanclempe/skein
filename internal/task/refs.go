package task

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/gitrepo"
)

// TicketRef names a tracker ticket. Provider is "" when unspecified: a
// bare key with no configured prefix mapping.
type TicketRef struct {
	Provider string `json:"provider"`
	Key      string `json:"key"`
	URL      string `json:"url,omitempty"`
}

// String is "provider:key", or the key alone when the provider is unset.
func (r TicketRef) String() string { return TicketName(r.Provider, r.Key) }

// TicketName is "provider:key", or key alone when provider is "".
func TicketName(provider, key string) string {
	if provider == "" {
		return key
	}
	return provider + ":" + key
}

// PRRef names a pull (or merge) request.
type PRRef struct {
	Provider string `json:"provider"`
	Repo     string `json:"repo"`
	Number   int    `json:"number"`
	URL      string `json:"url,omitempty"`
}

func (r PRRef) String() string { return r.Repo + "#" + strconv.Itoa(r.Number) }

// CommitRef names a commit by its canonical repo and full SHA.
type CommitRef struct {
	Repo string `json:"repo"`
	SHA  string `json:"sha"`
}

func (r CommitRef) String() string { return r.Repo + "@" + r.SHA }

// Refs are the tickets, pull requests and commits to link or unlink.
// Empty lists are empty, not nil, in what Link and Unlink return.
type Refs struct {
	Tickets      []TicketRef `json:"tickets"`
	PullRequests []PRRef     `json:"pull_requests"`
	Commits      []CommitRef `json:"commits"`
}

// Empty reports whether r names nothing.
func (r Refs) Empty() bool {
	return len(r.Tickets) == 0 && len(r.PullRequests) == 0 && len(r.Commits) == 0
}

func (r *Refs) init() {
	if r.Tickets == nil {
		r.Tickets = []TicketRef{}
	}
	if r.PullRequests == nil {
		r.PullRequests = []PRRef{}
	}
	if r.Commits == nil {
		r.Commits = []CommitRef{}
	}
}

// Here is the git repository a command runs in, which refs without a repo
// default to. The zero value is outside any repository.
type Here struct {
	// Repo is the canonical repo id refs without one default to; "" when
	// there is none.
	Repo string
	// Dir is a directory in that repository, where commit refs that are not
	// full SHAs are resolved; "" when refs cannot be resolved.
	Dir string
}

var (
	providerPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	// trackerKey is a Linear or Jira style key, normalized to upper case.
	trackerKey = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*-[0-9]+$`)
	linearURL  = regexp.MustCompile(`^/[^/]+/issue/([A-Za-z][A-Za-z0-9_]*-[0-9]+)(/|$)`)
	jiraBrowse = regexp.MustCompile(`^/browse/([A-Za-z][A-Za-z0-9_]*-[0-9]+)/?$`)
)

// ParseTicket reads a --ticket value: "provider:key" (linear:BLA-733), a
// bare key (BLA-733, provider "" as no prefix mapping is configured), or
// the URL of a Linear issue or a Jira issue (…/browse/KEY or
// ?selectedIssue=KEY). Linear and Jira style keys are upper-cased.
func ParseTicket(s string) (TicketRef, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return TicketRef{}, errors.New("empty ticket")
	}
	if strings.Contains(s, "://") {
		return ticketFromURL(s)
	}
	provider, key, ok := strings.Cut(s, ":")
	if !ok {
		provider, key = "", s
	}
	provider = strings.ToLower(provider)
	if ok && !providerPattern.MatchString(provider) {
		return TicketRef{}, fmt.Errorf("ticket %q: %q is not a provider name", s, provider)
	}
	if key == "" || strings.ContainsAny(key, " \t\n") {
		return TicketRef{}, fmt.Errorf("ticket %q: %q is not a ticket key", s, key)
	}
	return TicketRef{Provider: provider, Key: normalizeKey(key)}, nil
}

func normalizeKey(key string) string {
	if trackerKey.MatchString(key) {
		return strings.ToUpper(key)
	}
	return key
}

func ticketFromURL(s string) (TicketRef, error) {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return TicketRef{}, fmt.Errorf("ticket %q is not a URL skein reads", s)
	}
	host := strings.ToLower(u.Hostname())
	if host == "linear.app" {
		if m := linearURL.FindStringSubmatch(u.Path); m != nil {
			return TicketRef{Provider: "linear", Key: strings.ToUpper(m[1]), URL: s}, nil
		}
	}
	if m := jiraBrowse.FindStringSubmatch(u.Path); m != nil {
		return TicketRef{Provider: "jira", Key: strings.ToUpper(m[1]), URL: s}, nil
	}
	if k := u.Query().Get("selectedIssue"); trackerKey.MatchString(k) {
		return TicketRef{Provider: "jira", Key: strings.ToUpper(k), URL: s}, nil
	}
	return TicketRef{}, fmt.Errorf("ticket URL %q is not a Linear or Jira issue; give provider:key with --url", s)
}

// ParseRepo reads a --repo value: a canonical repo id (github.com/acme/app,
// local:<sha-12>/<name>), a remote URL, or owner/repo on github.com.
func ParseRepo(s string) (string, error) {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "local:") {
		if event.ValidRepo(s) {
			return s, nil
		}
		return "", fmt.Errorf("repo %q is not local:<root-sha-12>/<basename>", s)
	}
	if strings.Contains(s, ":") {
		if id, ok := gitrepo.NormalizeRemote(s); ok {
			return id, nil
		}
		return "", fmt.Errorf("repo %q is not a remote URL skein reads", s)
	}
	parts := strings.Split(s, "/")
	if len(parts) == 2 {
		parts = append([]string{"github.com"}, parts...)
	}
	id := strings.ToLower(strings.TrimSuffix(strings.Join(parts, "/"), ".git"))
	if !event.ValidRepo(id) {
		return "", fmt.Errorf("repo %q is not host/owner/repo, owner/repo or a remote URL", s)
	}
	return id, nil
}

// PRProvider names the forge a canonical repo is hosted on: github,
// gitlab or bitbucket, from its host.
func PRProvider(repo string) (string, error) {
	if strings.HasPrefix(repo, "local:") {
		return "", fmt.Errorf("repo %s has no remote, so it has no pull requests", repo)
	}
	host, _, _ := strings.Cut(repo, "/")
	for _, p := range []string{"github", "gitlab", "bitbucket"} {
		if strings.Contains(host, p) {
			return p, nil
		}
	}
	return "", fmt.Errorf("skein does not know which forge hosts %s; give the pull request's URL", host)
}

var (
	prURLPath = regexp.MustCompile(`^/(.+?)/(?:-/merge_requests|pull|pulls|pull-requests)/([0-9]+)(?:/.*)?$`)
	prNumber  = regexp.MustCompile(`^#?([0-9]+)$`)
)

// ParsePR reads a --pr value: a URL (GitHub /pull/N, GitLab
// /-/merge_requests/N, Bitbucket /pull-requests/N), repo#N where repo is
// anything ParseRepo reads, or #N (or N) in here's repo.
func ParsePR(s string, here Here) (PRRef, error) {
	s = strings.TrimSpace(s)
	var ref PRRef
	switch {
	case strings.Contains(s, "://"):
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return PRRef{}, fmt.Errorf("pull request %q is not a URL", s)
		}
		m := prURLPath.FindStringSubmatch(u.Path)
		if m == nil {
			return PRRef{}, fmt.Errorf("pull request URL %q is not a GitHub, GitLab or Bitbucket pull request", s)
		}
		repo, err := ParseRepo(strings.ToLower(u.Hostname()) + "/" + m[1])
		if err != nil {
			return PRRef{}, err
		}
		n, _ := strconv.Atoi(m[2])
		ref = PRRef{Repo: repo, Number: n, URL: s}
	case prNumber.MatchString(s):
		if here.Repo == "" {
			return PRRef{}, fmt.Errorf("pull request %q has no repo: run in a git repository, give --repo, or write owner/repo#N", s)
		}
		n, _ := strconv.Atoi(prNumber.FindStringSubmatch(s)[1])
		ref = PRRef{Repo: here.Repo, Number: n}
	default:
		i := strings.LastIndex(s, "#")
		if i < 0 {
			return PRRef{}, fmt.Errorf("pull request %q is not a URL, owner/repo#N or #N", s)
		}
		repo, err := ParseRepo(s[:i])
		if err != nil {
			return PRRef{}, fmt.Errorf("pull request %q: %w", s, err)
		}
		n, err := strconv.Atoi(s[i+1:])
		if err != nil {
			return PRRef{}, fmt.Errorf("pull request %q: %q is not a number", s, s[i+1:])
		}
		ref = PRRef{Repo: repo, Number: n}
	}
	if ref.Number <= 0 {
		return PRRef{}, fmt.Errorf("pull request %q: number must be positive", s)
	}
	provider, err := PRProvider(ref.Repo)
	if err != nil {
		return PRRef{}, err
	}
	ref.Provider = provider
	return ref, nil
}

var fullSHA = regexp.MustCompile(`^([0-9a-fA-F]{40}|[0-9a-fA-F]{64})$`)

// ParseCommit reads a --commit value: a full SHA, or a SHA prefix, HEAD, a
// branch or tag resolved in here's directory, each in here's repo; or
// <repo>@<sha>, where repo is anything ParseRepo reads. A short SHA after
// <repo>@ resolves only when repo is here's.
func ParseCommit(ctx context.Context, s string, here Here) (CommitRef, error) {
	s = strings.TrimSpace(s)
	repo, rev := here.Repo, s
	if i := strings.LastIndex(s, "@"); i > 0 && !strings.HasPrefix(s[i:], "@{") {
		r, err := ParseRepo(s[:i])
		if err != nil {
			return CommitRef{}, fmt.Errorf("commit %q: %w", s, err)
		}
		repo, rev = r, s[i+1:]
	}
	if repo == "" {
		return CommitRef{}, fmt.Errorf("commit %q has no repo: run in a git repository, give --repo, or write <repo>@<sha>", s)
	}
	if fullSHA.MatchString(rev) {
		return CommitRef{Repo: repo, SHA: strings.ToLower(rev)}, nil
	}
	if here.Dir == "" || repo != here.Repo {
		return CommitRef{}, fmt.Errorf("commit %q: give the full SHA, as %s is not the repository skein runs in", s, repo)
	}
	sha, err := gitrepo.ResolveCommit(ctx, here.Dir, rev)
	if err != nil {
		return CommitRef{}, err
	}
	return CommitRef{Repo: repo, SHA: sha}, nil
}
