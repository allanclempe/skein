package task

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/index"
	"github.com/allanclempe/skein/internal/pricing"
)

// Tokens are token counts and agent runtime.
type Tokens struct {
	Input        int64 `json:"input"`
	Output       int64 `json:"output"`
	CacheRead    int64 `json:"cache_read"`
	CacheWrite   int64 `json:"cache_write"`
	CacheWrite1h int64 `json:"cache_write_1h"`
	RuntimeMs    int64 `json:"runtime_ms"`
}

func (t *Tokens) add(u Tokens) {
	t.Input += u.Input
	t.Output += u.Output
	t.CacheRead += u.CacheRead
	t.CacheWrite += u.CacheWrite
	t.CacheWrite1h += u.CacheWrite1h
	t.RuntimeMs += u.RuntimeMs
}

// Spend is the tokens, runtime and cost of some usage, priced at read time
// (ADR 0015): usage the harness reported a cost for keeps it, other usage
// is estimated from the price table, and usage neither prices is unknown.
type Spend struct {
	Tokens
	// CostUSD is ReportedUSD plus EstimatedUSD; null when no part of the
	// usage has a cost.
	CostUSD *float64 `json:"cost_usd"`
	// ReportedUSD sums the costs harnesses reported; nil when none did.
	ReportedUSD *float64 `json:"reported_usd,omitempty"`
	// EstimatedUSD sums the read-time estimates; nil when there are none.
	// Estimates are never written into events.
	EstimatedUSD *float64 `json:"estimated_usd,omitempty"`
	// Estimated is true when part of CostUSD is an estimate.
	Estimated bool `json:"estimated"`
	// Unknown is true when part of the usage has no cost, reported or
	// estimated, so the real cost is higher than CostUSD.
	Unknown bool `json:"unknown"`
}

// Add adds o to s.
func (s *Spend) Add(o Spend) {
	s.Tokens.add(o.Tokens)
	s.CostUSD = addUSD(s.CostUSD, o.CostUSD)
	s.ReportedUSD = addUSD(s.ReportedUSD, o.ReportedUSD)
	s.EstimatedUSD = addUSD(s.EstimatedUSD, o.EstimatedUSD)
	s.Estimated = s.Estimated || o.Estimated
	s.Unknown = s.Unknown || o.Unknown
}

func addUSD(sum, v *float64) *float64 {
	switch {
	case v == nil:
		return sum
	case sum == nil:
		x := *v
		return &x
	}
	x := *sum + *v
	return &x
}

// ModelUsage is one model's usage and cost.
type ModelUsage struct {
	Model string `json:"model"`
	Spend
}

// Estimator prices one model's usage at read time, from a price table, for
// usage the harness reported no cost for; ok is false when it cannot price
// the model. Estimates are computed on every read and never written into
// events (docs/spec/events.md). With Service.Estimate nil, cost is the
// reported cost alone.
type Estimator func(model string, t Tokens) (usd float64, ok bool)

// pricedRow is a usage row with its cost.
type pricedRow struct {
	index.UsageRow
	Spend
}

// usage reads the rows f selects and prices each one.
func (s *Service) usage(ctx context.Context, f index.UsageFilter) ([]pricedRow, error) {
	rows, err := s.index.UsageRows(ctx, f)
	if err != nil {
		return nil, err
	}
	out := make([]pricedRow, len(rows))
	for i, r := range rows {
		out[i] = pricedRow{r, price(r, s.Estimate)}
	}
	return out, nil
}

// price prices one row: the cost the harness reported, else an estimate,
// else unknown.
func price(r index.UsageRow, estimate Estimator) Spend {
	sp := Spend{Tokens: Tokens{
		Input: r.Input, Output: r.Output, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite,
		CacheWrite1h: r.CacheWrite1h, RuntimeMs: r.RuntimeMs,
	}}
	if r.CostUSD != nil {
		sp.CostUSD, sp.ReportedUSD = addUSD(nil, r.CostUSD), addUSD(nil, r.CostUSD)
		return sp
	}
	if estimate != nil {
		if usd, ok := estimate(r.Model, sp.Tokens); ok {
			sp.CostUSD, sp.EstimatedUSD, sp.Estimated = &usd, addUSD(nil, &usd), true
			return sp
		}
	}
	sp.Unknown = true
	return sp
}

