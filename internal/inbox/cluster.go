package inbox

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Scores is an affinity split by signal, each part already weighted, and
// their total, rounded to 3 decimals for display.
type Scores struct {
	Branch float64 `json:"branch"`
	Files  float64 `json:"files"`
	Text   float64 `json:"text"`
	Place  float64 `json:"place"`
	Time   float64 `json:"time"`
	Total  float64 `json:"total"`
}

func scoresOf(p parts) Scores {
	r := func(v float64) float64 { return math.Round(v*1000) / 1000 }
	return Scores{r(p.branch), r(p.files), r(p.text), r(p.place), r(p.time), r(p.total())}
}

// Group is a proposed batch of unattached threads: likely one piece of
// work, with the open task it likely belongs to.
type Group struct {
	// ID is derived from the member threads alone, so it names the same
	// threads in a listing and in a later accept or dismiss, and a group
	// whose members changed in between gets another ID.
	ID string
	// Members index the threads Propose was given.
	Members []int
	// Scores is the average affinity over the pairs of members; zero for
	// a single thread.
	Scores Scores
	// Reasons say in words why the members were grouped.
	Reasons []string
	// Match is the open task proposed for the group; nil when none
	// reaches MatchThreshold.
	Match *Match
	// Title is the title proposed for a new task.
	Title string
}

// Match is an open task proposed for a group.
type Match struct {
	// Task indexes the tasks Propose was given.
	Task int
	// Scores is the average affinity of the members to the task.
	Scores  Scores
	Reasons []string
}

// Options tune Propose.
type Options struct {
	// IgnoredBranches are default branch names, which say nothing about
	// the work (config [resolve] ignore_branches).
	IgnoredBranches []string
	// BranchTitle, when set, titles a task after a branch, such as
	// "BLA-733: export csv" for a branch naming a configured ticket key;
	// ok false falls back to the branch's words.
	BranchTitle func(branch string) (title string, ok bool)
}

// Propose groups threads by average-linkage agglomerative clustering of
// their affinity and matches each group to the open task its threads have
// the highest average affinity to, when that reaches MatchThreshold. Every
// thread is in exactly one group. The result depends only on its inputs,
// not on their order: groups are ordered by their newest thread, newest
// first, then by ID.
func Propose(threads []ThreadInput, tasks []TaskInput, opts Options) []Group {
	if len(threads) == 0 {
		return nil
	}
	// Work in a canonical order; Members index the caller's slice.
	order := make([]int, len(threads))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		return cmp.Or(strings.Compare(threads[a].Harness, threads[b].Harness), strings.Compare(threads[a].Session, threads[b].Session))
	})
	taskOrder := make([]int, len(tasks))
	for i := range taskOrder {
		taskOrder[i] = i
	}
	slices.SortFunc(taskOrder, func(a, b int) int { return strings.Compare(tasks[a].ID, tasks[b].ID) })

	feats, taskFeats := featuresOf(threads, order, tasks, taskOrder, opts.IgnoredBranches)
	clusters := cluster(feats)

	groups := make([]Group, 0, len(clusters))
	for _, c := range clusters {
		g := Group{}
		for _, m := range c {
			g.Members = append(g.Members, order[m])
		}
		g.ID = groupID(threads, g.Members)
		g.Scores, g.Reasons = describeGroup(threads, g.Members, feats, c)
		g.Match = match(c, feats, taskFeats, taskOrder, tasks, threads, order)
		g.Title = suggestTitle(threads, g.Members, feats, c, opts)
		groups = append(groups, g)
	}
	newest := func(g Group) time.Time {
		var t time.Time
		for _, m := range g.Members {
			if threads[m].StartedAt.After(t) {
				t = threads[m].StartedAt
			}
		}
		return t
	}
	slices.SortFunc(groups, func(a, b Group) int {
		return cmp.Or(newest(b).Compare(newest(a)), strings.Compare(a.ID, b.ID))
	})
	return groups
}

