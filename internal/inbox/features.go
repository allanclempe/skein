package inbox

import (
	"math"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/allanclempe/skein/internal/config"
)

// Weights of the affinity between two threads, or a thread and a task
// (ADR 0023). They add up to 1.40: no single signal but a shared feature
// branch reaches ClusterThreshold alone.
const (
	// WeightBranch counts when both are on the same branch of the same
	// repository, and that branch is not a default one (main, master...).
	WeightBranch = 0.50
	// WeightFiles scales the Jaccard index of the files they edited.
	WeightFiles = 0.35
	// WeightText scales the TF-IDF cosine similarity of their summaries.
	WeightText = 0.25
	// WeightPlace counts when they ran in the same repository or, without
	// one, the same working directory.
	WeightPlace = 0.15
	// WeightTime scales how close their start times are: all of it at the
	// same instant, nothing TimeWindow or more apart.
	WeightTime = 0.15
	// TimeWindow is the start time distance at which time stops counting.
	TimeWindow = 24 * time.Hour

	// ClusterThreshold is the average affinity two groups need to merge.
	ClusterThreshold = 0.50
	// MatchThreshold is the average affinity of a group's threads to an
	// open task needed to propose that task.
	MatchThreshold = 0.45
)

// ThreadInput is what triage knows about one unattached thread.
type ThreadInput struct {
	Harness   string
	Session   string
	Repo      string
	Cwd       string
	Worktree  string
	Branch    string
	StartedAt time.Time
	Summary   string
	// Files are the files it edited as its transcript names them; empty
	// when its transcript is not on this device.
	Files []string
}

// TaskInput is what triage knows about one open task.
type TaskInput struct {
	ID    string
	Title string
	// Text is the rest of its search document: ticket keys and titles,
	// its threads' summaries.
	Text string
	// Tickets are the keys of its linked tickets (BLA-733).
	Tickets []string
	// Threads are its threads, with what is known of them.
	Threads []ThreadInput
}

// features are a thread's normalized signals.
type features struct {
	branch string // "" for a default branch or none
	repo   string
	cwd    string
	start  time.Time
	files  map[string]bool
	vec    vector
}

// taskFeatures are an open task's signals: its threads', and its text.
type taskFeatures struct {
	threads []features
	keys    []*regexp.Regexp // its ticket keys as they appear in a branch
	vec     vector
}

// parts is an affinity split by signal, each already weighted.
type parts struct {
	branch, files, text, place, time float64
}

func (p parts) total() float64 { return p.branch + p.files + p.text + p.place + p.time }

// newFeatures normalizes t, with ignored the default branch names.
func newFeatures(t ThreadInput, ignored []string) features {
	f := features{repo: t.Repo, cwd: t.Cwd, start: t.StartedAt, files: map[string]bool{}}
	if t.Branch != "" && !config.BranchIgnored(t.Branch, ignored) {
		f.branch = t.Branch
	}
	place := or(t.Repo, or(t.Worktree, t.Cwd))
	for _, p := range t.Files {
		if k := fileKey(p, t.Cwd, t.Worktree); k != "" {
			f.files[place+":"+k] = true
		}
	}
	return f
}

// fileKey turns a path a transcript names into one comparable across
// threads of the same repository: relative to the worktree root, else to
// the working directory, in slash form. A relative path is relative to the
// working directory.
func fileKey(p, cwd, worktree string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) && cwd != "" {
		p = filepath.Join(cwd, p)
	}
	p = filepath.Clean(p)
	for _, root := range []string{worktree, cwd} {
		if root == "" {
			continue
		}
		if rel, err := filepath.Rel(root, p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return path.Clean(filepath.ToSlash(rel))
		}
	}
	return filepath.ToSlash(p)
}

// affinity is how likely a and b are one piece of work.
func affinity(a, b features) parts {
	var p parts
	if a.branch != "" && a.branch == b.branch && a.repo == b.repo {
		p.branch = WeightBranch
	}
	p.files = WeightFiles * jaccard(a.files, b.files)
	p.text = WeightText * a.vec.cosine(b.vec)
	if samePlace(a, b) {
		p.place = WeightPlace
	}
	p.time = WeightTime * proximity(a.start, b.start)
	return p
}

