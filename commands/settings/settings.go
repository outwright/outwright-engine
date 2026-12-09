// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package settings is the daemon's settings registry: every setting the engine acts on, read
// whole by settings.get and changed one key at a time by settings.set and settings.reset (the
// settings control of protocol.md). The open settings are here; a composition adds its own
// (the closed build's OpenPGP per account) with Registry.Add. The gate's standing rules are shown
// in the snapshot but changed only by the transport, through a confirm.
package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// The controls a client renders a field with (protocol.md).
const (
	Toggle = "toggle"
	Select = "select"
	Text   = "text"
)

// ErrUnknownSetting is a key that names no setting.
var ErrUnknownSetting = errors.New("there is no such setting")

// Confirm asks the owner as the gate does: nil on a yes, a declined commands.Failure on a no.
type Confirm func(ctx context.Context, q protocol.Ask) error

// Choice is one value a select offers.
type Choice struct {
	Value string `json:"value"`
	Title string `json:"title"`
}

// Field is one setting in the snapshot: an account's under its key "<name>.<account>".
type Field struct {
	Key     string `json:"key"`
	Title   string `json:"title"`
	Group   string `json:"group"`
	Account string `json:"account,omitempty"`
	// Address is the account's extra address a per-address setting's field is for; omitted for
	// the account's own.
	Address string          `json:"address,omitempty"`
	Control string          `json:"control"`
	Choices []Choice        `json:"choices,omitempty"`
	Value   json.RawMessage `json:"value"`
	// Until is, on a gate rule's field, when the owner's timed leave for agents ends while one
	// runs (Grants).
	Until *time.Time `json:"until,omitempty"`
}

// Snapshot is settings.get's answer: every field.
type Snapshot struct {
	Fields []Field `json:"fields"`
}

// Setting is one setting a registry holds. A per-account one is there once per account, its key
// "<Name>.<account id>"; a per-address one (PerAccount too) also once per extra address of the
// account, its key "<Name>.<account id>/<address>", and its Get and Set are given
// Addressed(id, address) for it (SplitAddressed reads it).
type Setting struct {
	Name       string
	PerAccount bool
	PerAddress bool
	Title      string
	Group      string
	Control    string
	// Class is protocol.ClassAccounts for a setting that changes what is the owner's alone (keys,
	// certificates, how mail is protected): every change of it is asked of the owner first, as
	// the gate's accounts class is. Empty for any other.
	Class protocol.Class
	// Choices are what a select offers; nil for another control.
	Choices func(ctx context.Context) ([]Choice, error)
	// Default is the value reset gives.
	Default json.RawMessage
	// Get is the value now ("" account for a setting of the daemon's own).
	Get func(ctx context.Context, account model.AccountID) (any, error)
	// Set changes it, taking effect at once; a value it does not take is an error, and what can't
	// be undone is asked of the owner through confirm first.
	Set func(ctx context.Context, account model.AccountID, value json.RawMessage, confirm Confirm) error
}

// Rules is the gate's standing rules, as the snapshot shows them.
type Rules interface {
	Rule(account, class string) (string, error)
}

// Registry is the daemon's settings.
type Registry struct {
	settings []Setting
	accounts func(ctx context.Context) ([]model.Account, error)
	rules    Rules
	grants   *commands.Grants
}

// Grants is the owner's timed leave for agents the snapshot shows with the rules; the gate keeps
// the same one.
func (r *Registry) Grants() *commands.Grants {
	if r == nil {
		return nil
	}
	return r.grants
}

// Add registers a setting. A composition is our own code, so a nameless setting, one without its
// Get or Set, a name with a dot or one taken already is a programming error and panics at start.
func (r *Registry) Add(s Setting) {
	switch {
	case s.Name == "" || strings.Contains(s.Name, ".") || s.Name == "gate":
		panic(fmt.Sprintf("settings: %q is no setting's name", s.Name))
	case s.Get == nil || s.Set == nil || s.Control == "":
		panic(fmt.Sprintf("settings: %q needs a control, a Get and a Set", s.Name))
	case slices.ContainsFunc(r.settings, func(o Setting) bool { return o.Name == s.Name }):
		panic(fmt.Sprintf("settings: %q added twice", s.Name))
	}
	r.settings = append(r.settings, s)
}

