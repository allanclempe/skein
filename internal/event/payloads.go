package event

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/allanclempe/skein/internal/hlc"
	"github.com/oklog/ulid/v2"
)

// Canonical harness names. A new harness is added to docs/spec/events.md
// before anything writes it.
const (
	HarnessClaude = "claude"
	HarnessCodex  = "codex"
	HarnessAgy    = "agy"
)

var harnessOrder = []string{HarnessClaude, HarnessCodex, HarnessAgy}

var harnesses = map[string]bool{
	HarnessClaude: true,
	HarnessCodex:  true,
	HarnessAgy:    true,
}

// Harnesses returns the registered harness names in canonical order.
func Harnesses() []string { return append([]string(nil), harnessOrder...) }

// KnownHarness reports whether name is a registered harness, one writers
// may emit.
func KnownHarness(name string) bool { return harnesses[name] }

// Payload is the typed data of one event type.
type Payload interface {
	// EventType is the type whose data this payload is.
	EventType() Type
	check() []error
}

// DecodeData decodes e's data into the payload type T. Unknown fields are
// ignored and absent data decodes to the zero value, as reads are lenient.
// It fails when T is not the payload of e's type.
func DecodeData[T Payload](e Event) (T, error) {
	var p T
	if p.EventType() != e.Type {
		return p, fmt.Errorf("event %s: %s data cannot decode %s", e.ID, p.EventType(), e.Type)
	}
	if len(e.Data) == 0 {
		return p, nil
	}
	if err := json.Unmarshal(e.Data, &p); err != nil {
		return p, fmt.Errorf("event %s: decode %s data: %w", e.ID, e.Type, err)
	}
	return p, nil
}

// TaskCreatedData is the data of task.created.
type TaskCreatedData struct {
	Title string `json:"title"`
}

// TaskRenamedData is the data of task.renamed.
type TaskRenamedData struct {
	Title string `json:"title"`
}

// TaskClosedData is the (empty) data of task.closed.
type TaskClosedData struct{}

// TaskReopenedData is the (empty) data of task.reopened.
type TaskReopenedData struct{}

// TicketLinkedData is the data of ticket.linked.
type TicketLinkedData struct {
	// Provider is "" when unspecified: a bare key with no prefix mapping.
	Provider string `json:"provider"`
	Key      string `json:"key"`
	URL      string `json:"url,omitempty"`
}

// TicketUnlinkedData is the data of ticket.unlinked.
type TicketUnlinkedData struct {
	// Link is the id of the ticket.linked event it cancels.
	Link string `json:"link"`
}

// TicketRefreshedData is the data of ticket.refreshed.
type TicketRefreshedData struct {
	Provider string `json:"provider"`
	Key      string `json:"key"`
	Title    string `json:"title,omitempty"`
	Status   string `json:"status,omitempty"`
}

// PRLinkedData is the data of pr.linked.
type PRLinkedData struct {
	Provider string `json:"provider"`
	Repo     string `json:"repo"`
	Number   int    `json:"number"`
	URL      string `json:"url,omitempty"`
}

// PRUnlinkedData is the data of pr.unlinked.
type PRUnlinkedData struct {
	// Link is the id of the pr.linked event it cancels.
	Link string `json:"link"`
}

// PR states a pr.refreshed reports.
const (
	PROpen   = "open"
	PRMerged = "merged"
	PRClosed = "closed" // closed without being merged
)

// PRRefreshedData is the data of pr.refreshed. Draft qualifies an open pull
// request and folds together with State; Title, when empty, was not
// reported.
type PRRefreshedData struct {
	Provider string `json:"provider"`
	Repo     string `json:"repo"`
	Number   int    `json:"number"`
	State    string `json:"state"`
	Draft    bool   `json:"draft,omitempty"`
	Title    string `json:"title,omitempty"`
	Head     string `json:"head,omitempty"`
}

// CommitLinkedData is the data of commit.linked.
type CommitLinkedData struct {
	Repo string `json:"repo"`
	SHA  string `json:"sha"`
}

// CommitUnlinkedData is the data of commit.unlinked.
type CommitUnlinkedData struct {
	// Link is the id of the commit.linked event it cancels.
	Link string `json:"link"`
}

