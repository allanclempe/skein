package index

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/allanclempe/skein/internal/event"
)

func search(t *testing.T, ix *Index, text string) []SearchHit {
	t.Helper()
	hits, err := ix.Search(context.Background(), text, 0)
	if err != nil {
		t.Fatalf("Search(%q): %v", text, err)
	}
	return hits
}

// hitIDs names each hit: its task, or harness/session for a thread.
func hitIDs(hits []SearchHit) []string {
	var out []string
	for _, h := range hits {
		if h.Task != "" {
			out = append(out, h.Task)
		} else {
			out = append(out, h.Harness+"/"+h.Session)
		}
	}
	return out
}

func wantHits(t *testing.T, ix *Index, text string, want ...string) {
	t.Helper()
	if got := hitIDs(search(t, ix, text)); !slices.Equal(got, want) {
		t.Errorf("Search(%q) = %v, want %v", text, got, want)
	}
}

const taskD = "01JDW8H2C5E9QK7M3T1V6R4XND"

// searchCorpus: task A is about invoice exports, with ticket BLA-733 and a
// thread whose summary mentions the timezone; B mentions timezone in its
// title, C in a linked ticket's title and D in a thread summary only.
func searchCorpus(t *testing.T) []event.Event {
	c := &corpus{t: t}
	c.add(laptop, 100, event.TaskCreated, taskA, event.TaskCreatedData{Title: "Invoice export"})
	c.add(laptop, 110, event.TicketLinked, taskA, event.TicketLinkedData{Provider: "linear", Key: "BLA-733"})
	c.add(desktop, 120, event.TicketRefreshed, taskA, event.TicketRefreshedData{Provider: "linear", Key: "BLA-733", Title: "CSV columns shift", Status: "todo"})
	c.add(laptop, 130, event.SegmentStarted, taskA, event.SegmentStartedData{Harness: "claude", Session: "s1"})
	c.add(laptop, 140, event.SummaryWritten, "", event.SummaryWrittenData{Harness: "claude", Session: "s1", Text: "Fixed the timezone offset in the export of invoices."})

	c.add(phone, 200, event.TaskCreated, taskB, event.TaskCreatedData{Title: "Timezone handling for reports"})
	c.add(phone, 210, event.TaskCreated, taskC, event.TaskCreatedData{Title: "Billing cleanup"})
	c.add(phone, 220, event.TicketLinked, taskC, event.TicketLinkedData{Provider: "jira", Key: "OPS-12"})
	c.add(phone, 230, event.TicketRefreshed, taskC, event.TicketRefreshedData{Provider: "jira", Key: "OPS-12", Title: "Timezone drift"})
	c.add(desktop, 240, event.TaskCreated, taskD, event.TaskCreatedData{Title: "Dashboards"})
	c.add(desktop, 250, event.SegmentStarted, taskD, event.SegmentStartedData{Harness: "codex", Session: "s2"})
	c.add(desktop, 260, event.SummaryWritten, "", event.SummaryWrittenData{Harness: "codex", Session: "s2", Text: "Charts now respect the user's timezone."})

	// An unattached thread: a summary, no segment.
	c.add(laptop, 300, event.SummaryWritten, "", event.SummaryWrittenData{Harness: "claude", Session: "s9", Text: "Explored the café menu parser."})
	return c.events
}

func TestSearchAcrossFields(t *testing.T) {
	ix := openTemp(t)
	applyEvents(t, ix, searchCorpus(t))

	// One query matching across title, ticket and summary.
	wantHits(t, ix, "invoice export timezone", taskA)
	wantHits(t, ix, "invoice csv", taskA)
	wantHits(t, ix, "BLA-733", taskA)
	wantHits(t, ix, "bla-733 offset", taskA)
	wantHits(t, ix, "OPS-12", taskC)
	wantHits(t, ix, "BLA-734")
	wantHits(t, ix, "invoic*", taskA)
	// Diacritics are folded, both ways.
	wantHits(t, ix, "cafe", "claude/s9")
	wantHits(t, ix, "Café", "claude/s9")

	// Title hits rank above ticket hits, ticket hits above summary hits;
	// between summaries, the shorter document (D's) ranks first.
	wantHits(t, ix, "timezone", taskB, taskC, taskD, taskA)

	hits, err := ix.Search(context.Background(), "timezone", 2)
	if err != nil || len(hits) != 2 {
		t.Errorf("Search with limit 2 = %v, %v", hits, err)
	}
}

func TestSearchSanitizesInput(t *testing.T) {
	ix := openTemp(t)
	applyEvents(t, ix, searchCorpus(t))
	for _, text := range []string{
		"", "   ", `"`, `""`, `"invoice`, `invoice"`, `"invoice export"`, "*", "**", "*invoice", "invoice*", "in*voice",
		":", "title:", "title:invoice", "summaries:timezone", "-", "--", "-invoice", "invoice -export", "BLA-733",
		"AND", "OR", "NOT", "invoice AND", "OR invoice", "NOT export", "NEAR(invoice export)", "NEAR/2",
		"(", ")", "(invoice", "{title}", "{title summaries}: x", "^invoice", "+", "a+b", "invoice^", "'", "it's",
		"\\", "%", "_", ";", "DROP TABLE tasks;", "\x00", "🙂", "invoice\texport\nBLA",
	} {
		if _, err := ix.Search(context.Background(), text, 5); err != nil {
			t.Errorf("Search(%q): %v", text, err)
		}
	}
	// Operators are words to match, not syntax.
	wantHits(t, ix, `invoice -export`, taskA)
	wantHits(t, ix, `title:invoice`)
	wantHits(t, ix, `"invoice export"`, taskA)
}

