// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package davsync keeps what syncs beside each account's mail: its calendars (CalDAV) and contacts
// (CardDAV), or either over Graph where the account says so, their addresses looked for once per
// process, the invitations mail brings, the subscribed calendars of no account, the layout of the
// events as the days and the zone move, and the reminders (SyncCoordinator+Calendars, +Contacts
// and +Subscriptions). The mail coordinator runs it as its mail.Companion: this package imports
// the mail one, never the reverse, since the calendar's tests run the mail's syncer.
package davsync

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/services/contacts"
	"github.com/outwright/outwright-engine/services/failure"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// Events is told what the daemon's clients hear of calendars and contacts: ids, never content.
// The account is empty for the subscribed calendars, which belong to none.
type Events interface {
	// Calendar is what changed in the account's events, and the calendars those events are in
	// (a removed event's as it was).
	Calendar(account model.AccountID, added, changed, removed []model.EventID, calendars []model.CalendarID)
	Contacts(account model.AccountID, added, changed, removed []model.ContactID)
}

// Config is what a Service works with.
type Config struct {
	Store    *store.Store
	Accounts *accounts.Service
	// Locks is every account's turn, the mail coordinator's own: calendars, contacts and mail
	// take turns on an account.
	Locks *accounts.Locks
	// Notifier shows the reminders; nil shows none.
	Notifier platform.Notifier
	// Events is told what changed; nil tells no one.
	Events Events
	// Journal notes each calendar and contacts sync by its code; nil notes nowhere.
	Journal mail.SyncJournal
	// HTTP is the client DAV and the feeds go over; nil is dav's own.
	HTTP *http.Client
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Zone is the system's zone now, read again each time (it moves with the owner); nil is
	// time.Local.
	Zone func() *time.Location
	// Wording is the words of the mails about meetings; nil is English.
	Wording *calendar.MeetingWording
	// Log takes codes and ids, never an event's or a contact's text; nil logs nowhere.
	Log *slog.Logger
	// GraphBases is where each provider has its Graph ("https://…/v1.0/"): an account whose
	// calendar or contacts are over Graph syncs them there, and with none for its provider not
	// at all.
	GraphBases map[model.ProviderID]string
	// Board is where each account's calendar and contacts sync is put while it runs (protocol.md's
	// activity); nil puts it nowhere.
	Board *activity.Board
}

// Service is the calendars, contacts, subscriptions and reminders beside the mail.
type Service struct {
	cfg       Config
	log       *slog.Logger
	reminders *calendar.Reminders
	subs      *calendar.Subscriptions
	// zone is the zone an app said the system is in (ZoneChanged), which Config.Zone gives way to.
	zone atomic.Pointer[time.Location]
	// replans plans the reminders beside the callers that ask.
	replans replans

	mu      sync.Mutex
	syncers map[model.AccountID]*syncers
	// looked is the accounts whose DAV addresses were looked for in this process, and how.
	looked map[model.AccountID]lookup
	// parts is each account's contacts and calendar failing now, area → the failure's code.
	parts map[model.AccountID]map[string]string
	// held is each account's contacts and calendar whose server refused the sign-in, or cannot be
	// reached safely (unsafeConnection), which only the owner can settle: the automatic syncs
	// (Refresh, RefreshCalendars, Changes) ask it nothing until the owner acts (Release, or the
	// owner's own RefreshParts), while the mail goes on.
	held map[model.AccountID]map[string]bool
}

// syncers is one account's calendar and contact syncers, each made for the account as it was:
// over CalDAV and CardDAV, or over Graph (graphCal, graphCon) as the account's CalendarVia and
// ContactsVia say. The CalDAV syncer is there for every account, as the invitation intake.
type syncers struct {
	calAccount, conAccount model.Account
	cal                    *calendar.Syncer
	con                    *contacts.Syncer
	graphCal               *calendar.GraphSyncer
	graphCon               *contacts.GraphSyncer
}

// changeSyncer is what the service asks of a calendar's or the contacts' sync, CalDAV, CardDAV
// or Graph.
type changeSyncer interface {
	Sync(ctx context.Context) error
	RunChanges(ctx context.Context) error
}