// ThreadSeenData is the data of thread.seen.
type ThreadSeenData struct {
	Harness   string    `json:"harness"`
	Session   string    `json:"session"`
	Cwd       string    `json:"cwd"`
	StartedAt time.Time `json:"started_at"`
	Branch    string    `json:"branch,omitempty"`
	Path      string    `json:"path,omitempty"`
	Repo      string    `json:"repo,omitempty"`
	Worktree  string    `json:"worktree,omitempty"`
}

// ThreadDismissedData is the data of thread.dismissed.
type ThreadDismissedData struct {
	Harness string `json:"harness"`
	Session string `json:"session"`
}

// ThreadRestoredData is the data of thread.restored.
type ThreadRestoredData struct {
	Harness string `json:"harness"`
	Session string `json:"session"`
}

// Segment provenance values written in segment.started's optional via field.
const (
	ViaExplicit = "explicit"
	ViaTriage   = "triage"
	ViaTicket   = "ticket"
	ViaBranch   = "branch"
	ViaPR       = "pr"
)

var segmentVias = map[string]bool{
	ViaExplicit: true,
	ViaTriage:   true,
	ViaTicket:   true,
	ViaBranch:   true,
	ViaPR:       true,
}

// KnownVia reports whether v is a registered segment.started provenance value.
func KnownVia(v string) bool { return segmentVias[v] }

// SegmentStartedData is the data of segment.started.
type SegmentStartedData struct {
	Harness string `json:"harness"`
	Session string `json:"session"`
	// Retroactive makes the segment adopt the thread's unattached usage.
	Retroactive bool `json:"retroactive,omitempty"`
	// Via records how the segment was attributed: explicit, triage, ticket,
	// branch or pr; omitted when unknown (legacy v0.1 events).
	Via string `json:"via,omitempty"`
	// At is an optional effective start timestamp (RFC 3339 UTC, <= event HLC
	// wall time) for backdated turn-level splits and historical branch backfill.
	At *time.Time `json:"at,omitempty"`
}

// SegmentDetachedData is the data of segment.detached: ends the thread's
// current segment and marks the thread detached (acknowledged ad-hoc).
type SegmentDetachedData struct {
	Harness string `json:"harness"`
	Session string `json:"session"`
	// At is an optional effective detach timestamp (RFC 3339 UTC, <= event HLC
	// wall time) for backdated turn-level splits to ad-hoc.
	At *time.Time `json:"at,omitempty"`
}

// SegmentReassignedData is the data of segment.reassigned: reassigns an
// existing segment (by its segment.started event id) to task To, or to ""
// for untasked / acknowledged ad-hoc, preserving reported usage and cost.
type SegmentReassignedData struct {
	Segment string `json:"segment"`
	To      string `json:"to,omitempty"`
}

// UsageReportedData is the data of usage.reported: cumulative totals for
// one (harness, session, segment, model).
type UsageReportedData struct {
	Harness string `json:"harness"`
	Session string `json:"session"`
	// Segment is the id of the segment.started event, "" while unattached.
	Segment string `json:"segment"`
	Model   string `json:"model"`
	// Input counts input tokens neither read from nor written to the cache.
	Input int64 `json:"input"`
	// Output counts output tokens, reasoning included.
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	// CacheWrite1h is the part of CacheWrite written with a 1 hour TTL.
	CacheWrite1h int64 `json:"cache_write_1h,omitempty"`
	// RuntimeMs is active agent time for this segment and model.
	RuntimeMs int64 `json:"runtime_ms"`
	// CostUSD is set only when the harness reports a cost.
	CostUSD *float64 `json:"cost_usd,omitempty"`
}

// SummaryWrittenData is the data of summary.written.
type SummaryWrittenData struct {
	Harness string `json:"harness"`
	Session string `json:"session"`
	Text    string `json:"text"`
	Source  string `json:"source,omitempty"`
}