func threadKey(r pricedRow) string { return r.Harness + "\x00" + r.Session }

// sumBy adds up rows by key.
func sumBy(rows []pricedRow, key func(pricedRow) string) map[string]Spend {
	out := map[string]Spend{}
	for _, r := range rows {
		k := key(r)
		sp := out[k]
		sp.Add(r.Spend)
		out[k] = sp
	}
	return out
}

func total(rows []pricedRow) Spend {
	var sp Spend
	for _, r := range rows {
		sp.Add(r.Spend)
	}
	return sp
}

// byModel adds up rows per model, most expensive first.
func byModel(rows []pricedRow) []ModelUsage {
	out := []ModelUsage{}
	for model, sp := range sumBy(rows, func(r pricedRow) string { return r.Model }) {
		out = append(out, ModelUsage{model, sp})
	}
	slices.SortFunc(out, func(a, b ModelUsage) int {
		return cmp.Or(byCost(a.Spend, b.Spend), strings.Compare(a.Model, b.Model))
	})
	return out
}

// byCost orders the most expensive first, then the one with the most
// tokens, unknown costs counting as nothing.
func byCost(a, b Spend) int {
	usd := func(s Spend) float64 {
		if s.CostUSD == nil {
			return 0
		}
		return *s.CostUSD
	}
	tokens := func(s Spend) int64 { return s.Input + s.Output + s.CacheRead + s.CacheWrite }
	return cmp.Or(cmp.Compare(usd(b), usd(a)), cmp.Compare(tokens(b), tokens(a)))
}

// CostOptions selects the usage Cost adds up.
type CostOptions struct {
	// Task, when not empty, names the one task to add up, as Resolve takes
	// it.
	Task string
	// Since, when not zero, keeps the usage whose latest report is at or
	// after it: usage totals are cumulative per thread, segment and model,
	// so a total reported since then counts whole.
	Since time.Time
}

// CostBuckets breaks Total into three mutually exclusive, collectively
// exhaustive buckets that always reconcile to 100% of total usage.
type CostBuckets struct {
	Tasks    Spend `json:"tasks"`
	Untasked Spend `json:"untasked"`
	AdHoc    Spend `json:"ad_hoc"`
}

// UntaskedCost is unclaimed, unacknowledged usage grouped by repo and branch.
type UntaskedCost struct {
	Repo    string `json:"repo,omitempty"`
	Branch  string `json:"branch,omitempty"`
	Threads int    `json:"threads"`
	Spend
}

// AdHocCost is acknowledged ad-hoc usage (detached + dismissed threads, plus
// segments explicitly reassigned to untasked).
type AdHocCost struct {
	Threads int `json:"threads"`
	Spend
}

// CostReport is usage and cost added up per task, untasked repo/branch,
// acknowledged ad-hoc, thread and model, reconciling to 100% of Total.
type CostReport struct {
	Since   *time.Time  `json:"since,omitempty"`
	Total   Spend       `json:"total"`
	Buckets CostBuckets `json:"buckets"`
	// Tasks are most expensive first (actual tasks only).
	Tasks []TaskCost `json:"tasks"`
	// Untasked groups unclaimed, unacknowledged usage by repo and branch,
	// most expensive first.
	Untasked []UntaskedCost `json:"untasked"`
	// AdHoc sums acknowledged ad-hoc usage (detached and dismissed).
	AdHoc   AdHocCost    `json:"ad_hoc"`
	Threads []ThreadCost `json:"threads"`
	Models  []ModelUsage `json:"models"`
}

// TaskCost is one task's usage and cost.
type TaskCost struct {
	ID      string `json:"id"`
	ShortID string `json:"short_id,omitempty"`
	Title   string `json:"title,omitempty"`
	Spend
}

