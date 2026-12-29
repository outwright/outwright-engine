// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/davsync"
)

// Store is the daemon's own settings and each account's Notifications switch, as the store keeps
// them; the mail and the writing read them from there each time, so a change is acted on at once.
type Store interface {
	Focused(ctx context.Context) (bool, error)
	SetFocused(ctx context.Context, on bool) error
	DoNotDisturb(ctx context.Context) (time.Time, error)
	SetDoNotDisturb(ctx context.Context, until time.Time) error
	DefaultAccount(ctx context.Context) (model.AccountID, error)
	SetDefaultAccount(ctx context.Context, id model.AccountID) error
	Notifies(ctx context.Context, id model.AccountID) (bool, error)
	SetNotifies(ctx context.Context, id model.AccountID, on bool) error
	SyncWindowDays(ctx context.Context, account model.AccountID) (int, error)
	SetSyncWindowDays(ctx context.Context, account model.AccountID, days int) error
	FetchAhead(ctx context.Context, account model.AccountID) (model.FetchAhead, error)
	SetFetchAheadOn(ctx context.Context, account model.AccountID, on bool) error
	SetFetchAheadOnMetered(ctx context.Context, account model.AccountID, on bool) error
	SetFetchAheadMessageMB(ctx context.Context, account model.AccountID, mb int) error
	SetFetchAheadTotalMB(ctx context.Context, mb int) error
}

// Accounts is the accounts and their signatures (accounts.Service).
type Accounts interface {
	List(ctx context.Context) ([]model.Account, error)
	DefaultSignature(ctx context.Context) (string, error)
	SetDefaultSignature(ctx context.Context, text string) error
	SetSignature(ctx context.Context, id model.AccountID, text string) error
}

// DAV is the calendars and contacts beside each account's mail (davsync.Service).
type DAV interface {
	SetCalendarOn(ctx context.Context, id model.AccountID, on bool) error
	SetContactsOn(ctx context.Context, id model.AccountID, on bool) error
	SetCalendarVia(ctx context.Context, id model.AccountID, via model.CalendarVia) error
	SetContactsVia(ctx context.Context, id model.AccountID, via model.ContactsVia) error
	UnsentChanges(ctx context.Context, id model.AccountID, calendars bool) (int, error)
}

// Deps is what the open settings act on.
type Deps struct {
	Store    Store
	Accounts Accounts
	// DAV is the calendars and contacts; nil offers no CalDAV, CardDAV or protocol setting.
	DAV DAV
	// Changed tells the sync that an account's calendars or contacts changed, so it stops or
	// starts at once (mail.Coordinator.AccountsChanged); nil tells nobody.
	Changed func(ctx context.Context) error
	// Rules is the gate's standing rules the snapshot shows; nil shows none.
	Rules Rules
	// Grants is the owner's timed leave for agents, shown with the rules; nil is a Grants of the
	// registry's own (Registry.Grants), which the gate is given too.
	Grants *commands.Grants
}

// The settings' groups.
const (
	groupMail     = "Mail"
	groupAccounts = "Accounts"
)