func (TaskCreatedData) EventType() Type       { return TaskCreated }
func (TaskRenamedData) EventType() Type       { return TaskRenamed }
func (TaskClosedData) EventType() Type        { return TaskClosed }
func (TaskReopenedData) EventType() Type      { return TaskReopened }
func (TicketLinkedData) EventType() Type      { return TicketLinked }
func (TicketUnlinkedData) EventType() Type    { return TicketUnlinked }
func (TicketRefreshedData) EventType() Type   { return TicketRefreshed }
func (PRLinkedData) EventType() Type          { return PRLinked }
func (PRUnlinkedData) EventType() Type        { return PRUnlinked }
func (PRRefreshedData) EventType() Type       { return PRRefreshed }
func (CommitLinkedData) EventType() Type      { return CommitLinked }
func (CommitUnlinkedData) EventType() Type    { return CommitUnlinked }
func (ThreadSeenData) EventType() Type        { return ThreadSeen }
func (ThreadDismissedData) EventType() Type   { return ThreadDismissed }
func (ThreadRestoredData) EventType() Type    { return ThreadRestored }
func (SegmentStartedData) EventType() Type    { return SegmentStarted }
func (SegmentDetachedData) EventType() Type   { return SegmentDetached }
func (SegmentReassignedData) EventType() Type { return SegmentReassigned }
func (UsageReportedData) EventType() Type     { return UsageReported }
func (SummaryWrittenData) EventType() Type    { return SummaryWritten }

func (p TaskCreatedData) check() []error    { return required("title", p.Title) }
func (p TaskRenamedData) check() []error    { return required("title", p.Title) }
func (TaskClosedData) check() []error       { return nil }
func (TaskReopenedData) check() []error     { return nil }
func (p TicketUnlinkedData) check() []error { return link(p.Link) }
func (p PRUnlinkedData) check() []error     { return link(p.Link) }
func (p CommitUnlinkedData) check() []error { return link(p.Link) }
func (p ThreadDismissedData) check() []error {
	return thread(p.Harness, p.Session)
}
func (p ThreadRestoredData) check() []error { return thread(p.Harness, p.Session) }
func (p SegmentStartedData) check() []error {
	errs := thread(p.Harness, p.Session)
	if p.Via != "" && !segmentVias[p.Via] {
		errs = append(errs, fmt.Errorf("unknown via %q", p.Via))
	}
	errs = append(errs, checkAt(p.At)...)
	return errs
}
func (p SegmentDetachedData) check() []error {
	return join(thread(p.Harness, p.Session), checkAt(p.At))
}

func (p SegmentStartedData) effectiveAt() *time.Time  { return p.At }
func (p SegmentDetachedData) effectiveAt() *time.Time { return p.At }

func checkAt(at *time.Time) []error {
	if at == nil {
		return nil
	}
	if at.IsZero() {
		return []error{errors.New("at is zero")}
	}
	if at.Location() != time.UTC {
		return []error{fmt.Errorf("at %s is not UTC", at.Format(time.RFC3339))}
	}
	return nil
}
func (p SegmentReassignedData) check() []error {
	var errs []error
	if _, err := ulid.ParseStrict(p.Segment); err != nil {
		errs = append(errs, fmt.Errorf("segment %q: %w", p.Segment, err))
	}
	if p.To != "" {
		if _, err := ulid.ParseStrict(p.To); err != nil {
			errs = append(errs, fmt.Errorf("to %q: %w", p.To, err))
		}
	}
	return errs
}

// A ticket.linked provider may be "": a bare key with no configured prefix
// mapping, provider unspecified.
func (p TicketLinkedData) check() []error {
	errs := required("key", p.Key)
	if p.Provider != strings.TrimSpace(p.Provider) {
		errs = append(errs, fmt.Errorf("provider %q has surrounding space", p.Provider))
	}
	return errs
}

func (p TicketRefreshedData) check() []error {
	return join(required("provider", p.Provider), required("key", p.Key))
}

func (p PRLinkedData) check() []error {
	return join(required("provider", p.Provider), repo(p.Repo), prNumber(p.Number))
}

func (p PRRefreshedData) check() []error {
	errs := join(required("provider", p.Provider), repo(p.Repo), prNumber(p.Number))
	switch p.State {
	case PROpen, PRMerged, PRClosed:
	case "":
		errs = append(errs, errors.New("missing state"))
	default:
		errs = append(errs, fmt.Errorf("state %q is not open, merged or closed", p.State))
	}
	if p.Draft && p.State != PROpen {
		errs = append(errs, fmt.Errorf("a %s pull request cannot be a draft", p.State))
	}
	return errs
}