// featuresOf computes the features of the threads, in order, and of the
// tasks, in taskOrder, with TF-IDF over all their texts together.
func featuresOf(threads []ThreadInput, order []int, tasks []TaskInput, taskOrder []int, ignored []string) ([]features, []taskFeatures) {
	docs := make([]string, 0, len(order)+len(taskOrder))
	for _, i := range order {
		docs = append(docs, threads[i].Summary)
	}
	for _, i := range taskOrder {
		docs = append(docs, tasks[i].Title+"\n"+tasks[i].Text)
	}
	vecs := tfidf(docs)
	feats := make([]features, len(order))
	for k, i := range order {
		feats[k] = newFeatures(threads[i], ignored)
		feats[k].vec = vecs[k]
	}
	taskFeats := make([]taskFeatures, len(taskOrder))
	for k, i := range taskOrder {
		t := tasks[i]
		tf := taskFeatures{vec: vecs[len(order)+k]}
		for _, th := range t.Threads {
			tf.threads = append(tf.threads, newFeatures(th, ignored))
		}
		for _, key := range t.Tickets {
			tf.keys = append(tf.keys, keyPattern(key))
		}
		taskFeats[k] = tf
	}
	return feats, taskFeats
}

// cluster merges, while any pair of clusters has an average affinity of
// at least ClusterThreshold, the pair with the highest; ties go to the
// pair that comes first. Average linkage rather than single linkage (any
// pair above the threshold) keeps a thread similar to two unrelated ones
// from chaining them together. Clusters list indexes into feats in order,
// and are ordered by their first one.
func cluster(feats []features) [][]int {
	n := len(feats)
	clusters := make([][]int, n)
	sum := make([][]float64, n)
	for i := range n {
		clusters[i] = []int{i}
		sum[i] = make([]float64, n)
	}
	for i := range n {
		for j := i + 1; j < n; j++ {
			a := affinity(feats[i], feats[j]).total()
			sum[i][j], sum[j][i] = a, a
		}
	}
	alive := make([]bool, n)
	for i := range alive {
		alive[i] = true
	}
	for {
		bi, bj, best := -1, -1, 0.0
		for i := range n {
			if !alive[i] {
				continue
			}
			for j := i + 1; j < n; j++ {
				if !alive[j] {
					continue
				}
				avg := sum[i][j] / float64(len(clusters[i])*len(clusters[j]))
				if avg >= ClusterThreshold && (bi < 0 || avg > best) {
					bi, bj, best = i, j, avg
				}
			}
		}
		if bi < 0 {
			break
		}
		clusters[bi] = append(clusters[bi], clusters[bj]...)
		slices.Sort(clusters[bi])
		alive[bj] = false
		for k := range n {
			if alive[k] && k != bi {
				sum[bi][k] += sum[bj][k]
				sum[k][bi] = sum[bi][k]
			}
		}
	}
	var out [][]int
	for i := range n {
		if alive[i] {
			out = append(out, clusters[i])
		}
	}
	return out
}

// groupID derives a group's ID from its members' harness and session.
func groupID(threads []ThreadInput, members []int) string {
	keys := make([]string, len(members))
	for i, m := range members {
		keys[i] = threads[m].Harness + "/" + threads[m].Session
	}
	slices.Sort(keys)
	sum := sha256.Sum256([]byte(strings.Join(keys, "\n")))
	return "p" + hex.EncodeToString(sum[:])[:8]
}

// describeGroup returns the average pairwise affinity of a group and the
// reasons for it.
func describeGroup(threads []ThreadInput, members []int, feats []features, c []int) (Scores, []string) {
	if len(c) < 2 {
		return Scores{}, nil
	}
	var avg parts
	pairs := 0
	for x := range c {
		for y := x + 1; y < len(c); y++ {
			p := affinity(feats[c[x]], feats[c[y]])
			avg.branch += p.branch
			avg.files += p.files
			avg.text += p.text
			avg.place += p.place
			avg.time += p.time
			pairs++
		}
	}
	scale(&avg, 1/float64(pairs))
	fs := make([]features, len(c))
	for i, k := range c {
		fs[i] = feats[k]
	}
	var starts []time.Time
	for _, m := range members {
		starts = append(starts, threads[m].StartedAt)
	}
	return scoresOf(avg), reasons(avg, fs, nil, starts)
}

