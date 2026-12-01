package task

import (
	"context"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/allanclempe/skein/internal/config"
	"github.com/allanclempe/skein/internal/event"
	"github.com/allanclempe/skein/internal/store"
)

var (
	sha1 = strings.Repeat("ab", 20)
	sha2 = strings.Repeat("cd", 20)
)

func sampleRefs() Refs {
	return Refs{
		Tickets: []TicketRef{
			{Provider: "linear", Key: "BLA-733", URL: "https://linear.app/acme/issue/BLA-733"},
			{Key: "OPS-1"},
		},
		PullRequests: []PRRef{{Provider: "github", Repo: "github.com/acme/app", Number: 88}},
		Commits:      []CommitRef{{Repo: "github.com/acme/app", SHA: sha1}, {Repo: "local:0123456789ab/app", SHA: sha2}},
	}
}

func TestLinkAndUnlink(t *testing.T) {
	s, _ := newService(t)
	ctx := context.Background()
	a, err := s.Create(ctx, "Export invoices")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.CreateLinked(ctx, "Timezone fix", Refs{Tickets: []TicketRef{{Provider: "linear", Key: "BLA-733"}}})
	if err != nil {
		t.Fatal(err)
	}

	res, err := s.Link(ctx, a.ShortID, sampleRefs())
	if err != nil {
		t.Fatal(err)
	}
	if res.ID != a.ID || len(res.Changed.Tickets) != 2 || len(res.Changed.PullRequests) != 1 || len(res.Changed.Commits) != 2 || !res.Unchanged.Empty() {
		t.Fatalf("Link = %+v", res)
	}
	d, err := s.Show(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Tickets) != 2 || d.Tickets[0].URL == "" || d.Tickets[1].Provider != "" || d.Tickets[1].Key != "OPS-1" ||
		len(d.PullRequests) != 1 || d.PullRequests[0].Number != 88 || len(d.Commits) != 2 || d.Commits[1].SHA != sha2 {
		t.Fatalf("Show after Link = %+v", d)
	}
	if keys, _ := s.Tickets(ctx, a.ID); !slices.Equal(keys, []string{"linear:BLA-733", "OPS-1"}) {
		t.Errorf("Tickets = %v", keys)
	}
	if got, _ := s.List(ctx, ListOptions{Ticket: "bla-733"}); len(got) != 2 {
		t.Errorf("List --ticket BLA-733 = %v", titles(got))
	}

	// Relinking is a no-op, whatever URL it carries; a duplicate within one
	// call is linked once.
	before := len(logTypes(t, s))
	again := sampleRefs()
	again.Tickets[0].URL = "https://linear.app/other"
	again.Tickets[1].Key = "ops-1"
	res, err = s.Link(ctx, a.ID, again)
	if err != nil || !res.Changed.Empty() || len(res.Unchanged.Commits) != 2 || len(res.Unchanged.Tickets) != 2 {
		t.Fatalf("relink = %+v, %v", res, err)
	}
	if n := len(logTypes(t, s)); n != before {
		t.Errorf("relink wrote %d events", n-before)
	}
	pr := PRRef{Provider: "github", Repo: "github.com/acme/app", Number: 9}
	res, err = s.Link(ctx, a.ID, Refs{PullRequests: []PRRef{pr, pr}})
	if err != nil || len(res.Changed.PullRequests) != 1 || len(res.Unchanged.PullRequests) != 1 {
		t.Fatalf("Link of a duplicate = %+v, %v", res, err)
	}

	// A bare key unlinks the key from any provider; other tasks keep it.
	res, err = s.Unlink(ctx, a.ID, Refs{
		Tickets:      []TicketRef{{Key: "bla-733"}, {Provider: "jira", Key: "OPS-1"}},
		PullRequests: []PRRef{pr},
		Commits:      []CommitRef{{Repo: "github.com/acme/app", SHA: sha1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Changed.Tickets, []TicketRef{{Provider: "linear", Key: "BLA-733"}}) ||
		!slices.Equal(res.Unchanged.Tickets, []TicketRef{{Provider: "jira", Key: "OPS-1"}}) ||
		len(res.Changed.PullRequests) != 1 || len(res.Changed.Commits) != 1 {
		t.Fatalf("Unlink = %+v", res)
	}
	d, _ = s.Show(ctx, a.ID)
	if len(d.Tickets) != 1 || d.Tickets[0].Key != "OPS-1" || len(d.PullRequests) != 1 || d.PullRequests[0].Number != 88 ||
		len(d.Commits) != 1 || d.Commits[0].SHA != sha2 {
		t.Errorf("Show after Unlink = %+v", d)
	}
	if keys, _ := s.Tickets(ctx, b.ID); !slices.Equal(keys, []string{"linear:BLA-733"}) {
		t.Errorf("other task's tickets after Unlink = %v", keys)
	}

	// Unlinking what is not linked writes nothing.
	before = len(logTypes(t, s))
	res, err = s.Unlink(ctx, a.ID, Refs{Commits: []CommitRef{{Repo: "github.com/acme/app", SHA: sha1}}})
	if err != nil || !res.Changed.Empty() || len(res.Unchanged.Commits) != 1 {
		t.Errorf("second Unlink = %+v, %v", res, err)
	}
	if n := len(logTypes(t, s)); n != before {
		t.Errorf("second Unlink wrote %d events", n-before)
	}

	// A removed link can be added again.
	if res, err := s.Link(ctx, a.ID, Refs{Commits: []CommitRef{{Repo: "github.com/acme/app", SHA: sha1}}}); err != nil || len(res.Changed.Commits) != 1 {
		t.Errorf("relink after Unlink = %+v, %v", res, err)
	}
	if _, err := s.Link(ctx, "zzzz", sampleRefs()); err == nil {
		t.Error("Link of an unknown task succeeded")
	}
}

// otherDevice sets up a second data directory for device, and returns its
// service and a func that publishes what it wrote into home's repository,
// as a fetch would.
func otherDevice(t *testing.T, home, device string) (*Service, func()) {
	t.Helper()
	other := t.TempDir()
	if _, err := store.InitRepo(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	if err := config.Save(other, &config.Config{Device: config.Device{ID: device}}); err != nil {
		t.Fatal(err)
	}
	return open(t, other), func() {
		t.Helper()
		out, err := exec.Command("git", "--git-dir", store.RepoPath(home), "fetch", "-q", store.RepoPath(other),
			"+"+store.DeviceRef(device)+":"+store.RemoteRef(device)).CombinedOutput()
		if err != nil {
			t.Fatalf("fetch %s: %v: %s", device, err, out)
		}
	}
}

func TestUnlinkCancelsConcurrentAdds(t *testing.T) {
	s, home := newService(t)
	ctx := context.Background()
	desk, publish := otherDevice(t, home, "desktop-1b2c")

	a, err := s.Create(ctx, "Export invoices")
	if err != nil {
		t.Fatal(err)
	}
	b, err := s.Create(ctx, "Timezone fix")
	if err != nil {
		t.Fatal(err)
	}
	ticket := TicketRef{Provider: "linear", Key: "BLA-733"}
	commit := CommitRef{Repo: "github.com/acme/app", SHA: sha1}
	both := Refs{Tickets: []TicketRef{ticket}, Commits: []CommitRef{commit}}

	// Both devices link the same refs to a, offline; b links them too.
	appendRaw(t, desk, a.ID,
		event.TicketLinkedData{Provider: ticket.Provider, Key: ticket.Key},
		event.CommitLinkedData{Repo: commit.Repo, SHA: commit.SHA})
	if _, err := s.Link(ctx, a.ID, both); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Link(ctx, b.ID, both); err != nil {
		t.Fatal(err)
	}
	publish()

	d, err := s.Show(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Tickets) != 2 || len(d.Commits) != 2 {
		t.Fatalf("after concurrent adds, a has %d tickets and %d commits, want 2 and 2", len(d.Tickets), len(d.Commits))
	}
	if keys, _ := s.Tickets(ctx, a.ID); !slices.Equal(keys, []string{"linear:BLA-733"}) {
		t.Errorf("Tickets lists a duplicate link more than once: %v", keys)
	}

	before, commits := len(logTypes(t, s)), batchCount(t, home, s)
	res, err := s.Unlink(ctx, a.ShortID, both)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Changed.Tickets, []TicketRef{ticket}) || !slices.Equal(res.Changed.Commits, []CommitRef{commit}) {
		t.Errorf("Unlink = %+v", res)
	}
	types := logTypes(t, s)[before:]
	if !slices.Equal(types, []string{
		"ticket.unlinked " + a.ID, "ticket.unlinked " + a.ID,
		"commit.unlinked " + a.ID, "commit.unlinked " + a.ID,
	}) {
		t.Errorf("Unlink wrote %v", types)
	}
	if n := batchCount(t, home, s); n != commits+1 {
		t.Errorf("Unlink wrote %d batches, want 1", n-commits)
	}
	if d, _ := s.Show(ctx, a.ID); len(d.Tickets) != 0 || len(d.Commits) != 0 {
		t.Errorf("a after Unlink = %+v", d)
	}
	if d, _ := s.Show(ctx, b.ID); len(d.Tickets) != 1 || len(d.Commits) != 1 {
		t.Errorf("b after unlinking a = %+v", d)
	}
}

// batchCount is the number of batches s's device has written to home.
func batchCount(t *testing.T, home string, s *Service) int {
	t.Helper()
	out, err := exec.Command("git", "--git-dir", store.RepoPath(home), "rev-list", "--count", s.store.Ref()).Output()
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	return n
}
