// Package pr keeps pull request links and states up to date from the forge
// that hosts them (ADR 0028): it discovers the pull requests of the
// branches tasks' threads ran on, refreshes the state of linked ones, and
// writes what changed as pr.linked and pr.refreshed events, which sync to
// every device. Only GitHub is supported. Every network failure, missing
// credential and rate limit is reported to the caller as a reason to skip,
// never as a failure.
package pr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GitHubProvider is the provider name GitHub pull requests are stored with.
const GitHubProvider = "github"

// Timeout bounds each request to the forge, and the gh call that reads a
// token.
const Timeout = 5 * time.Second

// MaxAliases is the most branches and pull request numbers one GraphQL
// request asks about.
const MaxAliases = 25

var (
	// ErrNoCredentials is returned when no token is set and gh has none.
	ErrNoCredentials = errors.New("no GitHub credentials: set GH_TOKEN or run `gh auth login`")
	// ErrRepoNotFound is returned for a repository the forge does not show
	// with these credentials.
	ErrRepoNotFound = errors.New("repository not found")
)

// RateLimitError is a request the forge refused because the rate limit is
// used up; no request should be sent before Reset.
type RateLimitError struct {
	Reset time.Time
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("GitHub rate limit reached until %s", e.Reset.Local().Format(time.RFC3339))
}

// PullRequest is what the forge reports about a pull request.
type PullRequest struct {
	Number int
	URL    string
	Title  string
	// State is open, merged or closed (event.PROpen, PRMerged, PRClosed).
	State string
	// Draft is true only for an open draft.
	Draft bool
	// Branch is the head branch.
	Branch string
	// CreatedAt is when the pull request was opened; MergedAt when it was
	// merged, zero unless merged.
	CreatedAt time.Time
	MergedAt  time.Time
}

// Query asks about one repository: the pull requests whose head is one of
// Branches, and the pull requests Numbers.
type Query struct {
	Repo     string // canonical host/owner/repo
	Branches []string
	Numbers  []int
}

// Answer is what the forge reported for a Query.
type Answer struct {
	// DefaultBranch is the repository's default branch.
	DefaultBranch string
	// ByBranch holds, per branch asked about, the pull requests from that
	// branch of the repository itself (not from forks), newest first.
	ByBranch map[string][]PullRequest
	// ByNumber holds the pull requests asked about by number that exist.
	ByNumber map[int]PullRequest
}

// Provider reads pull requests from a forge.
type Provider interface {
	// Name is the provider pull requests are stored with.
	Name() string
	// Supports reports whether the canonical repo is hosted on this forge.
	Supports(repo string) bool
	// Fetch answers q. It fails with ErrNoCredentials, *RateLimitError,
	// ErrRepoNotFound or any network error.
	Fetch(ctx context.Context, q Query) (Answer, error)
}

// GitHub reads pull requests from GitHub's GraphQL API with net/http.
type GitHub struct {
	// Client sends the requests; nil uses one with Timeout.
	Client *http.Client
	// Endpoint returns the GraphQL URL for a host; nil uses
	// https://api.github.com/graphql for github.com and
	// https://<host>/api/graphql for GitHub Enterprise.
	Endpoint func(host string) string
	// Token returns the token for a host; nil uses DefaultToken.
	Token func(ctx context.Context, host string) (string, error)

	mu     sync.Mutex
	tokens map[string]tokenResult
}

type tokenResult struct {
	token string
	err   error
}

// NewGitHub returns a GitHub provider with the default client, endpoint and
// token lookup.
func NewGitHub() *GitHub { return &GitHub{} }

// Name implements Provider.
func (g *GitHub) Name() string { return GitHubProvider }

// Supports implements Provider: host/owner/repo on a host whose name
// contains github, as skein link names the provider.
func (g *GitHub) Supports(repo string) bool {
	host, _, _, ok := splitRepo(repo)
	return ok && strings.Contains(host, "github")
}

func splitRepo(repo string) (host, owner, name string, ok bool) {
	parts := strings.Split(repo, "/")
	if len(parts) != 3 || strings.HasPrefix(repo, "local:") || slices.Contains(parts, "") {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}

func (g *GitHub) endpoint(host string) string {
	if g.Endpoint != nil {
		return g.Endpoint(host)
	}
	if host == "github.com" {
		return "https://api.github.com/graphql"
	}
	return "https://" + host + "/api/graphql"
}

func (g *GitHub) client() *http.Client {
	if g.Client != nil {
		return g.Client
	}
	return &http.Client{Timeout: Timeout}
}

// token returns the host's token, looked up once per host.
func (g *GitHub) token(ctx context.Context, host string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r, ok := g.tokens[host]; ok {
		return r.token, r.err
	}
	lookup := g.Token
	if lookup == nil {
		lookup = DefaultToken
	}
	tok, err := lookup(ctx, host)
	if g.tokens == nil {
		g.tokens = map[string]tokenResult{}
	}
	g.tokens[host] = tokenResult{tok, err}
	return tok, err
}

// DefaultToken returns GH_TOKEN, else GITHUB_TOKEN, else what
// `gh auth token --hostname <host>` prints. It fails with ErrNoCredentials
// when none gives a token, gh missing or not logged in included.
func DefaultToken(ctx context.Context, host string) (string, error) {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if tok := strings.TrimSpace(os.Getenv(name)); tok != "" {
			return tok, nil
		}
	}
	bin, err := exec.LookPath("gh")
	if err != nil {
		return "", ErrNoCredentials
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "auth", "token", "--hostname", host)
	cmd.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1")
	out, err := cmd.Output()
	tok := strings.TrimSpace(string(out))
	if err != nil || tok == "" || strings.ContainsAny(tok, " \n") {
		return "", ErrNoCredentials
	}
	return tok, nil
}