// match returns the best open task for the cluster c, if any reaches
// MatchThreshold.
func match(c []int, feats []features, taskFeats []taskFeatures, taskOrder []int, tasks []TaskInput, threads []ThreadInput, order []int) *Match {
	best, bestScore := -1, 0.0
	var bestParts parts
	for k, tf := range taskFeats {
		var avg parts
		for _, m := range c {
			p := taskAffinity(feats[m], tf)
			avg.branch += p.branch
			avg.files += p.files
			avg.text += p.text
			avg.place += p.place
			avg.time += p.time
		}
		scale(&avg, 1/float64(len(c)))
		if s := avg.total(); s >= MatchThreshold && (best < 0 || s > bestScore) {
			best, bestScore, bestParts = k, s, avg
		}
	}
	if best < 0 {
		return nil
	}
	fs := make([]features, len(c))
	var starts []time.Time
	for i, m := range c {
		fs[i] = feats[m]
		starts = append(starts, threads[order[m]].StartedAt)
	}
	tf := taskFeats[best]
	return &Match{Task: taskOrder[best], Scores: scoresOf(bestParts), Reasons: reasons(bestParts, fs, &tf, starts)}
}

func scale(p *parts, f float64) {
	p.branch *= f
	p.files *= f
	p.text *= f
	p.place *= f
	p.time *= f
}

// reasons puts the signals of an affinity into words: what the threads fs
// share with each other, or with the task t when it is not nil.
func reasons(p parts, fs []features, t *taskFeatures, starts []time.Time) []string {
	var out []string
	if p.branch > 0 {
		var branches []string
		for _, f := range fs {
			if f.branch != "" && !slices.Contains(branches, f.branch) {
				branches = append(branches, f.branch)
			}
		}
		slices.Sort(branches)
		if t != nil {
			out = append(out, "on the task's branch or one naming its ticket: "+strings.Join(branches, ", "))
		} else {
			out = append(out, "same branch "+strings.Join(branches, ", "))
		}
	}
	if p.files > 0 {
		shared := sharedFiles(fs, t)
		if len(shared) > 0 {
			names := make([]string, 0, 3)
			for _, f := range shared[:min(3, len(shared))] {
				names = append(names, path.Base(f[strings.Index(f, ":")+1:]))
			}
			more := ""
			if len(shared) > 3 {
				more = fmt.Sprintf(" (+%d)", len(shared)-3)
			}
			out = append(out, fmt.Sprintf("%d edited %s in common: %s%s", len(shared), plural(len(shared), "file", "files"),
				strings.Join(names, ", "), more))
		}
	}
	if p.text >= 0.02 {
		if ts := sharedTerms(fs, t); len(ts) > 0 {
			out = append(out, "similar summaries: "+strings.Join(ts, ", "))
		} else {
			out = append(out, "similar summaries")
		}
	}
	if p.place > 0 {
		repo, cwd := fs[0].repo, fs[0].cwd
		for _, f := range fs[1:] {
			if f.repo != repo {
				repo = ""
			}
			if f.cwd != cwd {
				cwd = ""
			}
		}
		switch {
		case repo != "":
			out = append(out, "same repo "+repo)
		case cwd != "":
			out = append(out, "same directory "+cwd)
		default:
			out = append(out, "same repo")
		}
	}
	if p.time > 0 && t == nil {
		lo, hi := starts[0], starts[0]
		for _, s := range starts[1:] {
			if s.Before(lo) {
				lo = s
			}
			if s.After(hi) {
				hi = s
			}
		}
		out = append(out, "started within "+span(hi.Sub(lo)))
	} else if p.time > 0 {
		out = append(out, "started close to its threads")
	}
	return out
}

