// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package sync is the commands an app drives the engine's sync with: a refresh the owner asked
// for (a pull on a list, settings changed), and the system's cues the engine cannot see where the
// app runs (another network, a new day, another zone), as the phone's SyncCoordinator was told
// them. An app's cues, so no agent is offered them.
package sync

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/davsync"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// Deps is what the commands work on: the mail coordinator, and the calendars and contacts beside
// it (nil for none).
type Deps struct {
	Mail *mailservice.Coordinator
	DAV  *davsync.Service

	// started are the refreshes started without waiting (Commands gives the commands one).
	started *coalesced
}

// coalesced are the refreshes started without waiting, by what they refresh: one runs, and one
// asked meanwhile waits to run after it; any more asked meanwhile are that one.
type coalesced struct {
	mu      sync.Mutex
	running map[string]bool
	again   map[string]bool
}

// start runs work behind the answer (later) unless a refresh of key runs, when it is run once more
// after that one ends. A refresh later refuses to begin (the engine paused or stopping) is not
// counted as running.
func (c *coalesced) start(key string, later func(func(context.Context)) bool, work func(context.Context)) {
	if c == nil {
		later(work)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[key] {
		c.again[key] = true
		return
	}
	c.running[key] = true
	begun := later(func(ctx context.Context) {
		for {
			work(ctx)
			c.mu.Lock()
			if !c.again[key] || ctx.Err() != nil {
				delete(c.running, key)
				delete(c.again, key)
				c.mu.Unlock()
				return
			}
			delete(c.again, key)
			c.mu.Unlock()
		}
	})
	if !begun {
		delete(c.running, key)
		delete(c.again, key)
	}
}

const group = "Sync"

// The areas of sync.refresh.
const (
	// AreaAll is everything: every folder's mail, then the calendars and contacts, and the
	// subscribed calendars beside them when no account is named.
	AreaAll = "all"
	// AreaShown is what a list shows: the folder named, else every Inbox.
	AreaShown         = "shown"
	AreaMail          = "mail"
	AreaCalendars     = "calendars"
	AreaContacts      = "contacts"
	AreaSubscriptions = "subscriptions"
)

var areas = []string{AreaAll, AreaShown, AreaMail, AreaCalendars, AreaContacts, AreaSubscriptions}

// AccountState is how one account's sync stands once a refresh has ended, as accounts.list says,
// with the part failing now and the failure's code.
type AccountState struct {
	ID      string `json:"id"`
	State   string `json:"state,omitempty"`
	Pending int    `json:"pending"`
	Area    string `json:"area,omitempty"`
	Code    string `json:"code,omitempty"`
}

// RefreshAnswer is sync.refresh's payload: the accounts it covered, in the owner's order.
type RefreshAnswer struct {
	Accounts []AccountState `json:"accounts"`
}

// ZoneAnswer is sync.zone_changed's payload: the zone the engine now lays the events out in.
type ZoneAnswer struct {
	Zone string `json:"zone"`
}

// Done is the payload of the cues that answer nothing more.
type Done struct{}

// LookupAnswer is accounts.dav_lookup's payload: the account whose addresses are looked for again.
type LookupAnswer struct {
	Account string `json:"account"`
}

// Commands is the sync commands.
func Commands(d Deps) []commands.Spec {
	d.started = &coalesced{running: map[string]bool{}, again: map[string]bool{}}
	cue := func(name, title, summary string, params []protocol.Param, trusted []string,
		run func(context.Context, commands.Request, commands.Sink) (commands.Result, error)) commands.Spec {
		return commands.Spec{
			Command: protocol.Command{Name: name, Title: title, Group: group, Summary: summary,
				Class: protocol.ClassRead, Read: true, NotForAgents: true, Params: params, Trusted: trusted},
			Run: run,
		}
	}
	refresh := cue("sync.refresh", "Refresh", "Check the servers for new mail, events and contacts now.",
		[]protocol.Param{{Name: "area", Kind: protocol.KindString, Choices: areas, Default: AreaAll, CLIOmit: []string{AreaShown},
			Help: "Only this: mail, calendars, contacts or subscriptions"},
			{Name: "account", Kind: protocol.KindID, Of: protocol.OfAccount, Positional: 1,
				Help: "Only this account: its address or name, such as me@example.org"},
			{Name: "folder", Kind: protocol.KindID, CLIHidden: true},
			{Name: "wait", Kind: protocol.KindBool, Default: protocol.BoolYes, CLIHidden: true,
				Help: "Answer once the refresh is done (yes), or as soon as it has started (no)"}},
		[]string{"id", "state", "pending", "area", "code"}, d.refresh)
	// Checking the servers now is the command line's too.
	refresh.CLIPath, refresh.CLI, refresh.CLICommon = "refresh", true, true
	return []commands.Spec{
		refresh,
		cue("sync.network_changed", "Another network", "The device is on another network: the watching starts again on new connections.",
			nil, nil, d.networkChanged),
		cue("sync.metered", "Metered connection",
			"The device's connection is metered (mobile data, a hotspot) or not: messages are downloaded ahead on one only when the owner allows it.",
			[]protocol.Param{{Name: "metered", Kind: protocol.KindBool, Required: true}}, []string{"metered"}, d.metered),
		cue("sync.day_changed", "A new day", "A new day began: the events are laid out for it, and the reminders follow.",
			nil, nil, d.dayChanged),
		cue("sync.zone_changed", "Another zone", "The device is in another time zone: the events are laid out in it.",
			[]protocol.Param{{Name: "zone", Kind: protocol.KindString, Required: true}}, []string{"zone"}, d.zoneChanged),
		cue("sync.reminders_again", "Reminders again",
			"The phone shows reminders differently now (Do Not Disturb began or ended): every planned reminder is handed to it again.",
			nil, nil, d.remindersAgain),
		cue("accounts.dav_lookup", "Look for calendars and contacts again",
			"You turned an account's calendars or contacts back on: where they are is looked for again on the next refresh.",
			[]protocol.Param{{Name: "account", Kind: protocol.KindID, Required: true}}, []string{"account"}, d.davLookup),
	}
}

func (d Deps) davLookup(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id := model.AccountID(req.Params["account"])
	if d.Mail == nil {
		return commands.Result{}, commands.Fail(protocol.CodeNotFound, "you have no such account")
	}
	accounts, err := d.Mail.Accounts(ctx)
	if err != nil {
		return commands.Result{}, err
	}
	if !slices.ContainsFunc(accounts, func(a model.Account) bool { return a.ID == id }) {
		return commands.Result{}, commands.Fail(protocol.CodeNotFound, "you have no such account")
	}
	if d.DAV != nil {
		d.DAV.LookForDAVAgain(id)
	}
	return commands.Result{Payload: LookupAnswer{Account: string(id)}, Answer: "Its calendars and contacts are looked for again on the next refresh."}, nil
}

func (d Deps) refresh(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
	if d.Mail == nil {
		return commands.Result{Payload: RefreshAnswer{Accounts: []AccountState{}}, Answer: "Nothing to refresh."}, nil
	}
	area := req.Params["area"]
	if area == "" {
		area = AreaAll
	}
	if req.Params["folder"] != "" && area != AreaShown {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "a folder is refreshed only as what is shown", Param: "area"}
	}
	accounts, err := d.Mail.Accounts(ctx)
	if err != nil {
		return commands.Result{}, err
	}
	// One turned off on this device is refreshed only when named: its setup still goes.
	off, err := d.Mail.OffAccounts(ctx)
	if err != nil {
		return commands.Result{}, err
	}
	ids := make([]model.AccountID, 0, len(accounts))
	for _, a := range accounts {
		ids = append(ids, a.ID)
	}
	if named := model.AccountID(req.Params["account"]); named != "" {
		if !slices.Contains(ids, named) {
			return commands.Result{}, commands.Fail(protocol.CodeNotFound, "you have no such account")
		}
		ids = []model.AccountID{named}
	} else {
		ids = slices.DeleteFunc(ids, func(id model.AccountID) bool { return off[id] })
	}
	var shown []mailservice.Scope
	switch area {
	case AreaShown:
		if shown, ids, err = d.shownScopes(ctx, req, ids); err != nil {
			return commands.Result{}, err
		}
	case AreaSubscriptions:
		ids = nil
	}
	work := func(ctx context.Context) { d.refreshArea(ctx, req, area, ids, shown) }
	if req.Params["wait"] == protocol.BoolNo {
		// The sync is started and the answer is how the accounts stand now: the status line shows
		// the work, and the sync broadcasts tell how it ends. Behind the answer it is background
		// work (Later), and one asked while the same runs is run once after it.
		key := area + "\x00" + req.Params["account"] + "\x00" + req.Params["folder"]
		d.started.start(key, func(w func(context.Context)) bool { return d.Mail.Later(ctx, w) }, work)
	} else {
		// Each account is told as it is done, by its address.
		addresses := map[model.AccountID]string{}
		for _, a := range accounts {
			addresses[a.ID] = a.Email
		}
		work(mailservice.WithAccountDone(ctx, func(id model.AccountID, err error) {
			// An account added since the list was read is named by its id.
			name := cmp.Or(addresses[id], string(id))
			if err != nil {
				sink.Progress(name + ": " + protocol.OneLine(err.Error()))
				return
			}
			sink.Progress(name + ": up to date")
		}))
	}
	answer := RefreshAnswer{Accounts: make([]AccountState, 0, len(ids))}
	for _, id := range ids {
		s, err := d.Mail.SyncStanding(ctx, id)
		if err != nil {
			return commands.Result{}, err
		}
		answer.Accounts = append(answer.Accounts, AccountState{ID: string(id), State: s.State, Pending: s.Pending, Area: s.Area, Code: s.Code})
	}
	text := "Refreshed " + count(len(answer.Accounts)) + "."
	if req.Params["wait"] == protocol.BoolNo {
		text = "Refreshing " + count(len(answer.Accounts)) + "."
	}
	return commands.Result{Payload: answer, Answer: text}, nil
}

