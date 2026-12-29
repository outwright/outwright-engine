// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/store"
)

// What the calendar and contact commands ask: reading and changing events and contacts as the app
// does, each change made here at once and queued for its server. No store error crosses: each is
// one of these.
var (
	// ErrNotFound: no such event, calendar, contact or address book.
	ErrNotFound = errors.New("davsync: no such event, calendar, contact or address book")
	// ErrNotEditable: not the owner's to change this way (an invitation's details, a meeting's
	// answer when the owner organises it, a read-only or subscribed calendar or book).
	ErrNotEditable = errors.New("davsync: not the owner's to change")
	// ErrNoService: the account keeps no calendars or no contacts here.
	ErrNoService = errors.New("davsync: the account keeps no calendars or contacts here")
	// ErrUnreadable: the held copy cannot be read, so it is not changed.
	ErrUnreadable = errors.New("davsync: the held copy cannot be read")
	// ErrWouldSend: the answer was to go without a reply, and the server sends one whatever the
	// engine writes (RFC 6638 › 3.2.2.1).
	ErrWouldSend = errors.New("davsync: the server sends the answer itself")
	// ErrNoDrafts: the account has no Drafts folder, where an answer's reply mail waits to be sent.
	ErrNoDrafts = errors.New("davsync: the account has no Drafts folder")
	// ErrBadAddress: a subscription's address is not HTTPS (or webcal) with a host.
	ErrBadAddress = errors.New("davsync: not an https or webcal address")
	// ErrNoSecrets: the secret store is not here, so a subscription's address cannot be kept.
	ErrNoSecrets = errors.New("davsync: no secret store")
)

// requestErr is a store's error as the commands are told it.
func requestErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrNoSuchEvent), errors.Is(err, store.ErrNoSuchCalendar), errors.Is(err, store.ErrNoSuchContact),
		errors.Is(err, store.ErrNoSuchAddressBook), errors.Is(err, store.ErrNoSuchAccount), errors.Is(err, store.ErrAccountOff):
		return ErrNotFound
	case errors.Is(err, store.ErrReadOnly), errors.Is(err, store.ErrReadOnlyAddressBook):
		return ErrNotEditable
	case errors.Is(err, store.ErrNoCalDAV), errors.Is(err, store.ErrNoCardDAV):
		return ErrNoService
	case errors.Is(err, store.ErrUnreadableEvent), errors.Is(err, store.ErrUnreadableContact):
		return ErrUnreadable
	}
	return err
}

// Now is the service's clock.
func (s *Service) Now() time.Time { return s.cfg.Now() }

// Zone is the system's zone now, which a day without a time is read in.
func (s *Service) Zone() *time.Location { return s.cfg.Zone() }

// Calendars is every account's calendars in the owner's order of accounts, then the subscribed
// ones (of no account).
func (s *Service) Calendars(ctx context.Context) ([]model.CalendarInfo, error) {
	all, err := s.cfg.Store.AllCalendars(ctx)
	return all, requestErr(err)
}

// Calendar is one calendar; ErrNotFound for none.
func (s *Service) Calendar(ctx context.Context, id model.CalendarID) (model.CalendarInfo, error) {
	all, err := s.Calendars(ctx)
	if err != nil {
		return model.CalendarInfo{}, err
	}
	i := slices.IndexFunc(all, func(c model.CalendarInfo) bool { return c.ID == id })
	if i < 0 {
		return model.CalendarInfo{}, ErrNotFound
	}
	return all[i], nil
}

// DefaultCalendar is the calendar new events go in: the owner's chosen one, else the first
// writable calendar of an account; ErrNotFound when there is none.
func (s *Service) DefaultCalendar(ctx context.Context) (model.CalendarInfo, error) {
	c, ok, err := s.cfg.Store.DefaultCalendar(ctx)
	if err != nil {
		return model.CalendarInfo{}, requestErr(err)
	}
	if ok {
		return c, nil
	}
	all, err := s.Calendars(ctx)
	if err != nil {
		return model.CalendarInfo{}, err
	}
	for _, c := range all {
		if c.AccountID != "" && !c.IsReadOnly {
			return c, nil
		}
	}
	return model.CalendarInfo{}, ErrNotFound
}