func TestMatchExpr(t *testing.T) {
	for in, want := range map[string]string{
		"BLA-733":           `"BLA 733"`,
		`say "hi" there`:    `"say" "hi" "there"`,
		"invoic* export":    `"invoic"* "export"`,
		"title:x NEAR(a b)": `"title x" "NEAR a" "b"`,
		"* : - \"":          ``,
		"Café":              `"Café"`,
	} {
		if got := matchExpr(in); got != want {
			t.Errorf("matchExpr(%q) = %s, want %s", in, got, want)
		}
	}
}

// searchState renders the hits, scores included, of a fixed set of queries.
func searchState(t *testing.T, ix *Index) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{"timezone", "invoice export", "BLA-733", "second", "final new", "orphan", "cafe", "OPS-12"} {
		fmt.Fprintf(&b, "%s: %v\n", q, search(t, ix, q))
	}
	return b.String()
}

func TestSearchIsOrderIndependent(t *testing.T) {
	events := append(multiDeviceCorpus(t), searchCorpus(t)...)
	ref := openTemp(t)
	applyEvents(t, ref, events)
	want := searchState(t, ref)

	rng := rand.New(rand.NewPCG(20, 5))
	for i := range 16 {
		perm := slices.Clone(events)
		rng.Shuffle(len(perm), func(a, b int) { perm[a], perm[b] = perm[b], perm[a] })
		ix := openTemp(t)
		for len(perm) > 0 {
			n := 1 + rng.IntN(min(len(perm), 8))
			applyEvents(t, ix, perm[:n])
			perm = perm[n:]
		}
		if got := searchState(t, ix); got != want {
			t.Fatalf("permutation %d searches differently:\n%s\nwant:\n%s", i, got, want)
		}
	}
}

func TestSearchCorpusState(t *testing.T) {
	ix := openTemp(t)
	applyEvents(t, ix, multiDeviceCorpus(t))
	// Thread s1 has segments on A and B, so its summary is in both; B's
	// title also matches.
	wantHits(t, ix, "second", taskB, taskA)
	wantHits(t, ix, "first")
	wantHits(t, ix, "final new", taskA)
	wantHits(t, ix, "old")
	wantHits(t, ix, "BLA-1")
	wantHits(t, ix, "BLA-2", taskA)
	wantHits(t, ix, "OPS-12", taskB)
	wantHits(t, ix, "orphan", taskC)
}

func TestSearchFollowsSync(t *testing.T) {
	isolateGit(t)
	me, home := newDevice(t, laptop)
	other, otherHome := newDevice(t, phone)
	ix := openTemp(t)

	link := appendEvents(t, me, taskA,
		event.TaskCreatedData{Title: "Invoice export"},
		event.TicketLinkedData{Provider: "linear", Key: "BLA-733"},
		event.SegmentStartedData{Harness: "claude", Session: "s1"},
	)[1]
	appendEvents(t, me, taskB, event.TaskCreatedData{Title: "Reports"})
	appendEvents(t, me, "", event.SummaryWrittenData{Harness: "claude", Session: "s1", Text: "timezone offset fixed"})
	appendEvents(t, me, "", event.SummaryWrittenData{Harness: "codex", Session: "s2", Text: "spike on caching"})
	sync(t, ix, me)
	wantHits(t, ix, "invoice timezone", taskA)
	wantHits(t, ix, "BLA-733", taskA)
	wantHits(t, ix, "caching", "codex/s2")

	// A rename, a ticket title from another device, an unlink, a new
	// summary, and the unattached thread attached to task B.
	appendEvents(t, me, taskA, event.TaskRenamedData{Title: "Billing export"})
	appendEvents(t, other, taskA, event.TicketRefreshedData{Provider: "linear", Key: "BLA-733", Title: "CSV columns shift"})
	fetch(t, home, otherHome, phone)
	sync(t, ix, me)
	wantHits(t, ix, "invoice")
	wantHits(t, ix, "billing", taskA)
	wantHits(t, ix, "csv columns", taskA)

	appendEvents(t, me, taskA, event.TicketUnlinkedData{Link: link.ID})
	appendEvents(t, me, "", event.SummaryWrittenData{Harness: "claude", Session: "s1", Text: "daylight saving handled"})
	appendEvents(t, me, taskB, event.SegmentStartedData{Harness: "codex", Session: "s2", Retroactive: true})
	sync(t, ix, me)
	wantHits(t, ix, "BLA-733")
	wantHits(t, ix, "csv")
	wantHits(t, ix, "timezone")
	wantHits(t, ix, "daylight", taskA)
	wantHits(t, ix, "caching", taskB)

	if got := dump(t, ix); got != rebuilt(t, me) {
		t.Errorf("incremental index differs from a rebuild:\n%s\nrebuild:\n%s", got, rebuilt(t, me))
	}
}