// Snapshot is every setting now, the daemon's own first, then each account's, then the gate's
// rules per account.
func (r *Registry) Snapshot(ctx context.Context) (Snapshot, error) {
	accounts, err := r.accounts(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	snap := Snapshot{Fields: []Field{}}
	for _, s := range r.settings {
		if s.PerAccount {
			continue
		}
		f, err := field(ctx, s, "")
		if err != nil {
			return Snapshot{}, err
		}
		snap.Fields = append(snap.Fields, f)
	}
	for _, a := range accounts {
		for _, s := range r.settings {
			if !s.PerAccount {
				continue
			}
			f, err := field(ctx, s, a.ID)
			if err != nil {
				return Snapshot{}, err
			}
			snap.Fields = append(snap.Fields, f)
			if !s.PerAddress {
				continue
			}
			for _, extra := range a.Addresses {
				f, err := field(ctx, s, Addressed(a.ID, extra.Email))
				if err != nil {
					return Snapshot{}, err
				}
				snap.Fields = append(snap.Fields, f)
			}
		}
		if r.rules == nil {
			continue
		}
		for _, class := range []string{string(protocol.ClassSend), string(protocol.ClassDelete)} {
			rule, err := r.rules.Rule(string(a.ID), class)
			if err != nil {
				return Snapshot{}, err
			}
			value, _ := json.Marshal(rule)
			choices := []Choice{{"ask", "Ask me first"}, {"always", "Go ahead without asking"}, {"drafts", "Only save drafts"}, {"never", "Never"}}
			if class == string(protocol.ClassDelete) {
				choices = slices.DeleteFunc(choices, func(c Choice) bool { return c.Value == "drafts" })
			}
			f := Field{Key: "gate." + string(a.ID) + "." + class, Title: "Agents may " + class,
				Group: "Agents", Account: string(a.ID), Control: Select, Choices: choices, Value: value}
			if until, ok := r.grants.Until(string(a.ID), class); ok {
				until = until.UTC()
				f.Until = &until
			}
			snap.Fields = append(snap.Fields, f)
		}
	}
	return snap, nil
}

func field(ctx context.Context, s Setting, account model.AccountID) (Field, error) {
	v, err := s.Get(ctx, account)
	if err != nil {
		return Field{}, err
	}
	value, err := json.Marshal(v)
	if err != nil {
		return Field{}, err
	}
	id, address := SplitAddressed(account)
	f := Field{Key: s.Name, Title: s.Title, Group: s.Group, Account: string(id), Address: address, Control: s.Control, Value: value}
	if account != "" {
		f.Key += "." + string(account)
	}
	if s.Choices != nil {
		if f.Choices, err = s.Choices(ctx); err != nil {
			return Field{}, err
		}
	}
	return f, nil
}

// Set changes the setting under key to value, at once, and answers its value now.
func (r *Registry) Set(ctx context.Context, key string, value json.RawMessage, confirm Confirm) (json.RawMessage, error) {
	return r.set(ctx, key, value, confirm, false)
}

// set is Set; asked is that the owner already said yes to this change (the gate asked about
// configure.change), so an accounts-class setting is not asked again, while what the setting itself
// asks through confirm (changes it would lose) still is.
func (r *Registry) set(ctx context.Context, key string, value json.RawMessage, confirm Confirm, asked bool) (json.RawMessage, error) {
	s, account, err := r.find(ctx, key)
	if err != nil {
		return nil, err
	}
	if err := r.check(ctx, s, value); err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	if s.Class == protocol.ClassAccounts && !asked {
		if err := r.ask(ctx, s, account, value, confirm); err != nil {
			return nil, err
		}
	}
	if err := s.Set(ctx, account, value, confirm); err != nil {
		return nil, err
	}
	v, err := s.Get(ctx, account)
	if err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// Reset puts the setting under key back to its default.
func (r *Registry) Reset(ctx context.Context, key string, confirm Confirm) (json.RawMessage, error) {
	s, _, err := r.find(ctx, key)
	if err != nil {
		return nil, err
	}
	return r.Set(ctx, key, s.Default, confirm)
}

// ask asks the owner about a change of an accounts-class setting: nil on a yes; owner_needed
// when no one can be asked.
func (r *Registry) ask(ctx context.Context, s Setting, account model.AccountID, value json.RawMessage, confirm Confirm) error {
	if confirm == nil {
		return &commands.Failure{Code: protocol.CodeOwnerNeeded, Msg: "you can't be asked here to confirm it"}
	}
	where := ""
	if account != "" {
		accounts, err := r.accounts(ctx)
		if err != nil {
			return err
		}
		id, address := SplitAddressed(account)
		for _, a := range accounts {
			if a.ID == id {
				where = " for " + strconv.Quote(a.Email)
			}
		}
		if address != "" {
			where = " for " + strconv.Quote(address)
		}
	}
	report, _ := json.Marshal(map[string]string{"setting": s.Name, "account": string(account), "value": string(value)})
	return confirm(ctx, protocol.Ask{Text: fmt.Sprintf("Change %s%s to %s?", strconv.Quote(s.Title), where, value), Report: report})
}

// find is the setting a key names, with its account: "<name>" for the daemon's own, "<name>.<id>"
// for an account held here.
func (r *Registry) find(ctx context.Context, key string) (Setting, model.AccountID, error) {
	name, account, perAccount := strings.Cut(key, ".")
	i := slices.IndexFunc(r.settings, func(s Setting) bool { return s.Name == name })
	if i < 0 || r.settings[i].PerAccount != perAccount {
		return Setting{}, "", fmt.Errorf("%w: %q", ErrUnknownSetting, key)
	}
	if !perAccount {
		return r.settings[i], "", nil
	}
	accounts, err := r.accounts(ctx)
	if err != nil {
		return Setting{}, "", err
	}
	id, address, byAddress := strings.Cut(account, "/")
	if byAddress && !r.settings[i].PerAddress {
		return Setting{}, "", fmt.Errorf("%w: %q", ErrUnknownSetting, key)
	}
	at := slices.IndexFunc(accounts, func(a model.Account) bool { return string(a.ID) == id })
	if at < 0 {
		return Setting{}, "", fmt.Errorf("%w: %q names no account here", ErrUnknownSetting, key)
	}
	if !byAddress {
		return r.settings[i], model.AccountID(id), nil
	}
	a := accounts[at]
	if strings.EqualFold(address, a.Email) || !slices.ContainsFunc(a.Addresses, func(s model.SenderAddress) bool { return strings.EqualFold(s.Email, address) }) {
		return Setting{}, "", fmt.Errorf("%w: %q names no address of the account", ErrUnknownSetting, key)
	}
	return r.settings[i], Addressed(a.ID, address), nil
}

// Addressed is the account id a per-address setting's Get and Set are given for the account's
// extra address: "<id>/<address>", the address lower-cased.
func Addressed(id model.AccountID, address string) model.AccountID {
	return model.AccountID(string(id) + "/" + strings.ToLower(address))
}

// SplitAddressed is the account and the extra address an id Addressed made names; the address ""
// for the account's own.
func SplitAddressed(id model.AccountID) (model.AccountID, string) {
	account, address, _ := strings.Cut(string(id), "/")
	return model.AccountID(account), address
}

// check is whether value is of the setting's control: a boolean for a toggle, a string for text,
// one of the choices for a select.
func (r *Registry) check(ctx context.Context, s Setting, value json.RawMessage) error {
	switch s.Control {
	case Toggle:
		var on bool
		if json.Unmarshal(value, &on) != nil {
			return errors.New("the value is true or false")
		}
	case Text, Select:
		var text string
		if json.Unmarshal(value, &text) != nil {
			return errors.New("the value is text, in quotes")
		}
		if s.Control == Select && s.Choices != nil {
			choices, err := s.Choices(ctx)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(choices, func(c Choice) bool { return c.Value == text }) {
				return fmt.Errorf("%q is not one of the choices", text)
			}
		}
	}
	return nil
}
