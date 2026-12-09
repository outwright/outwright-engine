// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package names

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/protocol"
)

// maxFound bounds how many contacts or events one name is looked up among.
const maxFound = "100"

// isID is whether value is an id of its kind as the daemon gives it: the kind's letter and digits
// (c12 a contact, e12 an event).
func isID(value string, letter byte) bool {
	if len(value) < 2 || value[0] != letter {
		return false
	}
	return strings.Trim(value[1:], "0123456789") == ""
}

// found is one contact or event a name was looked up among.
type found struct {
	ID         string `json:"id"`
	Account    string `json:"account"`
	Book       string `json:"book"`
	Name       string `json:"name"`
	Title      string `json:"title"`
	Start      string `json:"start"`
	Occurrence string `json:"occurrence"`
	Emails     []struct {
		Value string `json:"value"`
	} `json:"emails"`
}

// thing resolves a contact or an event the value names into params[p.Name] (and, for a day's
// occurrence of a series, the command's occurrence): an id stays as it is.
func (r *Resolver) thing(ctx context.Context, cmd protocol.Command, p protocol.Param, value string, params map[string]string) error {
	letter, kind := byte('c'), "contact"
	if p.Of == protocol.OfEvent {
		letter, kind = 'e', "event"
	}
	if isID(value, letter) {
		return nil
	}
	if r.Available != nil && !r.Available(map[byte]string{'c': "contacts.search", 'e': "calendar.search"}[letter]) {
		return nil
	}
	var matches []found
	day := ""
	if p.Of == protocol.OfContact {
		list, err := r.look(ctx, "contacts.search", "contacts", map[string]string{"query": value, "limit": maxFound})
		if err != nil {
			return err
		}
		for _, c := range list {
			if strings.EqualFold(c.Name, value) || slices.ContainsFunc(c.Emails, func(e struct {
				Value string `json:"value"`
			}) bool {
				return strings.EqualFold(e.Value, value)
			}) {
				matches = append(matches, c)
			}
		}
	} else {
		title := value
		if i := strings.LastIndexByte(value, ' '); i > 0 {
			if _, err := time.Parse(time.DateOnly, value[i+1:]); err == nil {
				title, day = strings.TrimSpace(value[:i]), value[i+1:]
			}
		}
		command, params := "calendar.search", map[string]string{"query": title, "limit": maxFound}
		if day != "" {
			command, params = "calendar.events", map[string]string{"from": day, "to": day, "limit": "200"}
		}
		list, err := r.look(ctx, command, "events", params)
		if err != nil {
			return err
		}
		for _, e := range list {
			if strings.EqualFold(e.Title, title) {
				matches = append(matches, e)
			}
		}
	}
	switch len(matches) {
	case 0:
		return fmt.Errorf("no %s is called %q", kind, protocol.OneLine(value))
	case 1:
		params[p.Name] = matches[0].ID
		// A day names that day's occurrence; a title alone names the whole series.
		if day != "" && matches[0].Occurrence != "" && params["occurrence"] == "" && slices.ContainsFunc(cmd.Params, func(q protocol.Param) bool { return q.Name == "occurrence" }) {
			params["occurrence"] = matches[0].Occurrence
		}
		return nil
	}
	addresses := map[string]string{}
	for _, a := range r.list(ctx, protocol.OfAccount) {
		addresses[a.ID] = a.Address
	}
	books := map[string]string{}
	if p.Of == protocol.OfContact {
		for _, b := range r.list(ctx, protocol.OfBook) {
			books[b.ID] = b.Name
		}
	}
	where := make([]string, 0, len(matches))
	for _, m := range matches {
		var parts []string
		switch {
		case p.Of == protocol.OfEvent:
			parts = append(parts, protocol.OneLine(dayOf(m.Start)))
		case books[m.Book] != "" && addresses[m.Account] != "":
			parts = append(parts, "in "+protocol.OneLine(books[m.Book])+" of "+protocol.OneLine(addresses[m.Account]))
		case addresses[m.Account] != "":
			parts = append(parts, "in "+protocol.OneLine(addresses[m.Account]))
		}
		where = append(where, strings.Join(append(parts, "id "+protocol.OneLine(m.ID)), ", "))
	}
	hint := "give its id to say which"
	if p.Of == protocol.OfEvent {
		hint = "add its day (\"Title 2026-12-14\") or give its id to say which"
	}
	return fmt.Errorf("%d %ss are called %q (%s): %s", len(matches), kind, protocol.OneLine(value), strings.Join(where, "; "), hint)
}

// dayOf is the day of an event's start as a person names it: a day as it is, a time's day in the
// local zone.
func dayOf(start string) string {
	if t, err := time.Parse(time.RFC3339, start); err == nil {
		return t.Local().Format(time.DateOnly)
	}
	return start
}

// look runs a search for a name and gives its answer's list; a search the daemon refuses is its
// reason.
func (r *Resolver) look(ctx context.Context, command, field string, params map[string]string) ([]found, error) {
	end, err := r.Run.Run(ctx, protocol.CommandRequest{Command: command, Params: params}, nil)
	if err != nil {
		return nil, err
	}
	if end.Type == protocol.TypeError {
		return nil, errors.New(protocol.OneLine(end.Msg))
	}
	var answer map[string]json.RawMessage
	var got []found
	if end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &answer) != nil {
		return nil, errors.New("the daemon's answer does not read")
	}
	_ = json.Unmarshal(answer[field], &got)
	return got, nil
}