// taskAffinity is how likely thread f belongs to task t: its branch is a
// branch of the task's threads or names one of its tickets; its files,
// place and time against the task's closest thread; its summary against
// the task's whole text.
func taskAffinity(f features, t taskFeatures) parts {
	var p parts
	for _, o := range t.threads {
		q := affinity(f, o)
		p.branch = max(p.branch, q.branch)
		p.files = max(p.files, q.files)
		p.place = max(p.place, q.place)
		p.time = max(p.time, q.time)
	}
	if f.branch != "" && p.branch == 0 {
		for _, re := range t.keys {
			if re.MatchString(f.branch) {
				p.branch = WeightBranch
				break
			}
		}
	}
	p.text = WeightText * f.vec.cosine(t.vec)
	return p
}

func samePlace(a, b features) bool {
	if a.repo != "" || b.repo != "" {
		return a.repo == b.repo
	}
	return a.cwd != "" && a.cwd == b.cwd
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for k := range a {
		if b[k] {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}

func proximity(a, b time.Time) float64 {
	if a.IsZero() || b.IsZero() {
		return 0
	}
	d := a.Sub(b)
	if d < 0 {
		d = -d
	}
	return max(0, 1-float64(d)/float64(TimeWindow))
}

// keyPattern matches a ticket key in a branch name between separators, in
// any case, as resolve.Matcher does for configured prefixes.
func keyPattern(key string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:^|[/_\-\s])` + regexp.QuoteMeta(key) + `(?:$|[/_\-\s.])`)
}

// vector is a TF-IDF vector of unit length, its terms in order, so sums
// over it do not depend on map order.
type vector struct {
	terms   []string
	weights []float64
}

func (v vector) cosine(o vector) float64 {
	var dot float64
	for i, j := 0, 0; i < len(v.terms) && j < len(o.terms); {
		switch strings.Compare(v.terms[i], o.terms[j]) {
		case -1:
			i++
		case 1:
			j++
		default:
			dot += v.weights[i] * o.weights[j]
			i++
			j++
		}
	}
	return min(dot, 1)
}

// weight returns the weight of term t, 0 when absent.
func (v vector) weight(t string) float64 {
	if i, ok := slices.BinarySearch(v.terms, t); ok {
		return v.weights[i]
	}
	return 0
}

// stopwords are frequent English words and summary boilerplate that say
// nothing about the work.
var stopwords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`the and for with that this from into are was were has have had not but
		all any can its it's our you your they them then than there their what when which who will would
		should could been being also just only more most some such now new use used using via per out off
		over under about after before again done left file files added add adds fix fixed fixes update
		updated updates make made change changed changes work working session`) {
		stopwords[w] = true
	}
}

// terms splits text into lowercase words of at least 3 letters or digits,
// without stopwords or bare numbers.
func terms(text string) []string {
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len([]rune(w)) < 3 || stopwords[w] || strings.IndexFunc(w, unicode.IsLetter) < 0 {
			continue
		}
		out = append(out, w)
	}
	return out
}

// tfidf returns the unit TF-IDF vector of every document, with the inverse
// document frequency taken over docs themselves (smoothed, so a term in
// every document still weighs a little).
func tfidf(docs []string) []vector {
	counts := make([]map[string]int, len(docs))
	df := map[string]int{}
	for i, d := range docs {
		counts[i] = map[string]int{}
		for _, t := range terms(d) {
			if counts[i][t] == 0 {
				df[t]++
			}
			counts[i][t]++
		}
	}
	n := float64(len(docs))
	out := make([]vector, len(docs))
	for i, c := range counts {
		var v vector
		for t := range c {
			v.terms = append(v.terms, t)
		}
		sort.Strings(v.terms)
		var norm float64
		for _, t := range v.terms {
			w := (1 + math.Log(float64(c[t]))) * (math.Log((n+1)/float64(df[t]+1)) + 1)
			v.weights = append(v.weights, w)
			norm += w * w
		}
		if norm > 0 {
			norm = math.Sqrt(norm)
			for k := range v.weights {
				v.weights[k] /= norm
			}
		}
		out[i] = v
	}
	return out
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
