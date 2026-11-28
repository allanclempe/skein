// Package event defines the envelope of skein's append-only event log.
// See docs/spec/events.md.
package event

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/allanclempe/skein/internal/hlc"
	"github.com/oklog/ulid/v2"
)

// Version is the spec version written into new events.
const Version = 0

// Type names an event as "noun.verb".
type Type string

const (
	TaskCreated     Type = "task.created"
	TaskRenamed     Type = "task.renamed"
	TaskClosed      Type = "task.closed"
	TaskReopened    Type = "task.reopened"
	TicketLinked    Type = "ticket.linked"
	TicketUnlinked  Type = "ticket.unlinked"
	TicketRefreshed Type = "ticket.refreshed"
	PRLinked        Type = "pr.linked"
	PRRefreshed     Type = "pr.refreshed"
	CommitLinked    Type = "commit.linked"
	ThreadSeen      Type = "thread.seen"
	SegmentStarted  Type = "segment.started"
	UsageReported   Type = "usage.reported"
	SummaryWritten  Type = "summary.written"
)

var known = map[Type]bool{
	TaskCreated: true, TaskRenamed: true, TaskClosed: true, TaskReopened: true,
	TicketLinked: true, TicketUnlinked: true, TicketRefreshed: true,
	PRLinked: true, PRRefreshed: true, CommitLinked: true,
	ThreadSeen: true, SegmentStarted: true, UsageReported: true, SummaryWritten: true,
}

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

// New builds an event stamped by clock. data is marshalled to JSON; pass nil
// for events without a payload.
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
	return e, e.Validate()
}

// Validate checks the envelope, not the type-specific payload.
func (e Event) Validate() error {
	var errs []error
	if e.V != Version {
		errs = append(errs, fmt.Errorf("unsupported version %d", e.V))
	}
	if _, err := ulid.ParseStrict(e.ID); err != nil {
		errs = append(errs, fmt.Errorf("id %q: %w", e.ID, err))
	}
	ts, err := hlc.Parse(e.HLC)
	if err != nil {
		errs = append(errs, err)
	} else if ts.Device != e.Device {
		errs = append(errs, fmt.Errorf("hlc device %q does not match device %q", ts.Device, e.Device))
	}
	if !known[e.Type] {
		errs = append(errs, fmt.Errorf("unknown type %q", e.Type))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("event %s: %w", e.ID, err)
	}
	return nil
}