var shaPattern = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

func (p CommitLinkedData) check() []error {
	errs := repo(p.Repo)
	if !shaPattern.MatchString(p.SHA) {
		errs = append(errs, fmt.Errorf("sha %q is not a full lowercase hex commit id", p.SHA))
	}
	return errs
}

func (p ThreadSeenData) check() []error {
	errs := join(thread(p.Harness, p.Session), absPath("cwd", p.Cwd, true),
		absPath("path", p.Path, false), absPath("worktree", p.Worktree, false))
	if p.StartedAt.IsZero() {
		errs = append(errs, errors.New("missing started_at"))
	} else if p.StartedAt.Location() != time.UTC {
		errs = append(errs, fmt.Errorf("started_at %s is not UTC", p.StartedAt.Format(time.RFC3339)))
	}
	if p.Repo != "" {
		errs = append(errs, repo(p.Repo)...)
	}
	return errs
}

func (p UsageReportedData) check() []error {
	errs := join(thread(p.Harness, p.Session), required("model", p.Model))
	if p.Segment != "" {
		if _, err := ulid.ParseStrict(p.Segment); err != nil {
			errs = append(errs, fmt.Errorf("segment %q: %w", p.Segment, err))
		}
	}
	for _, n := range []struct {
		name string
		v    int64
	}{
		{"input", p.Input}, {"output", p.Output}, {"cache_read", p.CacheRead},
		{"cache_write", p.CacheWrite}, {"cache_write_1h", p.CacheWrite1h}, {"runtime_ms", p.RuntimeMs},
	} {
		if n.v < 0 {
			errs = append(errs, fmt.Errorf("%s is negative", n.name))
		}
	}
	if p.CacheWrite1h > p.CacheWrite {
		errs = append(errs, fmt.Errorf("cache_write_1h %d exceeds cache_write %d", p.CacheWrite1h, p.CacheWrite))
	}
	if p.CostUSD != nil && *p.CostUSD < 0 {
		errs = append(errs, errors.New("cost_usd is negative"))
	}
	return errs
}

func (p SummaryWrittenData) check() []error {
	return join(thread(p.Harness, p.Session), required("text", p.Text))
}

// typeSpec says how ValidateWrite checks one type.
type typeSpec struct {
	needsTask bool
	payload   func() Payload
}

var specs = map[Type]typeSpec{
	TaskCreated:       {true, func() Payload { return &TaskCreatedData{} }},
	TaskRenamed:       {true, func() Payload { return &TaskRenamedData{} }},
	TaskClosed:        {true, nil},
	TaskReopened:      {true, nil},
	TicketLinked:      {true, func() Payload { return &TicketLinkedData{} }},
	TicketUnlinked:    {true, func() Payload { return &TicketUnlinkedData{} }},
	TicketRefreshed:   {true, func() Payload { return &TicketRefreshedData{} }},
	PRLinked:          {true, func() Payload { return &PRLinkedData{} }},
	PRUnlinked:        {true, func() Payload { return &PRUnlinkedData{} }},
	PRRefreshed:       {true, func() Payload { return &PRRefreshedData{} }},
	CommitLinked:      {true, func() Payload { return &CommitLinkedData{} }},
	CommitUnlinked:    {true, func() Payload { return &CommitUnlinkedData{} }},
	ThreadSeen:        {false, func() Payload { return &ThreadSeenData{} }},
	ThreadDismissed:   {false, func() Payload { return &ThreadDismissedData{} }},
	ThreadRestored:    {false, func() Payload { return &ThreadRestoredData{} }},
	SegmentStarted:    {true, func() Payload { return &SegmentStartedData{} }},
	SegmentDetached:   {false, func() Payload { return &SegmentDetachedData{} }},
	SegmentReassigned: {false, func() Payload { return &SegmentReassignedData{} }},
	UsageReported:     {false, func() Payload { return &UsageReportedData{} }},
	SummaryWritten:    {false, func() Payload { return &SummaryWrittenData{} }},
}

