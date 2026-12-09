// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ProtocolVersion is stamped on every event, as "protocol". A receiver rejects a newer one and an
// unstamped one, and accepts an older one.
const ProtocolVersion = 1

// The event types of protocol.md. mail, folders, sync, activity, logs, job, calendar, contacts and
// attention are broadcasts: they belong to no job.
const (
	TypeProgress = "progress"
	TypeResult   = "result"
	TypeError    = "error"
	TypeAsk      = "ask"
	TypeMail     = "mail"
	TypeFolders  = "folders"
	TypeSync     = "sync"
	TypeActivity = "activity"
	TypeLogs     = "logs"
	TypeJob      = "job"
	TypeCalendar = "calendar"
	TypeContacts = "contacts"
	// TypeAttention says an account's attention items (accounts.list's attention) changed.
	TypeAttention = "attention"
	// TypeAlive says, on a command's session, every AliveEvery while the command runs, that the
	// engine is at work on it: a client tells an engine at work from one that stopped. It belongs to
	// no job and is no event of Known's, so a client that does not look for it passes it by.
	TypeAlive = "alive"
)

// AliveEvery is how often a running command's session hears TypeAlive.
const AliveEvery = 10 * time.Second

var (
	// ErrFutureProtocol is an event from a newer protocol than this build speaks.
	ErrFutureProtocol = errors.New("protocol: event is from a newer protocol version")
	// ErrMissingField is an event without a field every event of its type carries.
	ErrMissingField = errors.New("protocol: event is missing a required field")
)

// Event is one message from the daemon: the text of an ACP agent message chunk.
type Event struct {
	Protocol int    `json:"protocol"`
	Type     string `json:"type"`
	JobID    string `json:"job_id,omitempty"`
	Note     string `json:"note,omitempty"`
	Code     string `json:"code,omitempty"`
	Msg      string `json:"msg,omitempty"`
	// Use is, on an error, the command to use instead, by name; Param the param at fault.
	Use      string          `json:"use,omitempty"`
	Param    string          `json:"param,omitempty"`
	Answer   string          `json:"answer,omitempty"`
	Next     string          `json:"next,omitempty"`
	Payload  json.RawMessage `json:"payload,omitempty"`
	AskID    string          `json:"ask_id,omitempty"`
	Question string          `json:"question,omitempty"`
	AskKind  string          `json:"ask_kind,omitempty"`
	Options  []string        `json:"options,omitempty"`
	// Trusted names a result's fields that are ours beside its command's Trusted.
	Trusted []string `json:"trusted,omitempty"`
}

var broadcastTypes = map[string]bool{
	TypeMail: true, TypeFolders: true, TypeSync: true, TypeActivity: true, TypeLogs: true, TypeJob: true, TypeCalendar: true, TypeContacts: true,
	TypeAttention: true,
}

var knownTypes = map[string]bool{
	TypeProgress: true, TypeResult: true, TypeError: true, TypeAsk: true,
	TypeMail: true, TypeFolders: true, TypeSync: true, TypeActivity: true, TypeLogs: true, TypeJob: true, TypeCalendar: true, TypeContacts: true,
	TypeAttention: true,
}

// IsBroadcast is whether an event belongs to no job.
func IsBroadcast(e Event) bool { return broadcastTypes[e.Type] }

// Known is whether this build knows the event's type. A client ignores an event it does not know,
// and does not act on it either.
func Known(e Event) bool { return knownTypes[e.Type] }

// Terminal is whether an event ends its job's stream.
func Terminal(e Event) bool { return e.Type == TypeResult || e.Type == TypeError }

// Decode reads one event. Unknown fields are ignored; an unknown type decodes, for the receiver
// to ignore. An unstamped or newer event is refused, and so is a known job event without its job.
func Decode(b []byte) (Event, error) {
	var e Event
	if err := json.Unmarshal(b, &e); err != nil {
		return Event{}, fmt.Errorf("protocol: decode event: %w", err)
	}
	if e.Protocol <= 0 {
		return Event{}, fmt.Errorf("%w: protocol", ErrMissingField)
	}
	if e.Protocol > ProtocolVersion {
		return Event{}, fmt.Errorf("%w: event says %d, this build speaks %d", ErrFutureProtocol, e.Protocol, ProtocolVersion)
	}
	if e.Type == "" {
		return Event{}, fmt.Errorf("%w: type", ErrMissingField)
	}
	if Known(e) && !IsBroadcast(e) && e.JobID == "" {
		return Event{}, fmt.Errorf("%w: job_id on a %q event", ErrMissingField, e.Type)
	}
	return e, nil
}