// New is the registry with the open settings: Focused, the default account, the daemon's default
// signature, and per account its Notifications switch, signature, CalDAV and CardDAV on or off,
// and the protocol its calendars and contacts come over.
func New(d Deps) *Registry {
	grants := d.Grants
	if grants == nil {
		grants = commands.NewGrants(nil)
	}
	r := &Registry{accounts: d.Accounts.List, rules: d.Rules, grants: grants}
	r.Add(Setting{
		Name: "focused", Title: "Focused Inbox", Group: groupMail, Control: Toggle, Default: json.RawMessage("true"),
		Get: func(ctx context.Context, _ model.AccountID) (any, error) { return d.Store.Focused(ctx) },
		Set: func(ctx context.Context, _ model.AccountID, v json.RawMessage, _ Confirm) error {
			return d.Store.SetFocused(ctx, boolOf(v))
		},
	})
	r.Add(Setting{
		// Until when new-mail notices and reminders are silenced, as the app's bell sets it: a time
		// (RFC 3339), or "" for off.
		Name: "do_not_disturb", Title: "Do Not Disturb until", Group: groupMail, Control: Text, Default: json.RawMessage(`""`),
		Get: func(ctx context.Context, _ model.AccountID) (any, error) {
			until, err := d.Store.DoNotDisturb(ctx)
			if err != nil || until.IsZero() {
				return "", err
			}
			return until.UTC().Format(time.RFC3339), nil
		},
		Set: func(ctx context.Context, _ model.AccountID, v json.RawMessage, _ Confirm) error {
			text := textOf(v)
			if text == "" {
				return d.Store.SetDoNotDisturb(ctx, time.Time{})
			}
			until, err := time.Parse(time.RFC3339, text)
			if err != nil {
				return errors.New("the value is a date and time, such as \"2026-11-27T10:00:00+01:00\", or nothing")
			}
			return d.Store.SetDoNotDisturb(ctx, until)
		},
	})
	r.Add(Setting{
		Name: "default_account", Title: "Default account", Group: groupMail, Control: Select, Default: json.RawMessage(`""`),
		Choices: func(ctx context.Context) ([]Choice, error) {
			list, err := d.Accounts.List(ctx)
			if err != nil {
				return nil, err
			}
			out := []Choice{{Value: "", Title: "The first account"}}
			for _, a := range list {
				out = append(out, Choice{Value: string(a.ID), Title: a.Email})
			}
			return out, nil
		},
		Get: func(ctx context.Context, _ model.AccountID) (any, error) {
			id, err := d.Store.DefaultAccount(ctx)
			return string(id), err
		},
		Set: func(ctx context.Context, _ model.AccountID, v json.RawMessage, _ Confirm) error {
			return d.Store.SetDefaultAccount(ctx, model.AccountID(textOf(v)))
		},
	})
	r.Add(Setting{
		Name: "default_signature", Title: "Default signature", Group: groupMail, Control: Text, Default: json.RawMessage(`""`),
		// A signature goes out under the owner's name: a change is the owner's to make.
		Class: protocol.ClassAccounts,
		Get:   func(ctx context.Context, _ model.AccountID) (any, error) { return d.Accounts.DefaultSignature(ctx) },
		Set: func(ctx context.Context, _ model.AccountID, v json.RawMessage, _ Confirm) error {
			return d.Accounts.SetDefaultSignature(ctx, textOf(v))
		},
	})
	addMailKept(r, d.Store)
	r.Add(Setting{
		Name: "notifications", PerAccount: true, Title: "Notifications", Group: groupAccounts, Control: Toggle,
		Default: json.RawMessage("false"),
		Get:     func(ctx context.Context, id model.AccountID) (any, error) { return d.Store.Notifies(ctx, id) },
		Set: func(ctx context.Context, id model.AccountID, v json.RawMessage, _ Confirm) error {
			return d.Store.SetNotifies(ctx, id, boolOf(v))
		},
	})
	r.Add(Setting{
		Name: "signature", PerAccount: true, Title: "Signature", Group: groupAccounts, Control: Text, Default: json.RawMessage(`""`),
		Class: protocol.ClassAccounts,
		Get: func(ctx context.Context, id model.AccountID) (any, error) {
			a, err := account(ctx, d.Accounts, id)
			return a.Signature, err
		},
		Set: func(ctx context.Context, id model.AccountID, v json.RawMessage, _ Confirm) error {
			return d.Accounts.SetSignature(ctx, id, textOf(v))
		},
	})
	if d.DAV != nil {
		addDAV(r, d)
	}
	return r
}