// calendarSync is the account's calendar sync: Graph's when its calendar is over Graph.
func (e *syncers) calendarSync() changeSyncer {
	if e.graphCal != nil {
		return e.graphCal
	}
	return e.cal
}

// contactsSync is the account's contacts sync: Graph's when its contacts are over Graph.
func (e *syncers) contactsSync() changeSyncer {
	if e.graphCon != nil {
		return e.graphCon
	}
	return e.con
}

// New is the service of c's store.
func New(c Config) *Service {
	if c.Locks == nil {
		c.Locks = &accounts.Locks{}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Zone == nil {
		c.Zone = func() *time.Location { return time.Local }
	}
	if c.Board == nil {
		c.Board = activity.New(c.Now, nil, nil)
	}
	log := c.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	var secrets platform.Secrets
	if c.Accounts != nil {
		secrets = c.Accounts.Secrets
	}
	s := &Service{log: log, syncers: map[model.AccountID]*syncers{}, looked: map[model.AccountID]lookup{},
		parts: map[model.AccountID]map[string]string{}, held: map[model.AccountID]map[string]bool{}, replans: newReplans()}
	system := c.Zone
	c.Zone = func() *time.Location {
		if z := s.zone.Load(); z != nil {
			return z
		}
		return system()
	}
	s.cfg = c
	s.reminders = calendar.NewReminders(calendar.RemindersConfig{Store: c.Store, Notifier: c.Notifier, Now: c.Now, Zone: c.Zone, Log: log})
	s.subs = calendar.NewSubscriptions(calendar.SubscriptionsConfig{Store: c.Store, Secrets: secrets, HTTP: c.HTTP, Now: c.Now, Zone: c.Zone})
	return s
}

var _ mail.Companion = (*Service)(nil)

// Subscriptions is the subscribed calendars, for the commands that add, preview and fetch one.
func (s *Service) Subscriptions() *calendar.Subscriptions { return s.subs }

// Refresh looks for the account's CalDAV and CardDAV addresses when it has none (once per
// process), has the daily check for an offer of OAuth made behind it (accounts.LookForOAuth), then
// syncs its contacts and its calendars, and takes the invitations that waited for
// the calendars. A part held for the owner (held) is left alone. The first failure is returned.
func (s *Service) Refresh(ctx context.Context, given model.Account) error {
	ctx = model.BackgroundOf(ctx)
	return s.refreshParts(ctx, given, !s.isHeld(given.ID, mail.AreaCalendar), !s.isHeld(given.ID, mail.AreaContacts))
}

// RefreshParts is Refresh of the account's calendars, its contacts or both, as the owner asks for
// one alone (an address changed, a pull on the calendar): the addresses are looked for first as
// Refresh does, and the invitations that waited for the calendars go in with them. The owner asked:
// a part held for them is tried again. The first failure is returned.
func (s *Service) RefreshParts(ctx context.Context, given model.Account, calendars, contacts bool) error {
	ctx = model.BackgroundOf(ctx)
	s.mu.Lock()
	if calendars {
		delete(s.held[given.ID], mail.AreaCalendar)
	}
	if contacts {
		delete(s.held[given.ID], mail.AreaContacts)
	}
	s.mu.Unlock()
	return s.refreshParts(ctx, given, calendars, contacts)
}

// refreshParts is RefreshParts, holds left as they are.
func (s *Service) refreshParts(ctx context.Context, given model.Account, calendars, contacts bool) error {
	if ctx.Err() != nil || !calendars && !contacts {
		return nil
	}
	stored, ok := s.present(ctx, given)
	if !ok {
		return nil
	}
	a, discovery := s.discover(ctx, stored)
	if s.cfg.Accounts != nil {
		// Whether the account's servers now offer a sign-in by OAuth, asked once a day behind.
		s.cfg.Accounts.LookForOAuth(ctx, a)
	}
	// What a side left without an address still holds goes now: a drop that failed, or never came
	// (a stop between the address's change and its drop), is made good here.
	for _, side := range []bool{true, false} {
		if side && calendars || !side && contacts {
			if !leftOff(a, side) {
				continue
			}
			if err := s.clear(ctx, a.ID, side); err != nil {
				s.log.Warn("drop", "account", string(a.ID), "calendars", side, "err", err.Error())
			}
		}
	}
	e := s.syncersFor(a)
	cal := e.cal
	before := s.snapshot(ctx)
	var conErr, calErr error
	if contacts {
		piece := s.cfg.Board.StartIn(a.ID, activity.KindSync, activity.AreaContacts)
		conErr = withArea(cmpErr(discovery, asMail(e.contactsSync().Sync(ctx))), mail.AreaContacts)
		piece.End(endReason(ctx, conErr), 0, 0)
		if s.hasContacts(a) || discovery != nil {
			s.note(ctx, a.ID, mail.AreaContacts, conErr)
		} else {
			// Contacts off, or none: a failure of theirs is past.
			s.notePast(a.ID, mail.AreaContacts, a.CardDAV != "" && a.CardDAVOff)
		}
	}
	if calendars {
		piece := s.cfg.Board.StartIn(a.ID, activity.KindSync, activity.AreaCalendar)
		calErr = withArea(cmpErr(discovery, asMail(e.calendarSync().Sync(ctx))), mail.AreaCalendar)
		if s.hasCalendars(a) || discovery != nil {
			s.note(ctx, a.ID, mail.AreaCalendar, calErr)
		} else {
			s.notePast(a.ID, mail.AreaCalendar, a.CalDAV != "" && a.CalDAVOff)
		}
		// Invitations that came in before the calendars were listed go in now, and their copies
		// to the server with them.
		taken := s.mark(ctx)
		if err := cal.RetakeInvitations(ctx, 0, true); err != nil {
			s.log.Info("invitations", "account", string(a.ID), "code", code(asMail(err)))
		}
		s.sendTaken(ctx, a.ID, e, taken)
		piece.End(endReason(ctx, calErr), 0, 0)
	}
	s.tell(ctx, a.ID, before)
	return cmpErr(conErr, calErr, discovery)
}

// endReason is why a piece of work ended, for its log line: done, stopped, or the failure's code.
func endReason(ctx context.Context, err error) string {
	switch {
	case ctx.Err() != nil:
		return "stopped"
	case err != nil:
		return code(err)
	}
	return "done"
}

// Changes sends the account's queued contact and calendar changes.
func (s *Service) Changes(ctx context.Context, given model.Account) error {
	ctx = model.BackgroundOf(ctx)
	a, ok := s.present(ctx, given)
	if !ok {
		return nil
	}
	e := s.syncersFor(a)
	before := s.snapshot(ctx)
	var conErr, calErr error
	// A part held for the owner waits: its changes stay queued.
	if !s.isHeld(a.ID, mail.AreaContacts) {
		conErr = withArea(asMail(e.contactsSync().RunChanges(ctx)), mail.AreaContacts)
		if ctx.Err() == nil {
			s.noteChange(a.ID, mail.AreaContacts, conErr)
		}
	}
	if !s.isHeld(a.ID, mail.AreaCalendar) {
		calErr = withArea(asMail(e.calendarSync().RunChanges(ctx)), mail.AreaCalendar)
		if ctx.Err() == nil {
			s.noteChange(a.ID, mail.AreaCalendar, calErr)
		}
	}
	s.tell(ctx, a.ID, before)
	return cmpErr(conErr, calErr)
}

// Queued takes in what a queued change brought (an invitation moved out of Junk goes in the
// calendar with the move), and moves the reminders at once: an edit made offline moves its
// reminder now, not once the server has answered.
func (s *Service) Queued(ctx context.Context, given model.Account) {
	ctx = model.BackgroundOf(ctx)
	a := s.stored(ctx, given)
	e := s.syncersFor(a)
	before := s.snapshot(ctx)
	taken := s.mark(ctx)
	if err := e.cal.RetakeInvitations(ctx, 0, false); err != nil {
		s.log.Info("invitations", "account", string(a.ID), "code", code(asMail(err)))
	}
	s.sendTaken(ctx, a.ID, e, taken)
	s.tell(ctx, a.ID, before)
	s.Replan(ctx)
}

// Fetched hands the messages' bodies to the calendar's intake. True when one says the server's
// calendars are ahead of what is held (a guest's answer to the owner's own meeting the server
// took, an invitation waiting for the server's copy): the caller syncs them (RefreshCalendars).
func (s *Service) Fetched(ctx context.Context, given model.Account, ids []model.MessageID) bool {
	a := s.stored(ctx, given)
	e := s.syncersFor(a)
	before := s.snapshot(ctx)
	taken := s.mark(ctx)
	behind, err := e.cal.TakeInvitations(ctx, ids)
	if err != nil {
		s.log.Info("invitations", "account", string(a.ID), "code", code(asMail(err)))
	}
	s.sendTaken(ctx, a.ID, e, taken)
	s.tell(ctx, a.ID, before)
	s.Replan(ctx)
	return behind
}

// RefreshCalendars is Refresh of the account's calendars alone, left alone while held.
func (s *Service) RefreshCalendars(ctx context.Context, given model.Account) error {
	ctx = model.BackgroundOf(ctx)
	return s.refreshParts(ctx, given, !s.isHeld(given.ID, mail.AreaCalendar), false)
}

// Release lifts every hold of the account's calendars and contacts: the owner acted on the
// accounts (an edit, a password, a sign-in), so the next sync asks their servers again.
func (s *Service) Release(id model.AccountID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.held, id)
}