// Occurrences is the occurrences overlapping [from, to) of the calendars given (nil for all), as
// the calendar shows them.
func (s *Service) Occurrences(ctx context.Context, from, to time.Time, calendars []model.CalendarID) ([]model.CalendarEvent, error) {
	all, err := s.cfg.Store.Occurrences(ctx, from, to, calendars)
	return all, requestErr(err)
}

// OccurrencesMatching is Occurrences narrowed to those matching the words of text, as
// SearchEvents matches them.
func (s *Service) OccurrencesMatching(ctx context.Context, text string, from, to time.Time, calendars []model.CalendarID) ([]model.CalendarEvent, error) {
	all, err := s.cfg.Store.OccurrencesMatching(ctx, text, from, to, calendars)
	return all, requestErr(err)
}

// Event is one occurrence of an event, the first when occurrence is nil; ErrNotFound for none.
func (s *Service) Event(ctx context.Context, id model.EventID, occurrence *model.EventTime) (model.CalendarEvent, error) {
	e, ok, err := s.cfg.Store.Event(ctx, id, occurrence)
	if err != nil {
		return model.CalendarEvent{}, requestErr(err)
	}
	if !ok {
		return model.CalendarEvent{}, ErrNotFound
	}
	return e, nil
}

// Series is the event as its calendar object holds it, with the owner's edits; ErrNotFound for
// none, ErrUnreadable for one that cannot be read.
func (s *Service) Series(ctx context.Context, id model.EventID) (model.EventSeries, error) {
	series, ok, err := s.cfg.Store.Series(ctx, id)
	switch {
	case err != nil:
		return model.EventSeries{}, requestErr(err)
	case !ok:
		return model.EventSeries{}, ErrNotFound
	}
	return series, nil
}

// CreateEvent makes an event in the calendar, shown at once and queued as a create.
func (s *Service) CreateEvent(ctx context.Context, d model.EventDetails, rule *model.RecurrenceRule, cal model.CalendarID) (model.EventID, error) {
	ctx = ownersOwn(ctx)
	var id model.EventID
	err := s.telling(ctx, s.calendarAccount(ctx, cal), func() error {
		var err error
		id, err = s.cfg.Store.CreateEvent(ctx, d, rule, cal)
		return err
	})
	return id, requestErr(err)
}

// UpdateEvent changes the whole event, or one occurrence of it.
func (s *Service) UpdateEvent(ctx context.Context, id model.EventID, d model.EventDetails, rule *model.RecurrenceRule, scope model.EditScope) error {
	ctx = ownersOwn(ctx)
	return requestErr(s.telling(ctx, s.eventAccount(ctx, id), func() error {
		return s.cfg.Store.UpdateEvent(ctx, id, d, rule, scope)
	}))
}

// DeleteEvent deletes the event, or one occurrence of it.
func (s *Service) DeleteEvent(ctx context.Context, id model.EventID, scope model.EditScope) error {
	ctx = ownersOwn(ctx)
	return requestErr(s.telling(ctx, s.eventAccount(ctx, id), func() error { return s.cfg.Store.DeleteEvent(ctx, id, scope) }))
}

// telling makes the owner's change and tells the clients what it changed in the account's events
// and contacts, as a sync's changes are told: an engine that syncs nothing (the one-shot mode)
// tells its own changes all the same. A change that failed tells nothing.
func (s *Service) telling(ctx context.Context, account *model.AccountID, change func() error) error {
	if account == nil {
		return change()
	}
	before := s.snapshot(ctx)
	if err := change(); err != nil {
		return err
	}
	s.tell(ctx, *account, before)
	return nil
}

// calendarAccount is the account the calendar is of ("" for a subscribed one); nil when it is
// not known, and then nothing is told.
func (s *Service) calendarAccount(ctx context.Context, cal model.CalendarID) *model.AccountID {
	c, err := s.Calendar(ctx, cal)
	if err != nil {
		return nil
	}
	return &c.AccountID
}