// Cost bucket names for ThreadCost.Bucket.
const (
	BucketTask     = "task"
	BucketUntasked = "untasked"
	BucketAdHoc    = "ad_hoc"
)

// ThreadCost is one thread's usage and cost toward one bucket/task. A thread
// that moved between tasks or detached has one ThreadCost per bucket/task.
type ThreadCost struct {
	Bucket      string `json:"bucket"`
	Task        string `json:"task"`
	TaskShortID string `json:"task_short_id,omitempty"`
	Harness     string `json:"harness"`
	Session     string `json:"session"`
	Repo        string `json:"repo,omitempty"`
	Branch      string `json:"branch,omitempty"`
	Spend
}

// Cost adds up the usage opts selects into three reconciling buckets (tasks,
// untasked by repo/branch, and acknowledged ad-hoc), plus per-thread and
// per-model views, priced at read time. It reads the index only; nothing is
// written.
func (s *Service) Cost(ctx context.Context, opts CostOptions) (CostReport, error) {
	if err := s.Sync(ctx); err != nil {
		return CostReport{}, err
	}
	var f index.UsageFilter
	if opts.Task != "" {
		t, err := s.resolve(ctx, opts.Task)
		if err != nil {
			return CostReport{}, err
		}
		f.Task = t.ID
	}
	rep := CostReport{Tasks: []TaskCost{}, Untasked: []UntaskedCost{}, Threads: []ThreadCost{}}
	if !opts.Since.IsZero() {
		since := opts.Since.UTC()
		rep.Since = &since
		f.SinceHLC = fmt.Sprintf("%013d", max(since.UnixMilli(), 0))
	}
	rows, err := s.usage(ctx, f)
	if err != nil {
		return CostReport{}, err
	}
	all, short, err := s.all(ctx)
	if err != nil {
		return CostReport{}, err
	}
	titles := make(map[string]string, len(all))
	for _, t := range all {
		titles[t.ID] = t.Title
	}
	allThreads, err := s.index.Threads(ctx, index.ThreadFilter{Dismissed: true})
	if err != nil {
		return CostReport{}, err
	}
	threadMeta := make(map[index.ThreadKey]index.Thread, len(allThreads))
	for _, th := range allThreads {
		threadMeta[index.ThreadKey{Harness: th.Harness, Session: th.Session}] = th
	}

	rep.Total = total(rows)
	rep.Models = byModel(rows)

	taskSpend := map[string]Spend{}
	type untaskedKey struct{ repo, branch string }
	untaskedSpend := map[untaskedKey]Spend{}
	untaskedThreads := map[untaskedKey]map[index.ThreadKey]bool{}
	adHocThreads := map[index.ThreadKey]bool{}

	type threadBucket struct {
		bucket, task, harness, session string
	}
	threads := map[threadBucket]Spend{}

	for _, r := range rows {
		tk := index.ThreadKey{Harness: r.Harness, Session: r.Session}
		meta := threadMeta[tk]
		var bucket string
		switch {
		case r.Task != "":
			bucket = BucketTask
			rep.Buckets.Tasks.Add(r.Spend)
			sp := taskSpend[r.Task]
			sp.Add(r.Spend)
			taskSpend[r.Task] = sp
		case r.AdHoc:
			bucket = BucketAdHoc
			rep.Buckets.AdHoc.Add(r.Spend)
			rep.AdHoc.Spend.Add(r.Spend)
			adHocThreads[tk] = true
		default:
			bucket = BucketUntasked
			rep.Buckets.Untasked.Add(r.Spend)
			uk := untaskedKey{repo: meta.Repo, branch: meta.Branch}
			sp := untaskedSpend[uk]
			sp.Add(r.Spend)
			untaskedSpend[uk] = sp
			if untaskedThreads[uk] == nil {
				untaskedThreads[uk] = map[index.ThreadKey]bool{}
			}
			untaskedThreads[uk][tk] = true
		}
		tb := threadBucket{bucket: bucket, task: r.Task, harness: r.Harness, session: r.Session}
		sp := threads[tb]
		sp.Add(r.Spend)
		threads[tb] = sp
	}
	rep.AdHoc.Threads = len(adHocThreads)

	for id, sp := range taskSpend {
		rep.Tasks = append(rep.Tasks, TaskCost{ID: id, ShortID: short.short[id], Title: titles[id], Spend: sp})
	}
	slices.SortFunc(rep.Tasks, func(a, b TaskCost) int { return cmp.Or(byCost(a.Spend, b.Spend), strings.Compare(a.ID, b.ID)) })

	for uk, sp := range untaskedSpend {
		rep.Untasked = append(rep.Untasked, UntaskedCost{
			Repo: uk.repo, Branch: uk.branch, Threads: len(untaskedThreads[uk]), Spend: sp,
		})
	}
	slices.SortFunc(rep.Untasked, func(a, b UntaskedCost) int {
		return cmp.Or(byCost(a.Spend, b.Spend), strings.Compare(a.Repo, b.Repo), strings.Compare(a.Branch, b.Branch))
	})

	for k, sp := range threads {
		meta := threadMeta[index.ThreadKey{Harness: k.harness, Session: k.session}]
		rep.Threads = append(rep.Threads, ThreadCost{
			Bucket: k.bucket, Task: k.task, TaskShortID: short.short[k.task],
			Harness: k.harness, Session: k.session, Repo: meta.Repo, Branch: meta.Branch, Spend: sp,
		})
	}
	slices.SortFunc(rep.Threads, func(a, b ThreadCost) int {
		return cmp.Or(byCost(a.Spend, b.Spend), strings.Compare(a.Task, b.Task),
			strings.Compare(a.Harness, b.Harness), strings.Compare(a.Session, b.Session),
			strings.Compare(a.Bucket, b.Bucket))
	})
	return rep, nil
}