// isHeld is whether the account's part (AreaCalendar or AreaContacts) waits for the owner.
func (s *Service) isHeld(id model.AccountID, area string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.held[id][area]
}

// RefreshShared fetches the subscribed calendars not fetched within calendar.SubscriptionInterval.
func (s *Service) RefreshShared(ctx context.Context) { s.RefreshSubscriptions(ctx, false) }

// RefreshSubscriptions fetches the subscribed calendars: every one when forced (the owner asked),
// else those not fetched within calendar.SubscriptionInterval.
func (s *Service) RefreshSubscriptions(ctx context.Context, force bool) {
	ctx = model.BackgroundOf(ctx)
	before := s.snapshot(ctx)
	s.subs.RefreshAll(ctx, force)
	s.tellEvents(ctx, "", before)
}

// Tick lays the events out again when the day has changed since they last were (the window moves
// with it), or the system's zone is no longer the one they were laid out in (a move nobody told
// of: floating events follow it all the same); then the reminders follow.
func (s *Service) Tick(ctx context.Context) {
	ctx = model.BackgroundOf(ctx)
	if s.layOutIfNewDay(ctx) {
		s.Replan(ctx)
	}
}

// DayChanged is the system's word that the day or the zone changed: the events are laid out
// again if either did, and the reminders follow. Nothing is fetched.
func (s *Service) DayChanged(ctx context.Context) {
	ctx = model.BackgroundOf(ctx)
	s.layOutIfNewDay(ctx)
	s.Replan(ctx)
}