// eventAccount is the account the event is of; nil when it is not known.
func (s *Service) eventAccount(ctx context.Context, id model.EventID) *model.AccountID {
	e, ok, err := s.cfg.Store.Event(ctx, id, nil)
	if err != nil || !ok {
		return nil
	}
	return &e.AccountID
}

// contactAccount is the account the contact is of; nil when it is not known.
func (s *Service) contactAccount(ctx context.Context, id model.ContactID) *model.AccountID {
	c, ok, err := s.cfg.Store.Contact(ctx, id)
	if err != nil || !ok {
		return nil
	}
	return &c.AccountID
}

// bookAccount is the account the address book is of; nil when it is not known.
func (s *Service) bookAccount(ctx context.Context, book model.AddressBookID) *model.AccountID {
	books, err := s.AddressBooks(ctx)
	if err != nil {
		return nil
	}
	for _, b := range books {
		if b.ID == book {
			return &b.AccountID
		}
	}
	return nil
}

// CanWithholdReply is whether an answer to the invitation can go without a reply: only where the
// server will not send one (calendar.CanWithholdReply). A Graph account's always can: Graph's
// answer actions take sendResponse false.
func (s *Service) CanWithholdReply(ctx context.Context, e model.CalendarEvent) (bool, error) {
	via, err := s.CalendarVia(ctx, e.AccountID)
	if err != nil {
		return false, err
	}
	if via == model.CalendarViaGraph {
		return true, nil
	}
	copy, err := s.cfg.Store.EventObject(ctx, e.ID)
	if err != nil {
		return false, requestErr(err)
	}
	onServer, err := s.cfg.Store.IsOnServer(ctx, e.ID)
	if err != nil {
		return false, requestErr(err)
	}
	schedules, err := s.cfg.Store.ServerSchedules(ctx, e.AccountID)
	if err != nil {
		return false, requestErr(err)
	}
	return calendar.CanWithholdReply(copy, onServer, schedules), nil
}

// Respond answers an invitation, the whole event or one occurrence, as the app's answer does: a
// reply goes wherever the owner cannot keep it back (the server sends it), and the comment goes
// only with a reply. withhold is the drafts rule's: nothing may be sent, so an answer that would
// send is ErrWouldSend and nothing is done. sent is whether a reply goes.
func (s *Service) Respond(ctx context.Context, id model.EventID, response model.Response, scope model.EditScope, reply bool,
	comment string, withhold bool) (sent bool, err error) {
	ctx = ownersOwn(ctx)
	e, err := s.Event(ctx, id, scope.Occurrence)
	if err != nil {
		return false, err
	}
	withholdable, err := s.CanWithholdReply(ctx, e)
	if err != nil {
		return false, err
	}
	if withhold {
		if !withholdable {
			return false, ErrWouldSend
		}
		reply = false
	}
	sends := reply || !withholdable
	if !sends {
		comment = ""
	}
	if err := s.telling(ctx, &e.AccountID, func() error {
		return s.cfg.Store.Respond(ctx, id, response, scope, sends, comment)
	}); err != nil {
		return false, requestErr(err)
	}
	return sends, nil
}

// Invitation is what the message's invitation is and the event it is about; false for a message
// not read as an invitation.
func (s *Service) Invitation(ctx context.Context, message model.MessageID) (model.InvitationState, bool, error) {
	state, ok, err := s.cfg.Store.Invitation(ctx, message)
	return state, ok, requestErr(err)
}

// RemoveCancelled takes a meeting its organiser called off out of the calendar, here at once and
// on the server through the queue; ErrNotEditable when it is not cancelled or its calendar is
// read-only.
func (s *Service) RemoveCancelled(ctx context.Context, id model.EventID) error {
	ctx = ownersOwn(ctx)
	return requestErr(s.telling(ctx, s.eventAccount(ctx, id), func() error { return s.cfg.Store.RemoveCancelled(ctx, id) }))
}

// RetryReply queues again the owner's answer whose reply mail could not be queued; nothing for an
// event without such a failure. ErrNoDrafts while the account has no Drafts folder.
func (s *Service) RetryReply(ctx context.Context, id model.EventID) error {
	ctx = ownersOwn(ctx)
	err := s.cfg.Store.RetryEventReply(ctx, id)
	if errors.Is(err, store.ErrNoSuchFolder) {
		return ErrNoDrafts
	}
	return requestErr(err)
}