// addDAV adds the calendars' and contacts' settings: on or off, and the protocol they come over.
// What would drop changes not on the server yet is asked of the owner first.
func addDAV(r *Registry, d Deps) {
	changed := func(ctx context.Context, err error) error {
		if err != nil || d.Changed == nil {
			return davErr(err)
		}
		return d.Changed(ctx)
	}
	for _, side := range []struct {
		name, title string
		calendars   bool
		on          func(ctx context.Context, id model.AccountID, on bool) error
		isOff       func(model.Account) bool
	}{
		{"caldav", "Calendar (CalDAV)", true, d.DAV.SetCalendarOn, func(a model.Account) bool { return a.CalDAVOff }},
		{"carddav", "Contacts (CardDAV)", false, d.DAV.SetContactsOn, func(a model.Account) bool { return a.CardDAVOff }},
	} {
		r.Add(Setting{
			Name: side.name, PerAccount: true, Title: side.title, Group: groupAccounts, Control: Toggle,
			Default: json.RawMessage("true"),
			Get: func(ctx context.Context, id model.AccountID) (any, error) {
				a, err := account(ctx, d.Accounts, id)
				return !side.isOff(a), err
			},
			Set: func(ctx context.Context, id model.AccountID, v json.RawMessage, confirm Confirm) error {
				on := boolOf(v)
				if !on {
					if err := askBeforeLosing(ctx, d.DAV, id, side.calendars, "turned off", confirm); err != nil {
						return err
					}
				}
				return changed(ctx, side.on(ctx, id, on))
			},
		})
	}
	r.Add(Setting{
		Name: "calendars_via", PerAccount: true, Title: "Calendars come over", Group: groupAccounts, Control: Select,
		Default: json.RawMessage(`"` + string(model.CalendarViaCalDAV) + `"`),
		Choices: staticChoices(Choice{string(model.CalendarViaCalDAV), "CalDAV"}, Choice{string(model.CalendarViaGraph), "Microsoft Graph"}),
		Get: func(ctx context.Context, id model.AccountID) (any, error) {
			a, err := account(ctx, d.Accounts, id)
			return string(a.CalendarVia), err
		},
		Set: func(ctx context.Context, id model.AccountID, v json.RawMessage, confirm Confirm) error {
			via := model.CalendarVia(textOf(v))
			if a, err := account(ctx, d.Accounts, id); err != nil || a.CalendarVia == via {
				return err
			}
			if err := askBeforeLosing(ctx, d.DAV, id, true, "switched", confirm); err != nil {
				return err
			}
			return changed(ctx, d.DAV.SetCalendarVia(ctx, id, via))
		},
	})
	r.Add(Setting{
		Name: "contacts_via", PerAccount: true, Title: "Contacts come over", Group: groupAccounts, Control: Select,
		Default: json.RawMessage(`"` + string(model.ContactsViaCardDAV) + `"`),
		Choices: staticChoices(Choice{string(model.ContactsViaCardDAV), "CardDAV"}, Choice{string(model.ContactsViaGraph), "Microsoft Graph"}),
		Get: func(ctx context.Context, id model.AccountID) (any, error) {
			a, err := account(ctx, d.Accounts, id)
			return string(a.ContactsVia), err
		},
		Set: func(ctx context.Context, id model.AccountID, v json.RawMessage, confirm Confirm) error {
			via := model.ContactsVia(textOf(v))
			if a, err := account(ctx, d.Accounts, id); err != nil || a.ContactsVia == via {
				return err
			}
			if err := askBeforeLosing(ctx, d.DAV, id, false, "switched", confirm); err != nil {
				return err
			}
			return changed(ctx, d.DAV.SetContactsVia(ctx, id, via))
		},
	})
}

// askBeforeLosing asks the owner when the account's calendars (or contacts) have changes not on the
// server yet, which go when they are turned off or switched; nothing to lose asks nothing.
func askBeforeLosing(ctx context.Context, dav DAV, id model.AccountID, calendars bool, what string, confirm Confirm) error {
	n, err := dav.UnsentChanges(ctx, id, calendars)
	if err != nil || n == 0 {
		return err
	}
	if confirm == nil {
		return commands.Fail(protocol.CodeOwnerNeeded, "you must say yes to losing the changes not yet on the server")
	}
	kind, side := "contact", "contacts"
	if calendars {
		kind, side = "calendar", "calendar"
	}
	report, _ := json.Marshal(map[string]any{"account": string(id), "unsent": n})
	return confirm(ctx, protocol.Ask{
		Text:   fmt.Sprintf("%d %s changes are not on the server yet and are lost if the %s is %s. Go ahead?", n, kind, side, what),
		Report: report,
	})
}

// davErr is a protocol the provider has no Graph for as a value refused.
func davErr(err error) error {
	if errors.Is(err, davsync.ErrNoGraph) {
		return errors.New("this account can't take this setting here")
	}
	return err
}

func staticChoices(choices ...Choice) func(context.Context) ([]Choice, error) {
	return func(context.Context) ([]Choice, error) { return choices, nil }
}

