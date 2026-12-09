// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"encoding/json"
	"os"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/transport"
)

// maxBroadcastIDs is the most ids one list of a calendar or contacts broadcast carries; past it the
// broadcast says more, and a client lists them.
const maxBroadcastIDs = 1_000

// davEvents tells the clients what the calendar and contacts syncs changed, as protocol.md's
// calendar and contacts broadcasts: ids as opaque wire text, never content.
type davEvents struct{ to transport.Broadcaster }

type davPayload struct {
	Account model.AccountID `json:"account,omitempty"`
	Added   []string        `json:"added"`
	Changed []string        `json:"changed"`
	Removed []string        `json:"removed"`
	// Calendars, in a calendar broadcast only, are the calendars of its events.
	Calendars []string `json:"calendars,omitempty"`
	More      bool     `json:"more,omitempty"`
}

func (e davEvents) Calendar(account model.AccountID, added, changed, removed []model.EventID, calendars []model.CalendarID) {
	e.send(protocol.TypeCalendar, account, wireOf(added), wireOf(changed), wireOf(removed), wireOf(calendars))
}

func (e davEvents) Contacts(account model.AccountID, added, changed, removed []model.ContactID) {
	e.send(protocol.TypeContacts, account, wireOf(added), wireOf(changed), wireOf(removed), nil)
}

func (e davEvents) send(kind string, account model.AccountID, added, changed, removed, calendars []string) {
	if e.to == nil {
		return
	}
	p := davPayload{Account: account, Calendars: calendars}
	p.Added, p.More = cut(added, p.More)
	p.Changed, p.More = cut(changed, p.More)
	p.Removed, p.More = cut(removed, p.More)
	b, err := json.Marshal(p)
	if err != nil {
		return
	}
	e.to.Broadcast(protocol.Event{Type: kind, Payload: b})
}

// cut is ids at most maxBroadcastIDs long, and whether any were left out (or already were).
func cut(ids []string, more bool) ([]string, bool) {
	if len(ids) > maxBroadcastIDs {
		return ids[:maxBroadcastIDs], true
	}
	return ids, more
}

// wireOf is ids as the protocol carries them; never null.
func wireOf[ID interface{ Wire() string }](ids []ID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.Wire())
	}
	return out
}

// systemZone is the system's zone as it is now: TZ when it names one, else the zone /etc/localtime
// links to (where macOS and Linux keep the owner's choice), else time.Local. time.Local is read
// once at start and never moves with the owner.
func systemZone() *time.Location {
	if tz := strings.TrimPrefix(os.Getenv("TZ"), ":"); tz != "" {
		if z, err := time.LoadLocation(tz); err == nil {
			return z
		}
	}
	if target, err := os.Readlink("/etc/localtime"); err == nil {
		if _, name, found := strings.Cut(target, "zoneinfo/"); found {
			if z, err := time.LoadLocation(name); err == nil {
				return z
			}
		}
	}
	return time.Local
}