// refreshArea brings area of the accounts in ids in step (shown: those scopes).
func (d Deps) refreshArea(ctx context.Context, req commands.Request, area string, ids []model.AccountID, shown []mailservice.Scope) {
	switch area {
	case AreaShown:
		var wg sync.WaitGroup
		for _, scope := range shown {
			wg.Go(func() { d.Mail.RefreshShown(ctx, scope) })
		}
		wg.Wait()
	case AreaAll:
		if req.Params["account"] == "" {
			d.Mail.RefreshAll(ctx)
			break
		}
		var beside func(context.Context, model.Account) error
		if d.DAV != nil {
			// The owner asked: calendars and contacts held for their own refusal are asked again.
			beside = func(ctx context.Context, a model.Account) error { return d.DAV.RefreshParts(ctx, a, true, true) }
		}
		d.Mail.RefreshAccounts(ctx, ids, true, beside)
		d.replan(ctx)
	case AreaMail:
		d.Mail.RefreshAccounts(ctx, ids, true, nil)
	case AreaCalendars, AreaContacts:
		if d.DAV != nil {
			calendars := area == AreaCalendars
			d.Mail.RefreshAccounts(ctx, ids, false, func(ctx context.Context, a model.Account) error {
				return d.DAV.RefreshParts(ctx, a, calendars, !calendars)
			})
			d.replan(ctx)
		}
	case AreaSubscriptions:
		if d.DAV != nil {
			// The owner asked: every one is fetched, however lately it was.
			d.DAV.RefreshSubscriptions(ctx, true)
			d.replan(ctx)
		}
	}
}

