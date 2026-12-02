package hooks

import (
	"reflect"
	"testing"
)

func TestExtractTicketKeys(t *testing.T) {
	m := NewTicketMatcher(map[string]string{"bla": "linear", "BLAH": "jira", "ENG": "linear"})
	for text, want := range map[string][]TicketKey{
		"":                                     nil,
		"say hi":                               nil,
		"fix BLA-12":                           {{"linear", "BLA-12"}},
		"(bla-12), then blah-3; ENG-7.":        {{"linear", "BLA-12"}, {"jira", "BLAH-3"}, {"linear", "ENG-7"}},
		"BLA-12 and again bla-12":              {{"linear", "BLA-12"}},
		"see feat/bla-9-export":                {{"linear", "BLA-9"}},
		"XBLA-1 BLA-1a FOO-1 BLA- BLA-x_BLA-2": nil,
		"BLA-1 BLA-2 BLA-3 BLA-4 BLA-5 BLA-6":  {{"linear", "BLA-1"}, {"linear", "BLA-2"}, {"linear", "BLA-3"}, {"linear", "BLA-4"}, {"linear", "BLA-5"}},
	} {
		if got := m.ExtractTicketKeys(text); !reflect.DeepEqual(got, want) {
			t.Errorf("ExtractTicketKeys(%q) = %v, want %v", text, got, want)
		}
	}
	if got := NewTicketMatcher(nil).ExtractTicketKeys("BLA-1"); got != nil {
		t.Errorf("no prefixes = %v", got)
	}
	var none *TicketMatcher
	if got := none.ExtractTicketKeys("BLA-1"); got != nil {
		t.Errorf("nil matcher = %v", got)
	}
}