// ZoneChanged is an app's word that the system is now in zone, which the engine cannot read where
// the app runs (the phone): from now on the events, days and reminders are in it rather than in
// Config.Zone's, and the events are laid out again for it, as DayChanged does. It lasts while the
// service does: the app says it again at every start.
func (s *Service) ZoneChanged(ctx context.Context, zone *time.Location) {
	ctx = model.BackgroundOf(ctx)
	if zone == nil {
		return
	}
	s.zone.Store(zone)
	s.DayChanged(ctx)
}

// Replan hands the system the reminders of the next two weeks, on the service's own goroutine:
// it returns at once, the system's answers awaited there (SettleReminders waits for them).
func (s *Service) Replan(ctx context.Context) {
	ctx = model.BackgroundOf(ctx)
	if ctx.Err() != nil {
		return
	}
	s.ask(false)
}

// RemindersAgain hands the system every planned reminder again (the phone shows them
// differently now), as Replan does, beside the caller.
func (s *Service) RemindersAgain(ctx context.Context) {
	ctx = model.BackgroundOf(ctx)
	if ctx.Err() != nil {
		return
	}
	s.ask(true)
}

// Gone forgets an account no longer synced; its syncers do nothing more.
func (s *Service) Gone(id model.AccountID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.syncers[id]; ok {
		e.retire(true, true)
	}
	delete(s.syncers, id)
	delete(s.looked, id)
	delete(s.parts, id)
	delete(s.held, id)
}