// AddressBooks is every account's address books, in the owner's order of accounts; an account
// turned off on this device lends none.
func (s *Service) AddressBooks(ctx context.Context) ([]model.AddressBook, error) {
	accounts, err := s.cfg.Store.Accounts(ctx)
	if err != nil {
		return nil, requestErr(err)
	}
	off, err := s.cfg.Store.OffAccounts(ctx)
	if err != nil {
		return nil, requestErr(err)
	}
	var out []model.AddressBook
	for _, a := range accounts {
		if off[a.ID] {
			continue
		}
		books, err := s.cfg.Store.AddressBooks(ctx, a.ID)
		if err != nil {
			return nil, requestErr(err)
		}
		out = append(out, books...)
	}
	return out, nil
}

// SearchContacts is the contacts of the books given (nil for all) matching text by name,
// organisation, address or phone digits (store.SearchContacts); text "" is every contact. In the
// order of the names shown, at most limit of them, from the offset'th on.
func (s *Service) SearchContacts(ctx context.Context, text string, books []model.AddressBookID, offset, limit int) ([]model.Contact, error) {
	found, err := s.cfg.Store.SearchContacts(ctx, text, books, offset, limit)
	return found, requestErr(err)
}

// Contact is one contact, unless its delete is queued; ErrNotFound for none.
func (s *Service) Contact(ctx context.Context, id model.ContactID) (model.Contact, error) {
	c, ok, err := s.cfg.Store.Contact(ctx, id)
	if err != nil {
		return model.Contact{}, requestErr(err)
	}
	if !ok {
		return model.Contact{}, ErrNotFound
	}
	shown, err := s.cfg.Store.ContactIsShown(ctx, id)
	if err != nil {
		return model.Contact{}, requestErr(err)
	}
	if !shown {
		return model.Contact{}, ErrNotFound
	}
	return c, nil
}

// CreateContact makes a contact in the book, queued as a create.
func (s *Service) CreateContact(ctx context.Context, d model.ContactDetails, book model.AddressBookID) (model.ContactID, error) {
	ctx = ownersOwn(ctx)
	var id model.ContactID
	err := s.telling(ctx, s.bookAccount(ctx, book), func() error {
		var err error
		id, err = s.cfg.Store.CreateContact(ctx, d, nil, book)
		return err
	})
	return id, requestErr(err)
}

// UpdateContact is the owner's edit of the contact's details; its photo stays.
func (s *Service) UpdateContact(ctx context.Context, id model.ContactID, d model.ContactDetails) error {
	ctx = ownersOwn(ctx)
	return requestErr(s.telling(ctx, s.contactAccount(ctx, id), func() error { return s.cfg.Store.UpdateContact(ctx, id, d) }))
}

// DeleteContact deletes the contact, hidden until its delete is sent.
func (s *Service) DeleteContact(ctx context.Context, id model.ContactID) error {
	ctx = ownersOwn(ctx)
	return requestErr(s.telling(ctx, s.contactAccount(ctx, id), func() error { return s.cfg.Store.DeleteContact(ctx, id) }))
}

// Subscribed is the subscribed calendars, which belong to no account.
func (s *Service) Subscribed(ctx context.Context) ([]model.CalendarSubscription, error) {
	all, err := s.cfg.Store.Subscriptions(ctx)
	return all, requestErr(err)
}