// Costs returns every task's usage and cost by task id, priced at read
// time; a task without usage is absent.
func (s *Service) Costs(ctx context.Context) (map[string]Spend, error) {
	rows, err := s.usage(ctx, index.UsageFilter{})
	if err != nil {
		return nil, err
	}
	out := sumBy(rows, func(r pricedRow) string { return r.Task })
	delete(out, "")
	return out, nil
}

// TableEstimator returns the Estimator that prices usage from t.
func TableEstimator(t *pricing.Table) Estimator {
	return func(model string, u Tokens) (float64, bool) {
		return t.Estimate(model, pricing.Tokens{
			Input: u.Input, Output: u.Output, CacheRead: u.CacheRead,
			CacheWrite: u.CacheWrite, CacheWrite1h: u.CacheWrite1h,
		})
	}
}

// UnclaimedSpend returns, per thread, the usage no task claims, priced at
// read time; a thread without such usage is absent. It reads the index as
// it is, without syncing it first, so it can run under the store lock.
func (s *Service) UnclaimedSpend(ctx context.Context) (map[ThreadRef]Spend, error) {
	rows, err := s.usage(ctx, index.UsageFilter{})
	if err != nil {
		return nil, err
	}
	out := map[ThreadRef]Spend{}
	for _, r := range rows {
		if r.Task != "" {
			continue
		}
		k := ThreadRef{Harness: r.Harness, Session: r.Session}
		sp := out[k]
		sp.Add(r.Spend)
		out[k] = sp
	}
	return out, nil
}

// UnclaimedThreadSpend returns the usage of the thread th that no task
// claims, priced at read time, as UnclaimedSpend does for every thread but
// reading only th's rows; zero when it has none.
func (s *Service) UnclaimedThreadSpend(ctx context.Context, th ThreadRef) (Spend, error) {
	rows, err := s.usage(ctx, index.UsageFilter{Harness: th.Harness, Session: th.Session})
	if err != nil {
		return Spend{}, err
	}
	var out Spend
	for _, r := range rows {
		if r.Task == "" {
			out.Add(r.Spend)
		}
	}
	return out, nil
}