// typeOrder is the order of the types in the spec.
var typeOrder = []Type{
	TaskCreated, TaskRenamed, TaskClosed, TaskReopened,
	TicketLinked, TicketUnlinked, TicketRefreshed,
	PRLinked, PRUnlinked, PRRefreshed,
	CommitLinked, CommitUnlinked,
	ThreadSeen, ThreadDismissed, ThreadRestored,
	SegmentStarted, SegmentDetached, SegmentReassigned,
	UsageReported, SummaryWritten,
}

// validate checks the task and the payload of e against its type.
func (s typeSpec) validate(e Event) []error {
	var errs []error
	switch {
	case s.needsTask:
		if _, err := ulid.ParseStrict(e.Task); err != nil {
			errs = append(errs, fmt.Errorf("task %q: %w", e.Task, err))
		}
	case e.Task != "":
		errs = append(errs, fmt.Errorf("%s takes no task", e.Type))
	}
	if s.payload == nil {
		if len(e.Data) > 0 && !bytes.Equal(bytes.TrimSpace(e.Data), []byte("{}")) {
			errs = append(errs, fmt.Errorf("%s takes no data", e.Type))
		}
		return errs
	}
	if len(e.Data) == 0 {
		return append(errs, fmt.Errorf("%s needs data", e.Type))
	}
	p := s.payload()
	dec := json.NewDecoder(bytes.NewReader(e.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(p); err != nil {
		return append(errs, fmt.Errorf("%s data: %w", e.Type, err))
	}
	for _, err := range p.check() {
		errs = append(errs, fmt.Errorf("%s data: %w", e.Type, err))
	}
	if ea, ok := p.(interface{ effectiveAt() *time.Time }); ok {
		if at := ea.effectiveAt(); at != nil && !at.IsZero() && at.Location() == time.UTC {
			if ts, err := hlc.Parse(e.HLC); err == nil && at.UnixMilli() > ts.WallMs {
				errs = append(errs, fmt.Errorf("%s data: at %s is after event hlc wall time %s",
					e.Type, at.Format(time.RFC3339Nano), time.UnixMilli(ts.WallMs).UTC().Format(time.RFC3339Nano)))
			}
		}
	}
	return errs
}

func join(groups ...[]error) []error {
	var errs []error
	for _, g := range groups {
		errs = append(errs, g...)
	}
	return errs
}

func required(name, v string) []error {
	if strings.TrimSpace(v) == "" {
		return []error{fmt.Errorf("missing %s", name)}
	}
	return nil
}

func link(id string) []error {
	if _, err := ulid.ParseStrict(id); err != nil {
		return []error{fmt.Errorf("link %q: %w", id, err)}
	}
	return nil
}

func thread(harness, session string) []error {
	errs := required("session", session)
	if !harnesses[harness] {
		errs = append(errs, fmt.Errorf("unknown harness %q", harness))
	}
	return errs
}

func prNumber(n int) []error {
	if n <= 0 {
		return []error{fmt.Errorf("number %d is not positive", n)}
	}
	return nil
}

func absPath(name, p string, needed bool) []error {
	switch {
	case p == "" && needed:
		return []error{fmt.Errorf("missing %s", name)}
	case p != "" && !filepath.IsAbs(p):
		return []error{fmt.Errorf("%s %q is not absolute", name, p)}
	}
	return nil
}

var localRepoPattern = regexp.MustCompile(`^local:[0-9a-f]{12}/[^/]+$`)

// ValidRepo reports whether s is a canonical repo: "host/owner/repo" (nested
// groups keep their full path) or "local:<root-sha-12>/<basename>".
func ValidRepo(s string) bool {
	if strings.HasPrefix(s, "local:") {
		return localRepoPattern.MatchString(s)
	}
	parts := strings.Split(s, "/")
	if len(parts) < 3 || strings.ContainsAny(s, ": \t\n") {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
	}
	return true
}

func repo(s string) []error {
	if !ValidRepo(s) {
		return []error{fmt.Errorf("repo %q is not host/owner/repo or local:<root-sha-12>/<basename>", s)}
	}
	return nil
}