// Failing is the account's contacts, else its calendar, when their last sync failed, and the
// failure's code; both "" when neither is failing.
func (s *Service) Failing(id model.AccountID) (area, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, area := range []string{mail.AreaContacts, mail.AreaCalendar} {
		if code := s.parts[id][area]; code != "" {
			return area, code
		}
	}
	return "", ""
}

// notePast notes the account's part (AreaContacts or AreaCalendar) synced no more (turned off, or
// its address gone): a failure of its is past, and the journal says so (ok) when the part was
// failing or is turned off by the owner, so the old failure is not shown for days after.
func (s *Service) notePast(id model.AccountID, area string, turnedOff bool) {
	s.mu.Lock()
	failing := s.parts[id][area] != ""
	s.mu.Unlock()
	s.notePart(id, area, nil)
	if s.cfg.Journal != nil && (failing || turnedOff) {
		s.cfg.Journal.NoteSync(id, area, "", model.FailureNone)
	}
}

// notePart keeps how the account's part (AreaContacts or AreaCalendar) last synced: a failure's
// code, or none once it worked. A sync cut short (cancelled) says nothing either way.
func (s *Service) notePart(id model.AccountID, area string, err error) {
	c := code(err)
	if c == "cancelled" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c == "" {
		delete(s.parts[id], area)
		return
	}
	if s.parts[id] == nil {
		s.parts[id] = map[string]string{}
	}
	s.parts[id][area] = c
}

// layOutIfNewDay lays every event out again for today's window and the system's zone, unless the
// store says that is what they were last laid out for (a new start the same day leaves them);
// whether it did. A failure lays out nothing, and the next tick tries again.
func (s *Service) layOutIfNewDay(ctx context.Context) bool {
	zone, now := s.cfg.Zone(), s.cfg.Now()
	today := calendar.Day(now, zone)
	day, laidZone, err := s.cfg.Store.LaidOut(ctx)
	if err != nil || (day == today && laidZone == zone.String()) {
		return false
	}
	if err := s.cfg.Store.ReexpandAll(ctx, calendar.Window(now, zone), today); err != nil {
		s.log.Warn("lay out", "err", err.Error())
		return false
	}
	return true
}

// stored is the account as the store has it now (a discovery may have filled in an address since
// the mail coordinator last read it), else as given.
func (s *Service) stored(ctx context.Context, given model.Account) model.Account {
	if a, err := s.cfg.Store.Account(ctx, given.ID); err == nil {
		return a
	}
	return given
}

// present is the account as the store has it now, else as given; false when the store says it
// is no longer there (removed while its turn came): its work ends there.
func (s *Service) present(ctx context.Context, given model.Account) (model.Account, bool) {
	a, err := s.cfg.Store.Account(ctx, given.ID)
	if errors.Is(err, store.ErrNoSuchAccount) {
		return given, false
	}
	if err != nil {
		return given, true
	}
	return a, true
}

// lookAgainAfter is how long after a lookup that got no answer it is made again: each is made
// before the account's DAV sync, and may wait on hosts that do not answer.
const lookAgainAfter = 5 * time.Minute

// lookup is one account's DAV lookup in this process: settled (or under way), or else when it was
// last made and got no answer.
type lookup struct {
	settled bool
	at      time.Time
}