func account(ctx context.Context, accounts Accounts, id model.AccountID) (model.Account, error) {
	list, err := accounts.List(ctx)
	if err != nil {
		return model.Account{}, err
	}
	for _, a := range list {
		if a.ID == id {
			return a, nil
		}
	}
	return model.Account{}, fmt.Errorf("%w: no account %q", ErrUnknownSetting, id)
}

// boolOf and textOf read a value check has already found of the control's kind.
func boolOf(v json.RawMessage) bool {
	var on bool
	_ = json.Unmarshal(v, &on)
	return on
}

func textOf(v json.RawMessage) string {
	var text string
	_ = json.Unmarshal(v, &text)
	return text
}

// addMailKept adds the settings of what mail is kept here: each account's sync window and how its
// bodies are fetched ahead of being opened (on or off, on a metered connection too, the largest
// message; L184), and the device's space for the bodies held.
func addMailKept(r *Registry, st Store) {
	number := func(name, title, group string, perAccount bool, deflt int, choices []int,
		get func(context.Context, model.AccountID) (int, error), set func(context.Context, model.AccountID, int) error, unit string) {
		offered := make([]Choice, 0, len(choices))
		for _, n := range choices {
			offered = append(offered, Choice{Value: strconv.Itoa(n), Title: strconv.Itoa(n) + " " + unit})
		}
		r.Add(Setting{
			Name: name, PerAccount: perAccount, Title: title, Group: group, Control: Select,
			Default: json.RawMessage(strconv.Quote(strconv.Itoa(deflt))),
			Choices: staticChoices(offered...),
			Get: func(ctx context.Context, id model.AccountID) (any, error) {
				n, err := get(ctx, id)
				return strconv.Itoa(n), err
			},
			Set: func(ctx context.Context, id model.AccountID, v json.RawMessage, _ Confirm) error {
				n, err := strconv.Atoi(textOf(v))
				if err != nil {
					return errors.New("the value is a whole number, in quotes")
				}
				return set(ctx, id, n)
			},
		})
	}
	toggle := func(name, title string, get func(model.FetchAhead) bool, set func(context.Context, model.AccountID, bool) error) {
		r.Add(Setting{
			Name: name, PerAccount: true, Title: title, Group: groupAccounts, Control: Toggle, Default: json.RawMessage("true"),
			Get: func(ctx context.Context, id model.AccountID) (any, error) {
				f, err := st.FetchAhead(ctx, id)
				return get(f), err
			},
			Set: func(ctx context.Context, id model.AccountID, v json.RawMessage, _ Confirm) error {
				return set(ctx, id, boolOf(v))
			},
		})
	}
	number("sync_window_days", "Mail kept in sync", groupAccounts, true, model.DefaultSyncWindowDays,
		[]int{7, 14, 30, 60, 90, 180, 365, 730, 1825, model.MaxSyncWindowDays}, st.SyncWindowDays, st.SetSyncWindowDays, "days")
	toggle("fetch_ahead", "Download messages ahead", func(f model.FetchAhead) bool { return f.On }, st.SetFetchAheadOn)
	toggle("fetch_ahead_metered", "Download ahead on mobile data", func(f model.FetchAhead) bool { return f.OnMetered },
		st.SetFetchAheadOnMetered)
	number("fetch_ahead_message_mb", "Largest message downloaded ahead", groupAccounts, true, model.DefaultFetchAheadMessageMB,
		[]int{1, 2, 5, 10, 25, 50, model.MaxFetchAheadMessageMB},
		func(ctx context.Context, id model.AccountID) (int, error) {
			f, err := st.FetchAhead(ctx, id)
			return f.MessageMB, err
		}, st.SetFetchAheadMessageMB, "MB")
	number("fetch_ahead_total_mb", "Space for messages downloaded ahead", groupMail, false, model.DefaultFetchAheadTotalMB,
		[]int{256, 512, 1024, 2048, 5120, 10240, 20480, 51200},
		func(ctx context.Context, _ model.AccountID) (int, error) {
			f, err := st.FetchAhead(ctx, "")
			return f.TotalMB, err
		}, func(ctx context.Context, _ model.AccountID, mb int) error { return st.SetFetchAheadTotalMB(ctx, mb) }, "MB")
}