// Subscribe keeps a published calendar's address in the secret store and the subscription in the
// store, then fetches it, as the app's add does. name "" is the feed's own name, else "Calendar";
// color nil is the palette's.
// The address is a secret: it is never kept anywhere else, and no error carries it. A fetch that
// fails is kept with the subscription (its Failure), which stays.
func (s *Service) Subscribe(ctx context.Context, address, name string, color *int) (model.CalendarSubscription, error) {
	ctx = ownersOwn(ctx)
	u, ok := dav.FeedAddress(address)
	if !ok || u.Hostname() == "" {
		return model.CalendarSubscription{}, ErrBadAddress
	}
	secrets := s.secrets()
	if secrets == nil {
		return model.CalendarSubscription{}, ErrNoSecrets
	}
	fromFeed := false
	if name == "" {
		if preview, err := s.subs.Preview(ctx, u); err == nil {
			name, fromFeed = preview.Name, preview.Name != ""
		}
	}
	if name == "" {
		name = "Calendar"
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	key := hex.EncodeToString(b[:])
	if err := secrets.Set(calendar.SubscriptionKey(key), model.NewSecret(u.String())); err != nil {
		return model.CalendarSubscription{}, err
	}
	cal, err := s.cfg.Store.AddFeedSubscription(ctx, key, u.Hostname(), name, fromFeed, color)
	if err != nil {
		_ = secrets.Remove(calendar.SubscriptionKey(key))
		return model.CalendarSubscription{}, requestErr(err)
	}
	before := s.snapshot(ctx)
	_ = s.subs.Refresh(ctx, cal)
	s.tellEvents(ctx, "", before)
	s.Replan(ctx)
	all, err := s.Subscribed(ctx)
	if err != nil {
		return model.CalendarSubscription{}, err
	}
	for _, sub := range all {
		if sub.Calendar.ID == cal {
			return sub, nil
		}
	}
	return model.CalendarSubscription{}, ErrNotFound
}

// Unsubscribe forgets a subscribed calendar's address, then the subscription and its events;
// ErrNotFound when the calendar is not one.
func (s *Service) Unsubscribe(ctx context.Context, cal model.CalendarID) error {
	ctx = ownersOwn(ctx)
	all, err := s.Subscribed(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(all, func(sub model.CalendarSubscription) bool { return sub.Calendar.ID == cal })
	if i < 0 {
		return ErrNotFound
	}
	if secrets := s.secrets(); secrets != nil {
		if err := secrets.Remove(calendar.SubscriptionKey(all[i].Key)); err != nil {
			return err
		}
	}
	before := s.snapshot(ctx)
	if _, _, err := s.cfg.Store.RemoveSubscription(ctx, cal); err != nil {
		return requestErr(err)
	}
	s.tellEvents(ctx, "", before)
	s.Replan(ctx)
	return nil
}

// secrets is where the subscriptions' addresses are kept; nil without an accounts service.
func (s *Service) secrets() platform.Secrets {
	if s.cfg.Accounts == nil {
		return nil
	}
	return s.cfg.Accounts.Secrets
}

// AccountAddress is the account's own address, which a meeting it organises names; ErrNotFound
// for no such account.
func (s *Service) AccountAddress(ctx context.Context, id model.AccountID) (string, error) {
	accounts, err := s.cfg.Store.Accounts(ctx)
	if err != nil {
		return "", requestErr(err)
	}
	for _, a := range accounts {
		if a.ID == id {
			return a.Email, nil
		}
	}
	return "", ErrNotFound
}

// AccountAddresses is every address of the account, lower-cased, its own first;
// ErrNotFound for no such account.
func (s *Service) AccountAddresses(ctx context.Context, id model.AccountID) ([]string, error) {
	accounts, err := s.cfg.Store.Accounts(ctx)
	if err != nil {
		return nil, requestErr(err)
	}
	for _, a := range accounts {
		if a.ID == id {
			return a.OwnEmails(), nil
		}
	}
	return nil, ErrNotFound
}

// CalendarVia is the protocol the account's calendars come over; ErrNotFound for no such account.
func (s *Service) CalendarVia(ctx context.Context, id model.AccountID) (model.CalendarVia, error) {
	accounts, err := s.cfg.Store.Accounts(ctx)
	if err != nil {
		return "", requestErr(err)
	}
	for _, a := range accounts {
		if a.ID == id {
			return a.CalendarVia, nil
		}
	}
	return "", ErrNotFound
}

// RefusedEventCount is how many of the calendar's objects could not be read, and are not shown.
func (s *Service) RefusedEventCount(ctx context.Context, cal model.CalendarID) (int, error) {
	n, err := s.cfg.Store.RefusedEventCount(ctx, cal)
	return n, requestErr(err)
}

// SearchEvents is the events matching text, one occurrence of each, as the calendar shows them
// (store.SearchEvents): no invitation the owner declined. Only the calendars given when there are some.
func (s *Service) SearchEvents(ctx context.Context, text string, limit int, calendars ...model.CalendarID) ([]model.CalendarEvent, error) {
	found, err := s.cfg.Store.SearchEvents(ctx, text, s.Now(), limit, calendars...)
	return found, requestErr(err)
}

// SetOwnReminder is the owner's own reminder on an invitation, or one occurrence of it; nil for
// none. ErrNotEditable for an event that is no invitation in a writable calendar.
func (s *Service) SetOwnReminder(ctx context.Context, id model.EventID, minutes *int, scope model.EditScope) error {
	ctx = ownersOwn(ctx)
	return requestErr(s.cfg.Store.SetOwnReminder(ctx, id, minutes, scope))
}

// DeclineByDeleting declines the invitation, or one occurrence, and takes it out of the
// calendar, as Delete on an invitation does: its reply always goes.
func (s *Service) DeclineByDeleting(ctx context.Context, id model.EventID, scope model.EditScope) error {
	ctx = ownersOwn(ctx)
	return requestErr(s.cfg.Store.DeclineByDeleting(ctx, id, scope))
}

// DiscardFailedChange gives up the owner's change the server refused: the server's version comes
// back, and an event the server never had goes. An event with no such change is left alone.
func (s *Service) DiscardFailedChange(ctx context.Context, id model.EventID) error {
	ctx = ownersOwn(ctx)
	e, err := s.Event(ctx, id, nil)
	if err != nil {
		return err
	}
	if !e.ChangeFailed {
		return nil
	}
	return requestErr(calendar.DiscardFailedChange(ctx, s.cfg.Store, id))
}

// SetDefaultCalendar makes the calendar the one new events go in; ErrNotEditable for a read-only
// or subscribed one.
func (s *Service) SetDefaultCalendar(ctx context.Context, id model.CalendarID) error {
	ctx = ownersOwn(ctx)
	c, err := s.Calendar(ctx, id)
	if err != nil {
		return err
	}
	if c.AccountID == "" || c.IsReadOnly {
		return ErrNotEditable
	}
	return requestErr(s.cfg.Store.SetDefaultCalendar(ctx, id))
}

// PreviewSubscription fetches and reads a published calendar once, keeping nothing: its name and
// how many events it holds. ErrBadAddress for an address that is not https or webcal; a fetch or
// read that fails is a *calendar.SubscriptionError. The address is a secret: no error carries it.
func (s *Service) PreviewSubscription(ctx context.Context, address string) (calendar.SubscriptionPreview, error) {
	u, ok := dav.FeedAddress(address)
	if !ok || u.Hostname() == "" {
		return calendar.SubscriptionPreview{}, ErrBadAddress
	}
	return s.subs.Preview(ctx, u)
}

// UpdateSubscription renames and recolours a subscribed calendar; ErrNotFound when it is not one.
func (s *Service) UpdateSubscription(ctx context.Context, cal model.CalendarID, name string, color int) (model.CalendarSubscription, error) {
	ctx = ownersOwn(ctx)
	if err := s.cfg.Store.UpdateSubscription(ctx, cal, name, color); err != nil {
		return model.CalendarSubscription{}, requestErr(err)
	}
	all, err := s.Subscribed(ctx)
	if err != nil {
		return model.CalendarSubscription{}, err
	}
	for _, sub := range all {
		if sub.Calendar.ID == cal {
			return sub, nil
		}
	}
	return model.CalendarSubscription{}, ErrNotFound
}

// CanHold is whether the calendar can hold the rule for a series starting at start: a Graph
// account's only what Graph's patterns say, every other calendar any rule.
func (s *Service) CanHold(ctx context.Context, cal model.CalendarID, rule model.RecurrenceRule, start model.EventTime) (bool, error) {
	c, err := s.Calendar(ctx, cal)
	if err != nil {
		return false, err
	}
	if c.AccountID == "" {
		return true, nil
	}
	via, err := s.CalendarVia(ctx, c.AccountID)
	if err != nil {
		return false, err
	}
	return via != model.CalendarViaGraph || calendar.GraphCanHold(rule, start), nil
}