// prFields are the fields read for every pull request.
const prFields = `fragment pr on PullRequest { number url title state isDraft headRefName isCrossRepository createdAt mergedAt }`

type ghPR struct {
	Number            int        `json:"number"`
	URL               string     `json:"url"`
	Title             string     `json:"title"`
	State             string     `json:"state"`
	IsDraft           bool       `json:"isDraft"`
	HeadRefName       string     `json:"headRefName"`
	IsCrossRepository bool       `json:"isCrossRepository"`
	CreatedAt         time.Time  `json:"createdAt"`
	MergedAt          *time.Time `json:"mergedAt"`
}

func (p ghPR) pullRequest() PullRequest {
	state := strings.ToLower(p.State)
	out := PullRequest{Number: p.Number, URL: p.URL, Title: p.Title, State: state,
		Draft: p.IsDraft && state == "open", Branch: p.HeadRefName, CreatedAt: p.CreatedAt}
	if p.MergedAt != nil {
		out.MergedAt = *p.MergedAt
	}
	return out
}

// Fetch implements Provider, asking about at most MaxAliases branches and
// numbers per request.
func (g *GitHub) Fetch(ctx context.Context, q Query) (Answer, error) {
	host, owner, name, ok := splitRepo(q.Repo)
	if !ok {
		return Answer{}, fmt.Errorf("%s is not a GitHub repository", q.Repo)
	}
	tok, err := g.token(ctx, host)
	if err != nil {
		return Answer{}, err
	}
	ans := Answer{ByBranch: map[string][]PullRequest{}, ByNumber: map[int]PullRequest{}}
	type alias struct {
		branch string
		number int
	}
	var all []alias
	for _, b := range q.Branches {
		all = append(all, alias{branch: b})
	}
	for _, n := range q.Numbers {
		all = append(all, alias{number: n})
	}
	if len(all) == 0 {
		all = []alias{{}} // still read the default branch
	}
	for chunk := range slices.Chunk(all, MaxAliases) {
		var fields strings.Builder
		vars := map[string]any{"owner": owner, "name": name}
		decl := "$owner: String!, $name: String!"
		for i, a := range chunk {
			switch {
			case a.branch != "":
				v := "b" + strconv.Itoa(i)
				vars[v] = a.branch
				decl += ", $" + v + ": String!"
				fmt.Fprintf(&fields, " %s: pullRequests(headRefName: $%s, first: 20, orderBy: {field: CREATED_AT, direction: DESC}) { nodes { ...pr } }", v, v)
			case a.number > 0:
				fmt.Fprintf(&fields, " n%d: pullRequest(number: %d) { ...pr }", i, a.number)
			}
		}
		query := "query(" + decl + ") { repository(owner: $owner, name: $name) { defaultBranchRef { name }" + fields.String() + " } } " + prFields
		repo, err := g.post(ctx, host, tok, query, vars)
		if err != nil {
			return Answer{}, err
		}
		if ref, ok := repo["defaultBranchRef"]; ok {
			var d struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(ref, &d) == nil {
				ans.DefaultBranch = d.Name
			}
		}
		for i, a := range chunk {
			switch {
			case a.branch != "":
				var conn struct {
					Nodes []*ghPR `json:"nodes"`
				}
				if raw, ok := repo["b"+strconv.Itoa(i)]; ok && json.Unmarshal(raw, &conn) == nil {
					for _, p := range conn.Nodes {
						if p != nil && !p.IsCrossRepository && p.Number > 0 {
							ans.ByBranch[a.branch] = append(ans.ByBranch[a.branch], p.pullRequest())
						}
					}
				}
			case a.number > 0:
				var p *ghPR
				if raw, ok := repo["n"+strconv.Itoa(i)]; ok && json.Unmarshal(raw, &p) == nil && p != nil && p.Number > 0 {
					ans.ByNumber[a.number] = p.pullRequest()
				}
			}
		}
	}
	return ans, nil
}

// post sends one GraphQL query and returns the fields of its repository.
func (g *GitHub) post(ctx context.Context, host, tok, query string, vars map[string]any) (map[string]json.RawMessage, error) {
	body, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.endpoint(host), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "skein")
	resp, err := g.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}

	var out struct {
		Data struct {
			Repository map[string]json.RawMessage `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Type string `json:"type"`
		} `json:"errors"`
	}
	decodeErr := json.Unmarshal(raw, &out)
	limited := resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != ""
	for _, e := range out.Errors {
		if e.Type == "RATE_LIMITED" {
			limited = true
		}
	}
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, ErrNoCredentials
	case limited && (resp.StatusCode != http.StatusOK || len(out.Errors) > 0):
		return nil, &RateLimitError{Reset: rateLimitReset(resp.Header)}
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GitHub answered %s", resp.Status)
	case decodeErr != nil:
		return nil, fmt.Errorf("read GitHub's answer: %w", decodeErr)
	}
	if out.Data.Repository == nil {
		return nil, ErrRepoNotFound
	}
	// Errors on single fields (a pull request number that does not exist)
	// leave the rest of the answer usable.
	return out.Data.Repository, nil
}

// rateLimitReset reads when the rate limit resets: X-RateLimit-Reset (unix
// seconds), else Retry-After (seconds), else a minute from now.
func rateLimitReset(h http.Header) time.Time {
	if s, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && s > 0 {
		return time.Unix(s, 0)
	}
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s >= 0 {
		return time.Now().Add(time.Duration(s) * time.Second)
	}
	return time.Now().Add(time.Minute)
}
