package event

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/allanclempe/skein/internal/hlc"
)

const testTask = "01JDW8H2C5E9QK7M3T1V6R4XNA"

func TestNewRoundTripsThroughJSON(t *testing.T) {
	clock := hlc.New("laptop")
	e, err := New(clock, TicketLinked, testTask, TicketLinkedData{Provider: "linear", Key: "BLA-733"})
	if err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ValidateRead(raw)
	if err != nil {
		t.Fatalf("decoded event invalid: %v", err)
	}
	if err := back.ValidateWrite(); err != nil {
		t.Fatalf("decoded event fails write validation: %v", err)
	}
	if back.Device != "laptop" || back.Type != TicketLinked || !strings.Contains(string(back.Data), "BLA-733") {
		t.Fatalf("unexpected decoded event: %s", raw)
	}
}

func TestNewOmitsEmptyTaskAndData(t *testing.T) {
	e, err := New(hlc.New("laptop"), TaskClosed, testTask, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(e)
	if strings.Contains(string(raw), `"data"`) {
		t.Fatalf("expected data omitted: %s", raw)
	}

	e, err = New(hlc.New("laptop"), ThreadDismissed, "", ThreadDismissedData{Harness: HarnessClaude, Session: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(e)
	if strings.Contains(string(raw), `"task"`) {
		t.Fatalf("expected task omitted: %s", raw)
	}
}

func TestEventsFromOneClockAreOrdered(t *testing.T) {
	clock := hlc.New("laptop")
	prev := ""
	for range 100 {
		e, err := New(clock, TaskRenamed, testTask, TaskRenamedData{Title: "t"})
		if err != nil {
			t.Fatal(err)
		}
		if e.HLC <= prev {
			t.Fatalf("hlc %q not after %q", e.HLC, prev)
		}
		prev = e.HLC
	}
}

func TestValidateWriteRejectsBadEvents(t *testing.T) {
	good, err := New(hlc.New("laptop"), TaskCreated, testTask, TaskCreatedData{Title: "Export invoices"})
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(*Event){
		"newer version":    func(e *Event) { e.V = 1 },
		"negative version": func(e *Event) { e.V = -1 },
		"id":               func(e *Event) { e.ID = "nope" },
		"hlc":              func(e *Event) { e.HLC = "garbage" },
		"device mismatch":  func(e *Event) { e.Device = "desktop" },
		"unknown type":     func(e *Event) { e.Type = "task.exploded" },
		"missing task":     func(e *Event) { e.Task = "" },
		"task not ulid":    func(e *Event) { e.Task = "t" },
		"missing data":     func(e *Event) { e.Data = nil },
		"empty title":      func(e *Event) { e.Data = json.RawMessage(`{"title":" "}`) },
		"unknown field":    func(e *Event) { e.Data = json.RawMessage(`{"title":"x","colour":"red"}`) },
		"data not object":  func(e *Event) { e.Data = json.RawMessage(`"x"`) },
	}
	for name, mutate := range cases {
		e := good
		mutate(&e)
		if err := e.ValidateWrite(); err == nil {
			t.Errorf("%s: ValidateWrite succeeded, want error", name)
		}
	}
}

func TestValidateWriteRejectsTaskOnThreadEvents(t *testing.T) {
	_, err := New(hlc.New("laptop"), ThreadDismissed, testTask, ThreadDismissedData{Harness: HarnessClaude, Session: "s1"})
	if err == nil {
		t.Fatal("thread.dismissed with a task: want error")
	}
}

func TestValidateWriteRejectsDataOnEmptyTypes(t *testing.T) {
	if _, err := New(hlc.New("laptop"), TaskClosed, testTask, TaskClosedData{}); err != nil {
		t.Fatalf("task.closed with {}: %v", err)
	}
	if _, err := New(hlc.New("laptop"), TaskClosed, testTask, map[string]string{"why": "done"}); err == nil {
		t.Fatal("task.closed with data: want error")
	}
}

func TestValidateReadSkipsEventsFromNewerClients(t *testing.T) {
	good := mustLine(t, TaskCreated, testTask, TaskCreatedData{Title: "x"})
	cases := map[string]string{
		"newer version": strings.Replace(good, `"v":0`, `"v":1`, 1),
		"unknown type":  strings.Replace(good, `"task.created"`, `"task.archived"`, 1),
	}
	for name, line := range cases {
		e, err := ValidateRead([]byte(line))
		if !errors.Is(err, ErrSkip) {
			t.Errorf("%s: err = %v, want ErrSkip", name, err)
			continue
		}
		if e.ID == "" {
			t.Errorf("%s: skipped event not returned", name)
		}
	}
}

func TestValidateReadIgnoresUnknownFields(t *testing.T) {
	good := mustLine(t, TaskCreated, testTask, TaskCreatedData{Title: "x"})
	line := strings.Replace(good, `{"v":0`, `{"v":0,"sig":"abc"`, 1)
	line = strings.Replace(line, `{"title":"x"}`, `{"title":"x","priority":2}`, 1)
	e, err := ValidateRead([]byte(line))
	if err != nil {
		t.Fatalf("ValidateRead: %v", err)
	}
	p, err := DecodeData[TaskCreatedData](e)
	if err != nil || p.Title != "x" {
		t.Fatalf("DecodeData = %+v, %v", p, err)
	}
}

func TestValidateReadRejectsMalformedLines(t *testing.T) {
	good := mustLine(t, TaskCreated, testTask, TaskCreatedData{Title: "x"})
	var e Event
	if err := json.Unmarshal([]byte(good), &e); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"not json":         `{"v":0,`,
		"not an object":    `[1,2]`,
		"id":               strings.Replace(good, e.ID, "nope", 1),
		"hlc":              strings.Replace(good, `"hlc":"`+e.HLC+`"`, `"hlc":"garbage"`, 1),
		"device mismatch":  strings.Replace(good, `"device":"laptop"`, `"device":"desktop"`, 1),
		"negative version": strings.Replace(good, `"v":0`, `"v":-1`, 1),
		"missing type":     strings.Replace(good, `"type":"task.created",`, ``, 1),
		// A newer version or unknown type is skippable, but not when the
		// envelope is malformed too.
		"unknown type, bad id": strings.Replace(strings.Replace(good, e.ID, "nope", 1), `"task.created"`, `"task.archived"`, 1),
	}
	for name, line := range cases {
		_, err := ValidateRead([]byte(line))
		if err == nil || errors.Is(err, ErrSkip) {
			t.Errorf("%s: err = %v, want a non-skippable error", name, err)
		}
	}
}

func TestTypesAreAllKnown(t *testing.T) {
	types := Types()
	if len(types) != len(specs) {
		t.Fatalf("Types() has %d types, specs has %d", len(types), len(specs))
	}
	for _, typ := range types {
		if !typ.Known() {
			t.Errorf("%s not known", typ)
		}
	}
	if Type("task.exploded").Known() {
		t.Error("unknown type reported as known")
	}
}

func mustLine(t *testing.T, typ Type, task string, data any) string {
	t.Helper()
	e, err := New(hlc.New("laptop"), typ, task, data)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
