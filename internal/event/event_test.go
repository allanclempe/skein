package event

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/allanclempe/skein/internal/hlc"
)

func TestNewRoundTripsThroughJSON(t *testing.T) {
	clock := hlc.New("laptop")
	e, err := New(clock, TicketLinked, "01JDW8H2C5E9QK7M3T1V6R4XNA",
		map[string]string{"provider": "linear", "key": "BLA-733"})
	if err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var back Event
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if err := back.Validate(); err != nil {
		t.Fatalf("decoded event invalid: %v", err)
	}
	if back.Device != "laptop" || back.Type != TicketLinked || !strings.Contains(string(back.Data), "BLA-733") {
		t.Fatalf("unexpected decoded event: %s", raw)
	}
}

func TestNewOmitsEmptyTaskAndData(t *testing.T) {
	e, err := New(hlc.New("laptop"), ThreadSeen, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(e)
	if strings.Contains(string(raw), `"task"`) || strings.Contains(string(raw), `"data"`) {
		t.Fatalf("expected task and data omitted: %s", raw)
	}
}

func TestEventsFromOneClockAreOrdered(t *testing.T) {
	clock := hlc.New("laptop")
	prev := ""
	for range 100 {
		e, err := New(clock, TaskRenamed, "t", nil)
		if err != nil {
			t.Fatal(err)
		}
		if e.HLC <= prev {
			t.Fatalf("hlc %q not after %q", e.HLC, prev)
		}
		prev = e.HLC
	}
}

func TestValidateRejectsBadEnvelope(t *testing.T) {
	good, err := New(hlc.New("laptop"), TaskCreated, "t", nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Event){
		"version":         func(e *Event) { e.V = 99 },
		"id":              func(e *Event) { e.ID = "nope" },
		"hlc":             func(e *Event) { e.HLC = "garbage" },
		"device mismatch": func(e *Event) { e.Device = "desktop" },
		"type":            func(e *Event) { e.Type = "task.exploded" },
	}
	for name, mutate := range cases {
		e := good
		mutate(&e)
		if err := e.Validate(); err == nil {
			t.Errorf("%s: Validate succeeded, want error", name)
		}
	}
}