// discover looks for the account's CalDAV and CardDAV addresses, once per process, where it has
// neither a confirmed nor a found one and did not turn the service off (accounts.LookForDAV). What
// is found is saved; a save that fails is looked for again next time, and a lookup that got no
// answer (the network down, the refresh cut short) at the first refresh lookAgainAfter later.
func (s *Service) discover(ctx context.Context, a model.Account) (model.Account, error) {
	if s.cfg.Accounts == nil {
		return a, nil
	}
	now := s.cfg.Now()
	s.mu.Lock()
	if l, ok := s.looked[a.ID]; ok && (l.settled || now.Sub(l.at) < lookAgainAfter) {
		s.mu.Unlock()
		return a, nil
	}
	s.looked[a.ID] = lookup{settled: true}
	s.mu.Unlock()
	found, settled := s.cfg.Accounts.LookForDAV(ctx, a)
	if !settled {
		s.mu.Lock()
		s.looked[a.ID] = lookup{at: now}
		s.mu.Unlock()
	}
	if found.CalDAV == a.CalDAV && found.CalDAVUnconfirmed == a.CalDAVUnconfirmed &&
		found.CardDAV == a.CardDAV && found.CardDAVUnconfirmed == a.CardDAVUnconfirmed {
		return a, nil
	}
	// Only what is still empty is filled in, in the account as it is: the owner may have set an
	// address meanwhile, or removed the account.
	var current model.Account
	err := s.cfg.Store.ChangeAccount(ctx, a.ID, func(c model.Account) (model.Account, error) {
		if c.CalDAV == "" && c.CalDAVUnconfirmed == "" && !c.CalDAVOff {
			c.CalDAV, c.CalDAVUnconfirmed = found.CalDAV, found.CalDAVUnconfirmed
		}
		if c.CardDAV == "" && c.CardDAVUnconfirmed == "" && !c.CardDAVOff {
			c.CardDAV, c.CardDAVUnconfirmed = found.CardDAV, found.CardDAVUnconfirmed
		}
		current = c
		return c, nil
	})
	if err != nil {
		s.mu.Lock()
		delete(s.looked, a.ID)
		s.mu.Unlock()
		return a, &mail.SyncError{Kind: mail.KindStore, Err: err}
	}
	return current, nil
}

// syncersFor is the account's syncers, each made anew when what it syncs by changed (sharing the
// account's turn). An account over Graph whose provider has no Graph address here gets none: its
// CalDAV and CardDAV syncers sync nothing for it. It is a copy taken under s.mu: Gone may let the
// entry's syncers go meanwhile, and a copy's retired syncers then do nothing more.
func (s *Service) syncersFor(a model.Account) syncers {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.syncers[a.ID]
	if e == nil {
		e = &syncers{}
		s.syncers[a.ID] = e
	}
	lock := s.cfg.Locks.For(a.ID)
	base := s.cfg.GraphBases[a.Provider]
	if e.cal == nil || !sameCalendars(e.calAccount, a) {
		e.retire(true, false)
		e.calAccount = a
		e.cal = calendar.NewSyncer(calendar.Config{Account: a, Store: s.cfg.Store, Accounts: s.cfg.Accounts,
			Lock: lock, HTTP: s.cfg.HTTP, Now: s.cfg.Now, Zone: s.cfg.Zone, Wording: s.cfg.Wording, Log: s.log,
			Refused: func(err error) { s.noteChange(a.ID, mail.AreaCalendar, asMail(err)) }})
		if a.CalendarVia == model.CalendarViaGraph && base != "" {
			e.graphCal = calendar.NewGraphSyncer(calendar.GraphConfig{Account: a, Store: s.cfg.Store, Accounts: s.cfg.Accounts,
				Base: base, Lock: lock, HTTP: s.cfg.HTTP, Now: s.cfg.Now, Zone: s.cfg.Zone})
		}
	}
	if e.con == nil || !sameContacts(e.conAccount, a) {
		e.retire(false, true)
		e.conAccount = a
		e.con = contacts.NewSyncer(contacts.Config{Account: a, Store: s.cfg.Store, Accounts: s.cfg.Accounts,
			Lock: lock, HTTP: s.cfg.HTTP, Now: s.cfg.Now,
			Refused: func(err error) { s.noteChange(a.ID, mail.AreaContacts, asMail(err)) }})
		if a.ContactsVia == model.ContactsViaGraph && base != "" {
			e.graphCon = contacts.NewGraphSyncer(contacts.GraphConfig{Account: a, Store: s.cfg.Store, Accounts: s.cfg.Accounts,
				Base: base, Lock: lock, HTTP: s.cfg.HTTP})
		}
	}
	return *e
}

// retire stops the calendar's syncers, the contacts', or both.
func (e *syncers) retire(cal, con bool) {
	if cal {
		if e.cal != nil {
			e.cal.Retire()
		}
		if e.graphCal != nil {
			e.graphCal.Retire()
		}
		e.cal, e.graphCal = nil, nil
	}
	if con {
		if e.con != nil {
			e.con.Retire()
		}
		if e.graphCon != nil {
			e.graphCon.Retire()
		}
		e.con, e.graphCon = nil, nil
	}
}

