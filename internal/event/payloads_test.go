package event

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/allanclempe/skein/internal/hlc"
)

const testLink = "01JDXQ5V9K2M8T3R7N4P6W1ZBC"

var (
	testCwd     = filepath.Join(os.TempDir(), "work", "skein")
	testStarted = time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	testCost    = 0.4213
)

// samples holds one valid payload per v0.1 type, with optional fields set.
func samples() []Payload {
	return []Payload{
		TaskCreatedData{Title: "Export invoices"},
		TaskRenamedData{Title: "Export invoices as CSV"},
		TaskClosedData{},
		TaskReopenedData{},
		TicketLinkedData{Provider: "linear", Key: "BLA-733", URL: "https://linear.app/acme/issue/BLA-733"},
		TicketUnlinkedData{Link: testLink},
		TicketRefreshedData{Provider: "linear", Key: "BLA-733", Title: "Export invoices", Status: "In Progress"},
		PRLinkedData{Provider: "github", Repo: "github.com/acme/portal", Number: 88, URL: "https://github.com/acme/portal/pull/88"},
		PRUnlinkedData{Link: testLink},
		PRRefreshedData{Provider: "github", Repo: "github.com/acme/portal", Number: 88, State: "merged"},
		PRRefreshedData{Provider: "github", Repo: "github.com/acme/portal", Number: 89, State: "open", Draft: true, Title: "Export", Head: "feat/export"},
		CommitLinkedData{Repo: "local:0123456789ab/portal", SHA: "62d39d9a0c1b2e3f4a5b6c7d8e9f0a1b2c3d4e5f"},
		CommitUnlinkedData{Link: testLink},
		ThreadSeenData{
			Harness: HarnessClaude, Session: "4f1c", Cwd: testCwd, StartedAt: testStarted,
			Branch: "bla-733-export", Path: filepath.Join(testCwd, "t.jsonl"),
			Repo: "github.com/acme/portal", Worktree: testCwd,
		},
		ThreadDismissedData{Harness: HarnessCodex, Session: "4f1c"},
		ThreadRestoredData{Harness: HarnessCodex, Session: "4f1c"},
		SegmentStartedData{Harness: HarnessClaude, Session: "4f1c", Retroactive: true, Via: ViaTriage},
		SegmentStartedData{Harness: HarnessClaude, Session: "4f1c", Via: ViaExplicit, At: &testStarted},
		SegmentDetachedData{Harness: HarnessClaude, Session: "4f1c"},
		SegmentDetachedData{Harness: HarnessClaude, Session: "4f1c", At: &testStarted},
		SegmentReassignedData{Segment: testLink, To: testTask},
		SegmentReassignedData{Segment: testLink},
		UsageReportedData{
			Harness: HarnessClaude, Session: "4f1c", Segment: testLink, Model: "claude-opus-5-5",
			Input: 1200, Output: 3400, CacheRead: 50000, CacheWrite: 8000, CacheWrite1h: 2000,
			RuntimeMs: 93000, CostUSD: &testCost,
		},
		SummaryWrittenData{Harness: HarnessClaude, Session: "4f1c", Text: "Added CSV export.", Source: "stop-hook"},
	}
}

func taskFor(typ Type) string {
	if specs[typ].needsTask {
		return testTask
	}
	return ""
}

func TestSamplesCoverEveryType(t *testing.T) {
	seen := map[Type]bool{}
	for _, p := range samples() {
		seen[p.EventType()] = true
	}
	for _, typ := range Types() {
		if !seen[typ] {
			t.Errorf("no sample payload for %s", typ)
		}
	}
}

func TestPayloadsRoundTrip(t *testing.T) {
	for _, p := range samples() {
		typ := p.EventType()
		t.Run(string(typ), func(t *testing.T) {
			var data any = p
			if specs[typ].payload == nil {
				data = nil
			}
			e, err := New(hlc.New("laptop"), typ, taskFor(typ), data)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			raw, err := json.Marshal(e)
			if err != nil {
				t.Fatal(err)
			}
			back, err := ValidateRead(raw)
			if err != nil {
				t.Fatalf("ValidateRead: %v", err)
			}
			got, err := decodeAs(p, back)
			if err != nil {
				t.Fatalf("DecodeData: %v", err)
			}
			if !reflect.DeepEqual(got, p) {
				t.Fatalf("round trip:\n got %#v\nwant %#v", got, p)
			}
		})
	}
}