// sharedFiles returns the file keys at least two of fs edited, or, with a
// task, the ones any of fs shares with the task's threads, sorted.
func sharedFiles(fs []features, t *taskFeatures) []string {
	count := map[string]int{}
	for _, f := range fs {
		for k := range f.files {
			count[k]++
		}
	}
	var out []string
	for k, n := range count {
		switch {
		case t == nil && n >= 2:
			out = append(out, k)
		case t != nil:
			for _, o := range t.threads {
				if o.files[k] {
					out = append(out, k)
					break
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

// sharedTerms returns up to 3 terms at least two of fs have, or, with a
// task, that fs have in common with it, heaviest first.
func sharedTerms(fs []features, t *taskFeatures) []string {
	weight := map[string]float64{}
	count := map[string]int{}
	for _, f := range fs {
		for i, term := range f.vec.terms {
			w := f.vec.weights[i]
			if t != nil {
				tw := t.vec.weight(term)
				if tw == 0 {
					continue
				}
				w *= tw
			}
			weight[term] += w
			count[term]++
		}
	}
	var ts []string
	for term, n := range count {
		if t != nil || n >= 2 {
			ts = append(ts, term)
		}
	}
	slices.SortFunc(ts, func(a, b string) int { return cmp.Or(cmp.Compare(weight[b], weight[a]), strings.Compare(a, b)) })
	return ts[:min(3, len(ts))]
}

// suggestTitle proposes a title for a new task holding the group: from
// the branch all its threads share, else its newest summary's first
// sentence, else its place.
func suggestTitle(threads []ThreadInput, members []int, feats []features, c []int, opts Options) string {
	branch := feats[c[0]].branch
	for _, k := range c[1:] {
		if feats[k].branch != branch {
			branch = ""
		}
	}
	if branch != "" {
		if opts.BranchTitle != nil {
			if t, ok := opts.BranchTitle(branch); ok && t != "" {
				return t
			}
		}
		if t := humanize(branch); t != "" {
			return t
		}
	}
	newest := members[0]
	for _, m := range members[1:] {
		if threads[m].StartedAt.After(threads[newest].StartedAt) {
			newest = m
		}
	}
	for _, m := range append([]int{newest}, members...) {
		if s := firstSentence(threads[m].Summary, 72); s != "" {
			return s
		}
	}
	th := threads[newest]
	place := or(th.Repo, th.Cwd)
	if place == "" {
		return "Untitled work"
	}
	return "Work in " + filepath.Base(filepath.FromSlash(place))
}

var branchSeparators = regexp.MustCompile(`[/_\-.\s]+`)

// humanize turns a branch name into words: the part after its last / (a
// feat/ or user/ prefix says nothing), separators as spaces, the first
// letter capitalized.
func humanize(branch string) string {
	if i := strings.LastIndex(branch, "/"); i >= 0 && i < len(branch)-1 {
		branch = branch[i+1:]
	}
	s := strings.TrimSpace(branchSeparators.ReplaceAllString(branch, " "))
	if s == "" {
		return ""
	}
	r := []rune(s)
	return strings.ToUpper(string(r[0])) + string(r[1:])
}

// firstSentence returns the first sentence of a summary, cut to n runes at
// a word boundary.
func firstSentence(s string, n int) string {
	s = strings.TrimSpace(s)
	for _, sep := range []string{" … ", " · ", ". ", "\n"} {
		if i := strings.Index(s, sep); i >= 0 {
			s = s[:i]
		}
	}
	s = strings.TrimSpace(strings.TrimSuffix(s, "."))
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	cut := string(r[:n])
	if i := strings.LastIndex(cut, " "); i > n/2 {
		cut = cut[:i]
	}
	return strings.TrimSpace(cut) + "…"
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// span formats a duration coarsely: minutes, hours or days.
func span(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", max(1, int(d.Round(time.Minute)/time.Minute)))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Round(time.Hour)/time.Hour))
	}
	return fmt.Sprintf("%dd", int(d.Round(24*time.Hour)/(24*time.Hour)))
}