// FetchContactPhoto reads a contact's photo from a server that keeps photos apart (Graph): the
// owner opened its card. Nothing is said when it cannot be read.
func (s *Service) FetchContactPhoto(ctx context.Context, id model.ContactID) {
	ctx = model.BackgroundOf(ctx)
	c, ok, err := s.cfg.Store.Contact(ctx, id)
	if err != nil || !ok {
		return
	}
	a, err := s.cfg.Store.Account(ctx, c.AccountID)
	if err != nil {
		return
	}
	if g := s.syncersFor(a).graphCon; g != nil {
		g.FetchPhoto(ctx, id)
	}
}

func sameCalendars(a, b model.Account) bool {
	return a.CalDAV == b.CalDAV && a.CalDAVOff == b.CalDAVOff && a.CalendarVia == b.CalendarVia && sameLogin(a, b)
}

func sameContacts(a, b model.Account) bool {
	return a.CardDAV == b.CardDAV && a.CardDAVOff == b.CardDAVOff && a.ContactsVia == b.ContactsVia && sameLogin(a, b)
}

// sameLogin: the same sign-in, login, address and mail hosts (the hosts a DAV password may go to).
func sameLogin(a, b model.Account) bool {
	return a.Auth == b.Auth && a.Provider == b.Provider && a.User == b.User && a.Email == b.Email &&
		a.IMAP.Host == b.IMAP.Host && a.SMTP.Host == b.SMTP.Host
}

// hasCalendars and hasContacts: the account's calendars or contacts are synced here, over DAV
// or over Graph.
func (s *Service) hasCalendars(a model.Account) bool {
	if a.CalendarVia == model.CalendarViaGraph {
		return s.cfg.GraphBases[a.Provider] != ""
	}
	return a.CalDAV != "" && !a.CalDAVOff
}

func (s *Service) hasContacts(a model.Account) bool {
	if a.ContactsVia == model.ContactsViaGraph {
		return s.cfg.GraphBases[a.Provider] != ""
	}
	return a.CardDAV != "" && !a.CardDAVOff
}

// note notes one sync of the account's part, kept for Failing and in the journal, by its code
// ("" when it worked); a sync cut short (an ended ctx, a cancelled turn) notes nothing.
func (s *Service) note(ctx context.Context, id model.AccountID, kind string, err error) {
	if ctx.Err() != nil || code(err) == "cancelled" {
		return
	}
	s.notePart(id, kind, err)
	class := failure.Of(err)
	if class == model.FailureSignIn || class == model.FailureOwner && unsafeConnection(err) {
		// Asked again on a timer it would only refuse again (and a password tried again and again
		// can get the account blocked): held until the owner acts. A failure of one collection (a
		// shared calendar answering 403, one redirected off the trusted hosts) is that
		// collection's: noted, and the others go on syncing.
		s.mu.Lock()
		if s.held[id] == nil {
			s.held[id] = map[string]bool{}
		}
		s.held[id][kind] = true
		s.mu.Unlock()
	}
	if s.cfg.Journal != nil {
		s.cfg.Journal.NoteSync(id, kind, code(err), class)
	}
}

// unsafeConnection is a DAV server or Graph, or the sign-in server behind them, that cannot be
// reached safely (a certificate that does not verify, plain http): every collection of the part
// would meet it, and trying again sends nothing safer.
func unsafeConnection(err error) bool {
	var de *dav.Error
	if errors.As(err, &de) {
		return de.Kind == dav.KindCertificate || de.Kind == dav.KindPlainRefused
	}
	var ge *graph.Error
	if errors.As(err, &ge) {
		return ge.Kind == graph.KindCertificate || ge.Kind == graph.KindPlainRefused
	}
	return errors.Is(err, oauth.ErrCertificate)
}

// noteChange notes in the journal a failure sending the account's part's queued changes (a change
// the server refused and that is given up, or the queue stopped), by its code; a success or a send
// cut short notes nothing, the part's next sync noting how it stands.
func (s *Service) noteChange(id model.AccountID, area string, err error) {
	c := code(err)
	if s.cfg.Journal == nil || c == "" || c == "cancelled" {
		return
	}
	s.cfg.Journal.NoteSync(id, area, c, failure.Of(err))
}