// shownScopes is what a refresh of what is shown brings in: the folder named, else the Inbox of
// each account in ids; and the accounts it covers.
func (d Deps) shownScopes(ctx context.Context, req commands.Request, ids []model.AccountID) ([]mailservice.Scope, []model.AccountID, error) {
	text := req.Params["folder"]
	if text == "" {
		if req.Params["account"] == "" {
			return []mailservice.Scope{mailservice.AllInboxes()}, ids, nil
		}
		folders, err := d.Mail.Folders(ctx, ids[0])
		if err != nil {
			return nil, nil, err
		}
		var scopes []mailservice.Scope
		for _, f := range folders {
			if f.Kind == model.FolderInbox {
				scopes = append(scopes, mailservice.InFolder(f.ID))
			}
		}
		return scopes, ids, nil
	}
	id, err := model.ParseFolderID(text)
	if err != nil {
		return nil, nil, commands.Fail(protocol.CodeResolveFailed, "%q is not a folder", text)
	}
	f, err := d.Mail.Folder(ctx, id)
	if err != nil {
		return nil, nil, commands.Fail(protocol.CodeNotFound, "there is no such folder")
	}
	if req.Params["account"] != "" && f.Account != ids[0] {
		return nil, nil, commands.Fail(protocol.CodeResolveFailed, "the folder %q is not in that account", text)
	}
	return []mailservice.Scope{mailservice.InFolder(id)}, []model.AccountID{f.Account}, nil
}

// replan hands the system the reminders again, after a refresh that may have moved them.
func (d Deps) replan(ctx context.Context) {
	if d.DAV != nil {
		d.DAV.Replan(ctx)
	}
}

func (d Deps) networkChanged(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
	if d.Mail != nil {
		d.Mail.NetworkChanged()
	}
	return commands.Result{Payload: Done{}, Answer: "Watching again on the new network."}, nil
}

// MeteredAnswer is sync.metered's payload: whether the engine now takes the connection as metered.
type MeteredAnswer struct {
	Metered bool `json:"metered"`
}

func (d Deps) metered(_ context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	on := req.Params["metered"] == protocol.BoolYes
	if d.Mail != nil {
		d.Mail.SetMetered(on)
	}
	answer := "The connection is not metered."
	if on {
		answer = "The connection is metered."
	}
	return commands.Result{Payload: MeteredAnswer{Metered: on}, Answer: answer}, nil
}

func (d Deps) dayChanged(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
	if d.DAV != nil {
		d.DAV.DayChanged(ctx)
	}
	return commands.Result{Payload: Done{}, Answer: "The events are laid out for the day."}, nil
}

func (d Deps) remindersAgain(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
	if d.DAV != nil {
		d.DAV.RemindersAgain(ctx)
	}
	return commands.Result{Payload: Done{}, Answer: "The reminders are handed over again."}, nil
}

func (d Deps) zoneChanged(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	name := req.Params["zone"]
	// An IANA name only: a zone's offsets come with it, an offset alone does not move with the rules.
	zone, err := time.LoadLocation(name)
	if err != nil || name == "" || name == "Local" {
		return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "%q is not a time zone's name", name)
	}
	if d.DAV != nil {
		d.DAV.ZoneChanged(ctx, zone)
	}
	return commands.Result{Payload: ZoneAnswer{Zone: zone.String()}, Answer: "The events are laid out in " + zone.String() + "."}, nil
}

func count(n int) string {
	if n == 1 {
		return "1 account"
	}
	return strconv.Itoa(n) + " accounts"
}
