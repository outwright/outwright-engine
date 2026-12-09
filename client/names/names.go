// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package names turns what a person or an agent names (an account, a folder, a calendar or an
// address book) into the id the daemon takes, for the command line and the MCP server alike.
package names

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/protocol"
)

// Runner runs a command on the daemon.
type Runner interface {
	Run(ctx context.Context, req protocol.CommandRequest, on func(protocol.Event)) (protocol.Event, error)
}

// Error is a name that matches nothing, or more than one: Param is the command's param it was
// given for.
type Error struct {
	Param, Msg string
}

func (e *Error) Error() string { return e.Msg }

// named is one thing a person may name instead of giving its id.
type named struct {
	ID      string `json:"id"`
	Account string `json:"account"`
	Name    string `json:"name"`
	// Address is an account's address, Initials the ones the owner gave it, Path a folder's
	// whole path.
	Address  string `json:"address"`
	Initials string `json:"initials"`
	Path     string `json:"path"`
}

// lists is, for what a param's id names, the command that lists them and its answer's list.
var lists = map[string]struct{ command, field string }{
	protocol.OfAccount:  {"accounts.list", "accounts"},
	protocol.OfFolder:   {"mail.folders", "folders"},
	protocol.OfCalendar: {"calendar.list", "calendars"},
	protocol.OfBook:     {"contacts.books", "books"},
}

// Resolver resolves the names of one request; it reads each list once.
type Resolver struct {
	Run Runner
	// Available is whether the daemon offers a command; a list it does not leaves the value for
	// the daemon to judge.
	Available func(command string) bool
	// AccountHint is how a request says which account, for a name two accounts share: "add
	// --account to say which".
	AccountHint string
	// Numbers is whether an account may also be named by its number in the list of accounts,
	// from 1, as a person reads it off that list; an agent names accounts by what stays.
	Numbers bool
	// Things is whether a contact or an event may also be named, by name or title, as a person
	// does at the command line; an agent gives the ids it was given.
	Things bool
	cache  map[string][]named
}

// Resolve turns the values of cmd's params that name an account, a folder, a calendar or an
// address book into ids: an id stays as it is, else an account's number (with Numbers), address,
// name or initials, a folder's name or path, a calendar's or a book's name, any case. Accounts are resolved first, and a
// folder, calendar or book named alongside an account is looked for in that account. A name that
// matches nothing, or more than one, is an *Error that says so.
func (r *Resolver) Resolve(ctx context.Context, cmd protocol.Command, params map[string]string) error {
	account := ""
	byAccount := slices.ContainsFunc(cmd.Params, func(p protocol.Param) bool { return p.Of == protocol.OfAccount && !p.CLIHidden })
	for _, pass := range []bool{true, false} {
		for _, p := range cmd.Params {
			value, set := params[p.Name]
			// An empty value names nothing: the daemon takes it as nothing chosen.
			if !set || value == "" || p.Of == "" || (p.Of == protocol.OfAccount) != pass {
				continue
			}
			if p.Of == protocol.OfContact || p.Of == protocol.OfEvent {
				if !r.Things {
					continue
				}
				if err := r.thing(ctx, cmd, p, value, params); err != nil {
					return &Error{Param: p.Name, Msg: err.Error()}
				}
				continue
			}
			items := r.list(ctx, p.Of)
			if items == nil {
				continue
			}
			values := []string{value}
			if _, err := r.pick(ctx, p, value, items, account, byAccount); err != nil && (p.Repeat || p.Kind == protocol.KindIDs) {
				values = strings.Split(value, ",")
			}
			ids := make([]string, 0, len(values))
			for _, v := range values {
				id, err := r.pick(ctx, p, strings.TrimSpace(v), items, account, byAccount)
				if err != nil {
					return &Error{Param: p.Name, Msg: err.Error()}
				}
				ids = append(ids, id)
			}
			id := strings.Join(ids, ",")
			params[p.Name] = id
			if p.Of == protocol.OfAccount {
				account = id
			}
		}
	}
	return nil
}

// Know gives the resolver a list already read (a list command's answer), so it is not read again.
func (r *Resolver) Know(of string, payload json.RawMessage) {
	var answer map[string]json.RawMessage
	var got []named
	if json.Unmarshal(payload, &answer) != nil || json.Unmarshal(answer[lists[of].field], &got) != nil {
		return
	}
	if r.cache == nil {
		r.cache = map[string][]named{}
	}
	r.cache[of] = got
}

func (r *Resolver) list(ctx context.Context, of string) []named {
	if l, ok := r.cache[of]; ok {
		return l
	}
	src := lists[of]
	var got []named
	if r.Available == nil || r.Available(src.command) {
		end, err := r.Run.Run(ctx, protocol.CommandRequest{Command: src.command, Params: map[string]string{}}, nil)
		var answer map[string]json.RawMessage
		if err == nil && end.Type == protocol.TypeResult && json.Unmarshal(end.Payload, &answer) == nil {
			_ = json.Unmarshal(answer[src.field], &got)
		}
	}
	if r.cache == nil {
		r.cache = map[string][]named{}
	}
	r.cache[of] = got
	return got
}

// pick is the id of the one item value names, in account when one is given.
func (r *Resolver) pick(ctx context.Context, p protocol.Param, value string, items []named, account string, byAccount bool) (string, error) {
	for _, it := range items {
		if it.ID == value {
			return value, nil
		}
	}
	// A number is the account at that place, as a person reads it off the list, before any name.
	if n, err := strconv.Atoi(value); err == nil && r.Numbers && p.Of == protocol.OfAccount {
		if len(items) == 0 {
			return "", fmt.Errorf("there is no account %d: there are no accounts yet", n)
		}
		if n < 1 || n > len(items) {
			return "", fmt.Errorf("there is no account %d: outwright accounts numbers them from 1 to %d", n, len(items))
		}
		return items[n-1].ID, nil
	}
	var matches []named
	for _, it := range items {
		if p.Of != protocol.OfAccount && account != "" && it.Account != account {
			continue
		}
		for _, name := range []string{it.Name, it.Address, it.Path, it.Initials} {
			if name != "" && strings.EqualFold(name, value) {
				matches = append(matches, it)
				break
			}
		}
	}
	switch len(matches) {
	case 1:
		return matches[0].ID, nil
	case 0:
		return "", fmt.Errorf("no %s is called %q", p.Of, protocol.OneLine(value))
	}
	where := make([]string, 0, len(matches))
	addresses := map[string]string{}
	for _, a := range r.list(ctx, protocol.OfAccount) {
		addresses[a.ID] = a.Address
	}
	for _, m := range matches {
		label := m.Name
		if m.Path != "" {
			label = m.Path
		}
		label = protocol.OneLine(label)
		if a := addresses[m.Account]; a != "" {
			label += " in " + protocol.OneLine(a)
		}
		where = append(where, label+", id "+protocol.OneLine(m.ID))
	}
	hint := "give its id to say which"
	if r.Numbers && p.Of == protocol.OfAccount {
		hint = "give its number in outwright accounts to say which"
	}
	if byAccount && p.Of != protocol.OfAccount && r.AccountHint != "" {
		hint = r.AccountHint
	}
	return "", fmt.Errorf("%d of your %ss are called %q (%s): %s", len(matches), p.Of, protocol.OneLine(value), strings.Join(where, "; "), hint)
}
