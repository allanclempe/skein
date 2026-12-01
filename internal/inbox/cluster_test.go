package inbox

import (
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/config"
)

var t0 = time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)

var opts = Options{IgnoredBranches: config.DefaultIgnoreBranches}

// sessions returns the sessions of each group, in group order.
func sessions(threads []ThreadInput, groups []Group) [][]string {
	var out [][]string
	for _, g := range groups {
		var s []string
		for _, m := range g.Members {
			s = append(s, threads[m].Session)
		}
		slices.Sort(s)
		out = append(out, s)
	}
	return out
}

func TestProposeGroupsByBranchAndFilesAndText(t *testing.T) {
	threads := []ThreadInput{
		{Harness: "claude", Session: "a1", Repo: "github.com/acme/app", Cwd: "/w/app", Worktree: "/w/app", Branch: "feat/export",
			StartedAt: t0, Summary: "Started CSV invoice export", Files: []string{"/w/app/export.go"}},
		{Harness: "codex", Session: "a2", Repo: "github.com/acme/app", Cwd: "/w/app", Worktree: "/w/app", Branch: "feat/export",
			StartedAt: t0.Add(2 * time.Hour), Summary: "Invoice export timezone", Files: []string{"export.go"}},
		// Same repo, default branch, a month later: nothing in common
		// beyond the repo.
		{Harness: "claude", Session: "b1", Repo: "github.com/acme/app", Cwd: "/w/app", Branch: "main",
			StartedAt: t0.Add(30 * 24 * time.Hour), Summary: "Upgraded the linter configuration"},
		// Another repo on its default branch with the same edits and
		// summary as b3, the same day.
		{Harness: "claude", Session: "b2", Repo: "github.com/acme/site", Cwd: "/w/site", Branch: "main",
			StartedAt: t0.Add(5 * 24 * time.Hour), Summary: "Navbar dark mode colors", Files: []string{"/w/site/nav.css"}},
		{Harness: "claude", Session: "b3", Repo: "github.com/acme/site", Cwd: "/w/site", Branch: "main",
			StartedAt: t0.Add(5*24*time.Hour + time.Hour), Summary: "Dark mode colors for the navbar", Files: []string{"nav.css"}},
	}
	groups := Propose(threads, nil, opts)
	got := sessions(threads, groups)
	want := [][]string{{"b1"}, {"b2", "b3"}, {"a1", "a2"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("groups = %v, want %v", got, want)
	}
	export := groups[2]
	if !slices.ContainsFunc(export.Reasons, func(r string) bool { return r == "same branch feat/export" }) ||
		!slices.ContainsFunc(export.Reasons, func(r string) bool { return strings.HasPrefix(r, "1 edited file in common: export.go") }) {
		t.Errorf("reasons = %q", export.Reasons)
	}
	if export.Title != "Export" {
		t.Errorf("title = %q", export.Title)
	}
	if got := groups[1].Title; got != "Dark mode colors for the navbar" { // the newest summary
		t.Errorf("title from summary = %q", got)
	}
	if groups[0].Scores != (Scores{}) || len(groups[0].Reasons) != 0 {
		t.Errorf("single thread scores %+v, reasons %q", groups[0].Scores, groups[0].Reasons)
	}
}

func TestProposeIsDeterministic(t *testing.T) {
	var threads []ThreadInput
	words := []string{"invoice export", "dark mode", "linter upgrade", "login flow", "billing retries"}
	for i := range 30 {
		threads = append(threads, ThreadInput{
			Harness: "claude", Session: string(rune('a'+i%26)) + strings.Repeat("x", i/26),
			Repo: "github.com/acme/app", Cwd: "/w/app", Branch: []string{"main", "feat/a", "feat/b"}[i%3],
			StartedAt: t0.Add(time.Duration(i) * 3 * time.Hour), Summary: words[i%len(words)] + " work",
			Files: []string{"f" + string(rune('0'+i%4)) + ".go"},
		})
	}
	tasks := []TaskInput{{ID: "T1", Title: "Invoice export", Threads: threads[:2]}}
	first := Propose(threads, tasks, opts)
	ids := func(threads []ThreadInput, groups []Group) []string {
		var out []string
		for _, g := range groups {
			m := ""
			if g.Match != nil {
				m = tasks[g.Match.Task].ID
			}
			out = append(out, g.ID+"="+strings.Join(sessions(threads, []Group{g})[0], ",")+"->"+m)
		}
		return out
	}
	want := ids(threads, first)
	r := rand.New(rand.NewPCG(1, 2))
	for range 10 {
		shuffled := slices.Clone(threads)
		r.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		if got := ids(shuffled, Propose(shuffled, tasks, opts)); !reflect.DeepEqual(got, want) {
			t.Fatalf("shuffled input = %v\nwant %v", got, want)
		}
	}
}

func TestAverageLinkageDoesNotChain(t *testing.T) {
	// a~b share a feature branch; b~c share their edits and summary; a and
	// c only share the repo. Single linkage would chain all three.
	threads := []ThreadInput{
		{Harness: "claude", Session: "a", Repo: "r", Cwd: "/w", Worktree: "/w", Branch: "feat/x", StartedAt: t0,
			Summary: "login page styling", Files: []string{"login.css"}},
		{Harness: "claude", Session: "b", Repo: "r", Cwd: "/w", Worktree: "/w", Branch: "feat/x", StartedAt: t0.Add(time.Hour),
			Summary: "invoice csv export", Files: []string{"export.go", "csv.go"}},
		{Harness: "claude", Session: "c", Repo: "r", Cwd: "/w", Worktree: "/w", Branch: "main", StartedAt: t0.Add(30 * 24 * time.Hour),
			Summary: "invoice csv export", Files: []string{"export.go", "csv.go"}},
	}
	feats, _ := featuresOf(threads, []int{0, 1, 2}, nil, nil, opts.IgnoredBranches)
	if ab, bc := affinity(feats[0], feats[1]).total(), affinity(feats[1], feats[2]).total(); ab < ClusterThreshold || bc < ClusterThreshold {
		t.Fatalf("setup: a~b %.2f, b~c %.2f, want both linked", ab, bc)
	}
	got := sessions(threads, Propose(threads, nil, opts))
	want := [][]string{{"c"}, {"a", "b"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("groups = %v, want %v", got, want)
	}
}

func TestProposeMatchesOpenTasks(t *testing.T) {
	taskThread := ThreadInput{Harness: "claude", Session: "old", Repo: "r", Cwd: "/w", Worktree: "/w", Branch: "feat/export",
		StartedAt: t0, Files: []string{"/w/export.go"}}
	tasks := []TaskInput{
		{ID: "T2", Title: "Billing retries", Tickets: []string{"BLA-733"}},
		{ID: "T1", Title: "Invoice export", Text: "CSV export of invoices", Threads: []ThreadInput{taskThread}},
		{ID: "T3", Title: "Unrelated"},
	}
	threads := []ThreadInput{
		{Harness: "claude", Session: "s1", Repo: "r", Cwd: "/w", Worktree: "/w", Branch: "feat/export",
			StartedAt: t0.Add(3 * 24 * time.Hour), Summary: "Invoice export in CSV"},
		{Harness: "claude", Session: "s2", Repo: "r", Cwd: "/w", Branch: "fix/bla-733-retry",
			StartedAt: t0.Add(4 * 24 * time.Hour), Summary: "retry backoff"},
		{Harness: "claude", Session: "s3", Repo: "other", Cwd: "/x", Branch: "main",
			StartedAt: t0.Add(5 * 24 * time.Hour), Summary: "invoice export notes"},
	}
	groups := Propose(threads, tasks, opts)
	got := map[string]string{}
	for _, g := range groups {
		m := ""
		if g.Match != nil {
			m = tasks[g.Match.Task].ID
		}
		got[strings.Join(sessions(threads, []Group{g})[0], ",")] = m
	}
	// Text alone (s3) never reaches the threshold.
	want := map[string]string{"s1": "T1", "s2": "T2", "s3": ""}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("matches = %v, want %v", got, want)
	}
	for _, g := range groups {
		if g.Match != nil && (g.Match.Scores.Total < MatchThreshold || len(g.Match.Reasons) == 0) {
			t.Errorf("match %+v", g.Match)
		}
	}
}

func TestGroupID(t *testing.T) {
	threads := []ThreadInput{{Harness: "claude", Session: "a"}, {Harness: "codex", Session: "b"}, {Harness: "claude", Session: "c"}}
	ab, ba := groupID(threads, []int{0, 1}), groupID(threads, []int{1, 0})
	if ab != ba || len(ab) != 9 || ab[0] != 'p' {
		t.Fatalf("ids %q, %q", ab, ba)
	}
	if groupID(threads, []int{0, 1, 2}) == ab || groupID(threads, []int{0}) == ab {
		t.Error("a group with other members has the same id")
	}
}

func TestFileKey(t *testing.T) {
	for _, c := range []struct{ path, cwd, worktree, want string }{
		{"/w/app/internal/x.go", "/w/app/internal", "/w/app", "internal/x.go"},
		{"x.go", "/w/app/internal", "/w/app", "internal/x.go"},
		{"/elsewhere/y.go", "/w/app", "/w/app", "/elsewhere/y.go"},
		{"", "/w", "", ""},
	} {
		if got := fileKey(c.path, c.cwd, c.worktree); got != c.want {
			t.Errorf("fileKey(%q, %q, %q) = %q, want %q", c.path, c.cwd, c.worktree, got, c.want)
		}
	}
}

func TestTitles(t *testing.T) {
	if got := humanize("feat/bla-733_export-csv"); got != "Bla 733 export csv" {
		t.Errorf("humanize = %q", got)
	}
	if got := firstSentence("Exported invoices as CSV. Timezone left … files: a.go", 72); got != "Exported invoices as CSV" {
		t.Errorf("firstSentence = %q", got)
	}
	long := strings.Repeat("word ", 30)
	if got := firstSentence(long, 20); len([]rune(got)) > 21 || !strings.HasSuffix(got, "…") {
		t.Errorf("firstSentence long = %q", got)
	}
	threads := []ThreadInput{{Harness: "claude", Session: "a", Branch: "feat/bla-733-export"}}
	o := opts
	o.BranchTitle = func(string) (string, bool) { return "BLA-733: export", true }
	if g := Propose(threads, nil, o); g[0].Title != "BLA-733: export" {
		t.Errorf("branch title = %q", g[0].Title)
	}
	if g := Propose([]ThreadInput{{Harness: "claude", Session: "a", Cwd: "/w/app"}}, nil, opts); g[0].Title != "Work in app" {
		t.Errorf("fallback title = %q", g[0].Title)
	}
}