// withArea is err, a failure of the account's area, with that area named.
func withArea(err error, area string) error {
	var se *mail.SyncError
	if !errors.As(err, &se) || se.Area != "" {
		return err
	}
	named := *se
	named.Area = area
	return &named
}

// asMail is a calendar's or the contacts' failure as the mail coordinator records it.
func asMail(err error) error {
	if err == nil {
		return nil
	}
	var cal *calendar.SyncError
	if errors.As(err, &cal) {
		return &mail.SyncError{Kind: mailKind(cal.Kind == calendar.KindDAV || cal.Kind == calendar.KindGraph, cal.Kind == calendar.KindNoPassword,
			cal.Kind == calendar.KindNeedsSignIn, cal.Kind == calendar.KindSecrets, cal.Kind == calendar.KindCancelled), Err: err, Area: mail.AreaCalendar}
	}
	var con *contacts.SyncError
	if errors.As(err, &con) {
		return &mail.SyncError{Kind: mailKind(con.Kind == contacts.KindDAV || con.Kind == contacts.KindGraph, con.Kind == contacts.KindNoPassword,
			con.Kind == contacts.KindNeedsSignIn, con.Kind == contacts.KindSecrets, con.Kind == contacts.KindCancelled), Err: err, Area: mail.AreaContacts}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &mail.SyncError{Kind: mail.KindCancelled, Err: err}
	}
	return &mail.SyncError{Kind: mail.KindStore, Err: err}
}

func mailKind(isDAV, noPassword, needsSignIn, secrets, cancelled bool) mail.ErrorKind {
	switch {
	case isDAV:
		return mail.KindDAV
	case noPassword:
		return mail.KindNoPassword
	case needsSignIn:
		return mail.KindNeedsSignIn
	case secrets:
		return mail.KindSecrets
	case cancelled:
		return mail.KindCancelled
	}
	return mail.KindStore
}

func code(err error) string {
	var se *mail.SyncError
	if errors.As(err, &se) {
		return se.Code()
	}
	return ""
}

// cmpErr is the first error that is not nil.
func cmpErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// snapshot is where the events and contacts stood, to tell what a step changed since; nil when
// that could not be read (then nothing is told).
type snapshot *int64

// mark is where the events and contacts stand now.
func (s *Service) mark(ctx context.Context) snapshot {
	mark, err := s.cfg.Store.StampMark(ctx)
	if err != nil {
		return nil
	}
	return &mark
}

func (s *Service) snapshot(ctx context.Context) snapshot {
	if s.cfg.Events == nil {
		return nil
	}
	return s.mark(ctx)
}

// sendTaken sends the calendar's queued changes when the intake changed the account's events
// since before: what an invitation put in the calendar (the account's copy of the meeting, an
// organiser's update) reaches the server now, not with the next sync.
func (s *Service) sendTaken(ctx context.Context, id model.AccountID, e syncers, before snapshot) {
	if before == nil {
		return
	}
	changed, err := s.cfg.Store.EventsChangedSince(ctx, id, *before)
	if err != nil || !changed.Any() {
		return
	}
	if err := e.calendarSync().RunChanges(ctx); err != nil {
		s.log.Info("invitations sent", "account", string(id), "code", code(asMail(err)))
	}
}

// tell tells what changed in the account's events and contacts since before.
func (s *Service) tell(ctx context.Context, id model.AccountID, before snapshot) {
	if s.cfg.Events == nil || before == nil {
		return
	}
	s.tellEvents(ctx, id, before)
	if c, err := s.cfg.Store.ContactsChangedSince(context.WithoutCancel(ctx), id, *before); err == nil && c.Any() {
		s.cfg.Events.Contacts(id, c.Added, c.Changed, c.Removed)
	}
}

func (s *Service) tellEvents(ctx context.Context, id model.AccountID, before snapshot) {
	if s.cfg.Events == nil || before == nil {
		return
	}
	c, err := s.cfg.Store.EventsChangedSince(context.WithoutCancel(ctx), id, *before)
	if err != nil || !c.Any() {
		return
	}
	calendars := slices.Collect(maps.Values(c.Calendars))
	slices.Sort(calendars)
	s.cfg.Events.Calendar(id, c.Added, c.Changed, c.Removed, slices.Compact(calendars))
}