// decodeAs calls DecodeData with the concrete type of p.
func decodeAs(p Payload, e Event) (Payload, error) {
	switch p.(type) {
	case TaskCreatedData:
		return DecodeData[TaskCreatedData](e)
	case TaskRenamedData:
		return DecodeData[TaskRenamedData](e)
	case TaskClosedData:
		return DecodeData[TaskClosedData](e)
	case TaskReopenedData:
		return DecodeData[TaskReopenedData](e)
	case TicketLinkedData:
		return DecodeData[TicketLinkedData](e)
	case TicketUnlinkedData:
		return DecodeData[TicketUnlinkedData](e)
	case TicketRefreshedData:
		return DecodeData[TicketRefreshedData](e)
	case PRLinkedData:
		return DecodeData[PRLinkedData](e)
	case PRUnlinkedData:
		return DecodeData[PRUnlinkedData](e)
	case PRRefreshedData:
		return DecodeData[PRRefreshedData](e)
	case CommitLinkedData:
		return DecodeData[CommitLinkedData](e)
	case CommitUnlinkedData:
		return DecodeData[CommitUnlinkedData](e)
	case ThreadSeenData:
		return DecodeData[ThreadSeenData](e)
	case ThreadDismissedData:
		return DecodeData[ThreadDismissedData](e)
	case ThreadRestoredData:
		return DecodeData[ThreadRestoredData](e)
	case SegmentStartedData:
		return DecodeData[SegmentStartedData](e)
	case SegmentDetachedData:
		return DecodeData[SegmentDetachedData](e)
	case SegmentReassignedData:
		return DecodeData[SegmentReassignedData](e)
	case UsageReportedData:
		return DecodeData[UsageReportedData](e)
	case SummaryWrittenData:
		return DecodeData[SummaryWrittenData](e)
	}
	panic("decodeAs: no case for " + p.EventType())
}

func TestOptionalFieldsAreOmitted(t *testing.T) {
	cases := map[Payload][]string{
		UsageReportedData{Harness: HarnessCodex, Session: "s", Model: "gpt-5"}: {"cost_usd", "cache_write_1h"},
		SegmentStartedData{Harness: HarnessCodex, Session: "s"}:                {"retroactive", "via"},
		SegmentReassignedData{Segment: testLink}:                               {"to"},
		SummaryWrittenData{Harness: HarnessCodex, Session: "s", Text: "x"}:     {"source"},
		ThreadSeenData{Harness: HarnessCodex, Session: "s", Cwd: testCwd, StartedAt: testStarted}: {
			"branch", "path", "repo", "worktree",
		},
	}
	for p, absent := range cases {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		for _, f := range absent {
			if _, ok := fields[f]; ok {
				t.Errorf("%s: %s not omitted: %s", p.EventType(), f, raw)
			}
		}
	}
	// Unattached usage keeps its empty segment explicitly.
	raw, _ := json.Marshal(UsageReportedData{Harness: HarnessCodex, Session: "s", Model: "gpt-5"})
	var fields map[string]any
	_ = json.Unmarshal(raw, &fields)
	if seg, ok := fields["segment"]; !ok || seg != "" {
		t.Errorf("segment = %v, %v; want \"\" present", seg, ok)
	}
}

func TestThreadSeenStartedAtIsRFC3339UTC(t *testing.T) {
	raw, err := json.Marshal(ThreadSeenData{Harness: HarnessClaude, Session: "s", Cwd: testCwd, StartedAt: testStarted})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	_ = json.Unmarshal(raw, &fields)
	if fields["started_at"] != "2026-12-01T09:30:00Z" {
		t.Fatalf("started_at = %v", fields["started_at"])
	}
}

