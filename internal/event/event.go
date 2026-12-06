// Package event defines the envelope and payloads of skein's append-only
// event log. See docs/spec/events.md.
package event

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/allanclempe/skein/internal/hlc"
	"github.com/oklog/ulid/v2"
)

// Version is the envelope version written into new events. Spec v0.2 keeps it
// at 0: new types and optional fields are absorbed by lenient reads.
const Version = 0

// Type names an event as "noun.verb".
type Type string

const (
	TaskCreated       Type = "task.created"
	TaskRenamed       Type = "task.renamed"
	TaskClosed        Type = "task.closed"
	TaskReopened      Type = "task.reopened"
	TicketLinked      Type = "ticket.linked"
	TicketUnlinked    Type = "ticket.unlinked"
	TicketRefreshed   Type = "ticket.refreshed"
	PRLinked          Type = "pr.linked"
	PRUnlinked        Type = "pr.unlinked"
	PRRefreshed       Type = "pr.refreshed"
	CommitLinked      Type = "commit.linked"
	CommitUnlinked    Type = "commit.unlinked"
	ThreadSeen        Type = "thread.seen"
	ThreadDismissed   Type = "thread.dismissed"
	ThreadRestored    Type = "thread.restored"
	SegmentStarted    Type = "segment.started"
	SegmentDetached   Type = "segment.detached"
	SegmentReassigned Type = "segment.reassigned"
	UsageReported     Type = "usage.reported"
	SummaryWritten    Type = "summary.written"
)

// Types lists every type of spec v0.2.
func Types() []Type {
	return slices.Clone(typeOrder)
}

// Known reports whether t is a type of spec v0.2.
func (t Type) Known() bool {
	_, ok := specs[t]
	return ok
}

// ErrSkip marks an event a reader must skip rather than fail on: it was
// written by a newer client (newer version or unknown type).
var ErrSkip = errors.New("skippable event")

// Event is one immutable entry of the log.
type Event struct {
	V      int             `json:"v"`
	ID     string          `json:"id"`
	HLC    string          `json:"hlc"`
	Device string          `json:"device"`
	Type   Type            `json:"type"`
	Task   string          `json:"task,omitempty"`
	Data   json.RawMessage `json:"data,omitempty"`
}

// New builds an event stamped by clock and checks it with ValidateWrite.
// data is marshalled to JSON; pass nil for events without a payload.
func New(clock *hlc.Clock, typ Type, task string, data any) (Event, error) {
	ts := clock.Now()
	e := Event{
		V:      Version,
		ID:     ulid.Make().String(),
		HLC:    ts.String(),
		Device: ts.Device,
		Type:   typ,
		Task:   task,
	}
	if data != nil {
		raw, err := json.Marshal(data)
		if err != nil {
			return Event{}, fmt.Errorf("event: marshal %s data: %w", typ, err)
		}
		e.Data = raw
	}
	return e, e.ValidateWrite()
}

// ValidateWrite checks an event before it is written: the envelope, the
// version, the type, whether the type needs a task, and the payload.
func (e Event) ValidateWrite() error {
	errs := e.envelopeErrors()
	if e.V != Version {
		errs = append(errs, fmt.Errorf("unsupported version %d", e.V))
	}
	if spec, ok := specs[e.Type]; !ok {
		errs = append(errs, fmt.Errorf("unknown type %q", e.Type))
	} else {
		errs = append(errs, spec.validate(e)...)
	}
	return e.wrap(errs)
}

// ValidateRead parses and checks one line of the log. Unknown fields are
// ignored. It returns an error wrapping ErrSkip, together with the decoded
// event, for an event of a newer version or an unknown type, and a plain
// error for malformed JSON or a malformed envelope (id, hlc, device).
// Payloads are not checked; they are decoded with DecodeData when folding.
func ValidateRead(line []byte) (Event, error) {
	var e Event
	if err := json.Unmarshal(line, &e); err != nil {
		return Event{}, fmt.Errorf("event: malformed JSON: %w", err)
	}
	errs := e.envelopeErrors()
	if e.V < 0 {
		errs = append(errs, fmt.Errorf("invalid version %d", e.V))
	}
	if e.Type == "" {
		errs = append(errs, errors.New("missing type"))
	}
	if err := e.wrap(errs); err != nil {
		return Event{}, err
	}
	switch {
	case e.V > Version:
		return e, e.wrap([]error{fmt.Errorf("%w: version %d is newer than %d", ErrSkip, e.V, Version)})
	case !e.Type.Known():
		return e, e.wrap([]error{fmt.Errorf("%w: unknown type %q", ErrSkip, e.Type)})
	}
	return e, nil
}

// envelopeErrors checks id, hlc and device.
func (e Event) envelopeErrors() []error {
	var errs []error
	if _, err := ulid.ParseStrict(e.ID); err != nil {
		errs = append(errs, fmt.Errorf("id %q: %w", e.ID, err))
	}
	ts, err := hlc.Parse(e.HLC)
	if err != nil {
		errs = append(errs, err)
	} else if ts.Device != e.Device {
		errs = append(errs, fmt.Errorf("hlc device %q does not match device %q", ts.Device, e.Device))
	}
	return errs
}

func (e Event) wrap(errs []error) error {
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("event %s: %w", e.ID, err)
	}
	return nil
}
