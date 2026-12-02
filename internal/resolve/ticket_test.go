package resolve

import "testing"

func TestMatcher(t *testing.T) {
	m := NewMatcher(map[string]string{"bla": "linear", "OS": "jira", "BLAH": "jira"})
	for _, tc := range []struct {
		branch string
		want   Ticket
		title  string
	}{
		{"feat/bla-733-export-csv", Ticket{"linear", "BLA-733", "export csv"}, "BLA-733: export csv"},
		{"BLA-733", Ticket{"linear", "BLA-733", ""}, "BLA-733"},
		{"dana/bla-12", Ticket{"linear", "BLA-12", ""}, "BLA-12"},
		{"bla-12/fix_the-thing", Ticket{"linear", "BLA-12", "fix the thing"}, "BLA-12: fix the thing"},
		{"fix/os-15.hotfix", Ticket{"jira", "OS-15", "hotfix"}, "OS-15: hotfix"},
		{"blah-4-x", Ticket{"jira", "BLAH-4", "x"}, "BLAH-4: x"},
		{"feat_bla-1-a bla-2", Ticket{"linear", "BLA-1", "a bla 2"}, "BLA-1: a bla 2"},
	} {
		got, ok := m.Find(tc.branch)
		if !ok || got != tc.want || got.Title() != tc.title {
			t.Errorf("Find(%q) = %+v (%q), %v; want %+v (%q)", tc.branch, got, got.Title(), ok, tc.want, tc.title)
		}
	}
	for _, branch := range []string{
		"fix/macos-15",  // OS inside a word
		"feat/xbla-733", // BLA inside a word
		"bla-733x",      // digits run into a letter
		"bla733",        // no dash
		"ops-1",         // unconfigured prefix
		"bla-",          // no number
		"main",
		"",
	} {
		if got, ok := m.Find(branch); ok {
			t.Errorf("Find(%q) = %+v, want no key", branch, got)
		}
	}
	if got, ok := NewMatcher(nil).Find("BLA-733"); ok {
		t.Errorf("Find without configured prefixes = %+v", got)
	}
}