func TestDecodeDataRejectsOtherTypes(t *testing.T) {
	e, err := New(hlc.New("laptop"), TaskCreated, testTask, TaskCreatedData{Title: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeData[TaskRenamedData](e); err == nil {
		t.Fatal("decoding task.created as task.renamed: want error")
	}
}

func TestInvalidPayloadsAreRejectedOnWrite(t *testing.T) {
	plus2 := time.FixedZone("+02", 2*60*60)
	negative := -1.0
	zeroTime := time.Time{}
	nonUTC := testStarted.In(plus2)
	future := time.Now().UTC().Add(time.Hour)
	cases := map[string]Payload{
		"ticket without key":       TicketLinkedData{Provider: "linear"},
		"ticket blank provider":    TicketLinkedData{Provider: " ", Key: "BLA-1"},
		"unlink without link":      TicketUnlinkedData{},
		"pr unlink bad link":       PRUnlinkedData{Link: "nope"},
		"commit unlink bad link":   CommitUnlinkedData{Link: "x"},
		"pr without number":        PRLinkedData{Provider: "github", Repo: "github.com/acme/portal"},
		"pr with bad repo":         PRLinkedData{Provider: "github", Repo: "acme/portal", Number: 1},
		"pr refresh without state": PRRefreshedData{Provider: "github", Repo: "github.com/acme/portal", Number: 1},
		"pr refresh unknown state": PRRefreshedData{Provider: "github", Repo: "github.com/acme/portal", Number: 1, State: "OPEN"},
		"pr refresh merged draft":  PRRefreshedData{Provider: "github", Repo: "github.com/acme/portal", Number: 1, State: "merged", Draft: true},
		"short sha":                CommitLinkedData{Repo: "github.com/acme/portal", SHA: "62d39d9"},
		"unknown harness":          ThreadDismissedData{Harness: "cursor", Session: "s"},
		"restore without session":  ThreadRestoredData{Harness: HarnessClaude},
		"segment unknown harness":  SegmentStartedData{Harness: "Claude", Session: "s"},
		"segment unknown via":      SegmentStartedData{Harness: HarnessClaude, Session: "s", Via: "magic"},
		"detach unknown harness":   SegmentDetachedData{Harness: "cursor", Session: "s"},
		"detach missing session":   SegmentDetachedData{Harness: HarnessClaude},
		"segment zero at":          SegmentStartedData{Harness: HarnessClaude, Session: "s", At: &zeroTime},
		"segment non-UTC at":       SegmentStartedData{Harness: HarnessClaude, Session: "s", At: &nonUTC},
		"segment future at":        SegmentStartedData{Harness: HarnessClaude, Session: "s", At: &future},
		"detach zero at":           SegmentDetachedData{Harness: HarnessClaude, Session: "s", At: &zeroTime},
		"detach non-UTC at":        SegmentDetachedData{Harness: HarnessClaude, Session: "s", At: &nonUTC},
		"detach future at":         SegmentDetachedData{Harness: HarnessClaude, Session: "s", At: &future},
		"reassign bad segment":     SegmentReassignedData{Segment: "nope", To: testTask},
		"reassign bad target":      SegmentReassignedData{Segment: testLink, To: "not-a-ulid"},
		"seen relative cwd":        ThreadSeenData{Harness: HarnessClaude, Session: "s", Cwd: "work", StartedAt: testStarted},
		"seen without started_at":  ThreadSeenData{Harness: HarnessClaude, Session: "s", Cwd: testCwd},
		"seen non-UTC started_at":  ThreadSeenData{Harness: HarnessClaude, Session: "s", Cwd: testCwd, StartedAt: testStarted.In(plus2)},
		"seen bad repo":            ThreadSeenData{Harness: HarnessClaude, Session: "s", Cwd: testCwd, StartedAt: testStarted, Repo: "portal"},
		"usage without model":      UsageReportedData{Harness: HarnessClaude, Session: "s"},
		"usage bad segment":        UsageReportedData{Harness: HarnessClaude, Session: "s", Model: "m", Segment: "seg"},
		"usage negative tokens":    UsageReportedData{Harness: HarnessClaude, Session: "s", Model: "m", Input: -1},
		"usage 1h over total":      UsageReportedData{Harness: HarnessClaude, Session: "s", Model: "m", CacheWrite: 1, CacheWrite1h: 2},
		"usage negative cost":      UsageReportedData{Harness: HarnessClaude, Session: "s", Model: "m", CostUSD: &negative},
		"summary without text":     SummaryWrittenData{Harness: HarnessClaude, Session: "s"},
	}
	for name, p := range cases {
		if _, err := New(hlc.New("laptop"), p.EventType(), taskFor(p.EventType()), p); err == nil {
			t.Errorf("%s: New succeeded, want error", name)
		}
	}
}

func TestTicketWithoutProviderIsValid(t *testing.T) {
	p := TicketLinkedData{Key: "BLA-733"}
	if _, err := New(hlc.New("laptop"), TicketLinked, testTask, p); err != nil {
		t.Fatalf("ticket without provider: %v", err)
	}
}

func TestUnattachedUsageIsValid(t *testing.T) {
	p := UsageReportedData{Harness: HarnessCodex, Session: "s", Model: "gpt-5", Input: 10}
	if _, err := New(hlc.New("laptop"), UsageReported, "", p); err != nil {
		t.Fatalf("unattached usage: %v", err)
	}
}

func TestValidRepo(t *testing.T) {
	cases := map[string]bool{
		"github.com/allanclempe/skein":     true,
		"gitlab.com/group/sub/project":     true,
		"local:0123456789ab/portal":        true,
		"local:0123456789AB/portal":        false,
		"local:0123456789a/portal":         false,
		"local:0123456789ab/a/b":           false,
		"allanclempe/skein":                false,
		"github.com//skein":                false,
		"git@github.com:allanclempe/skein": false,
		"":                                 false,
	}
	for repo, want := range cases {
		if got := ValidRepo(repo); got != want {
			t.Errorf("ValidRepo(%q) = %v, want %v", repo, got, want)
		}
	}
}
