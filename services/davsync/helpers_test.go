// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// fixedNow is the Swift tests' clock.
var fixedNow = time.Unix(1_793_966_400, 0).UTC()

func zone(name string) *time.Location {
	z, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return z
}

var stockholm = zone("Europe/Stockholm")

// clock is a clock and a zone the test moves.
type clock struct {
	mu   sync.Mutex
	now  time.Time
	zone *time.Location
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Zone() *time.Location {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.zone
}

func (c *clock) wait(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func (c *clock) advance(days int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.AddDate(0, 0, days)
}

func (c *clock) move(z *time.Location) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.zone = z
}

// events records the calendar and contacts broadcasts.
type events struct {
	mu        sync.Mutex
	calendar  []string
	calendars [][]model.CalendarID
	contacts  []string
}

func (e *events) Calendar(account model.AccountID, added, changed, removed []model.EventID, calendars []model.CalendarID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calendar = append(e.calendar, fmt.Sprintf("%s +%d ~%d -%d", account, len(added), len(changed), len(removed)))
	e.calendars = append(e.calendars, calendars)
}

func (e *events) Contacts(account model.AccountID, added, changed, removed []model.ContactID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.contacts = append(e.contacts, fmt.Sprintf("%s +%d ~%d -%d", account, len(added), len(changed), len(removed)))
}

func (e *events) told() ([]string, []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.calendar), slices.Clone(e.contacts)
}

type harness struct {
	t        testing.TB
	ctx      context.Context
	imap     *imapserver.Server
	caldav   *davserver.CalDAV
	carddav  *davserver.CardDAV
	store    *store.Store
	secrets  *fake.Secrets
	accounts *accounts.Service
	account  model.Account
	clock    *clock
	notifier *fake.Notifier
	events   *events
	locks    *accounts.Locks
	path     string
	// services is every service made, whose reminders reminders waits for.
	services []*Service
}

type options struct {
	noCalDAV, noCardDAV bool
}

func newHarness(t testing.TB, o ...options) *harness {
	t.Helper()
	var opts options
	if len(o) > 0 {
		opts = o[0]
	}
	h := &harness{t: t, ctx: context.Background(), imap: imapserver.Start(t, imapserver.Options{}),
		caldav: davserver.StartCalDAV(t, davserver.Options{}), carddav: davserver.StartCardDAV(t, davserver.Options{}),
		secrets: &fake.Secrets{}, clock: &clock{now: fixedNow, zone: stockholm}, notifier: &fake.Notifier{}, events: &events{},
		locks: &accounts.Locks{}}
	smtp := smtpserver.Start(t, smtpserver.Options{})
	h.path = filepath.Join(t.TempDir(), "engine.db")
	st, err := store.Open(h.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h.store = st
	plain := string(lineconn.PlainLoopbackOnly)
	h.account = model.NewAccount(model.NewAccountID(), imapserver.User,
		model.Endpoint{Host: h.imap.Host(), Port: h.imap.Port(), Security: plain},
		model.Endpoint{Host: smtp.Host(), Port: smtp.Port(), Security: plain})
	h.account.DisplayName = "Göran"
	if !opts.noCalDAV {
		h.account.CalDAV = h.caldav.URL("/").String()
	}
	if !opts.noCardDAV {
		h.account.CardDAV = h.carddav.URL("/").String()
	}
	h.must(st.SaveAccount(h.ctx, h.account))
	h.must(h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret(imapserver.Password)))
	h.accounts = &accounts.Service{Store: st, Secrets: h.secrets, Providers: accounts.NewRegistry(accounts.Standard{}),
		Probe: func(context.Context, *url.URL) (*url.URL, bool, bool) { return nil, false, true },
		// No offer of a sign-in by OAuth is looked for on the network.
		LookupOAuth: func(context.Context, string, accounts.Discovery, string, string, string, bool) (accounts.OAuthOffer, bool) {
			return accounts.OAuthOffer{}, false
		}}
	return h
}

func (h *harness) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

// service is this package over the harness, with the harness's clock, zone and notifier.
func (h *harness) service() *Service {
	s := New(Config{Store: h.store, Accounts: h.accounts, Locks: h.locks, Notifier: h.notifier, Events: h.events,
		Now: h.clock.Now, Zone: h.clock.Zone})
	h.services = append(h.services, s)
	h.t.Cleanup(func() { _ = s.PauseReminders(context.Background()) })
	return s
}

// coordinator is the mail coordinator with s beside it, not started; its long waits are an hour
// unless a test shortens them.
func (h *harness) coordinator(s *Service, shape ...func(*mail.CoordinatorConfig)) *mail.Coordinator {
	cfg := mail.CoordinatorConfig{Store: h.store, Accounts: h.accounts, Locks: h.locks, Companion: s, Now: h.clock.Now,
		ActionDelay: time.Hour, PollInterval: time.Hour, ClockInterval: time.Hour}
	for _, f := range shape {
		f(&cfg)
	}
	c := mail.NewCoordinator(cfg)
	h.t.Cleanup(c.Stop)
	return c
}

// queueAtOnce has a coordinator send a queue as soon as a change is queued: its other waits never
// end.
func queueAtOnce(cfg *mail.CoordinatorConfig) {
	cfg.After = func(k mail.Pace, _ time.Duration) <-chan time.Time {
		if k != mail.PaceAction {
			return nil
		}
		now := make(chan time.Time, 1)
		now <- time.Time{}
		return now
	}
}

func (h *harness) start(c *mail.Coordinator) {
	h.t.Helper()
	run, cancel := context.WithCancel(h.ctx)
	h.must(c.Start(run))
	h.t.Cleanup(func() {
		cancel()
		c.Wait()
	})
}

func utcText(t time.Time) string { return t.UTC().Format("20060102T150405Z") }

// eventText is a calendar object with one event, an hour long, starting hours after the tests'
// clock.
func eventText(uid, title string, hours float64, rule string, extra ...string) string {
	start := fixedNow.Add(time.Duration(hours * float64(time.Hour)))
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "BEGIN:VEVENT", "UID:" + uid,
		"DTSTAMP:20261101T080000Z", "DTSTART:" + utcText(start), "DTEND:" + utcText(start.Add(time.Hour)), "SUMMARY:" + title}
	if rule != "" {
		lines = append(lines, "RRULE:"+rule)
	}
	lines = append(lines, extra...)
	lines = append(lines, "END:VEVENT", "END:VCALENDAR")
	return strings.Join(lines, "\r\n") + "\r\n"
}

func alarm(trigger string) []string {
	return []string{"BEGIN:VALARM", "ACTION:DISPLAY", "DESCRIPTION:Reminder", "TRIGGER:" + trigger, "END:VALARM"}
}

// reminders is the fake notifier's pending reminders: title and when, by when.
func (h *harness) reminders() []string {
	for _, s := range h.services {
		h.must(s.SettleReminders(h.ctx))
	}
	var out []string
	for _, r := range h.notifier.Pending() {
		out = append(out, r.At.UTC().Format(time.RFC3339)+" "+r.Title)
	}
	slices.Sort(out)
	return out
}

func at(hours float64) string {
	return fixedNow.Add(time.Duration(hours * float64(time.Hour))).UTC().Format(time.RFC3339)
}

func (h *harness) occurrences(from, to time.Time) []model.CalendarEvent {
	h.t.Helper()
	all, err := h.store.Occurrences(h.ctx, from, to, nil)
	h.must(err)
	return all
}

func (h *harness) all() []model.CalendarEvent {
	return h.occurrences(fixedNow.AddDate(0, 0, -400), fixedNow.AddDate(0, 0, 800))
}

func (h *harness) calendarNamed(name string) model.CalendarID {
	h.t.Helper()
	all, err := h.store.Calendars(h.ctx, h.account.ID)
	h.must(err)
	for _, c := range all {
		if c.Name == name {
			return c.ID
		}
	}
	h.t.Fatalf("no calendar %q", name)
	return 0
}

func (h *harness) lunch(cal model.CalendarID) {
	h.t.Helper()
	start := fixedNow.Add(2 * time.Hour)
	_, err := h.store.CreateEvent(h.ctx, model.EventDetails{Title: "Lunch", Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour)),
		Reminder: new(15)}, nil, cal)
	h.must(err)
}

// card is a synthetic vCard 4.0.
func card(uid, given, family string, extra ...string) string {
	lines := append([]string{"BEGIN:VCARD", "VERSION:4.0", "UID:" + uid, "FN:" + given + " " + family, "N:" + family + ";" + given + ";;;"}, extra...)
	return strings.Join(append(lines, "END:VCARD"), "\r\n") + "\r\n"
}

// iMIPMail is a mail carrying ics as its calendar alternative, as iMIP (RFC 6047) sends it.
func iMIPMail(ics, date string) []byte {
	lines := []string{"From: Org <org@example.org>", "To: jk@example.org", "Subject: Invitation: Planning", "Date: " + date,
		"Message-ID: <" + date + "@example.org>", "MIME-Version: 1.0", `Content-Type: multipart/alternative; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "You are invited.", "",
		"--b1", "Content-Type: text/calendar; charset=utf-8; method=REQUEST", "", ics, "--b1--", ""}
	return []byte(strings.Join(lines, "\r\n"))
}

func invite(sequence int, hours float64, stamp string) string {
	start := fixedNow.Add(time.Duration(hours * float64(time.Hour)))
	return strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:REQUEST", "BEGIN:VEVENT",
		"UID:inv1@example.org", "DTSTAMP:" + stamp, fmt.Sprintf("SEQUENCE:%d", sequence), "DTSTART:" + utcText(start),
		"DTEND:" + utcText(start.Add(time.Hour)), "SUMMARY:Planning", "ORGANIZER;CN=Org:mailto:org@example.org",
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:jk@example.org", "END:VEVENT", "END:VCALENDAR"}, "\r\n") + "\r\n"
}

func standing(t *testing.T, c *mail.Coordinator, id model.AccountID) mail.Standing {
	t.Helper()
	s, err := c.SyncStanding(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// journal records each sync's notes.
type journal struct {
	mu      sync.Mutex
	notes   []string
	classes []model.FailureClass
}

func (j *journal) NoteSync(_ model.AccountID, kind, code string, class model.FailureClass) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.notes = append(j.notes, kind+":"+code)
	j.classes = append(j.classes, class)
}

// onServer is whether one of the calendar's objects is the event with the UID.
func onServer(objects map[string]string, uid string) bool {
	for _, ics := range objects {
		if strings.Contains(ics, "UID:"+uid+"\r\n") {
			return true
		}
	}
	return false
}

// ownMeeting is the account's own meeting with bo@example.org as its guest, answering as given.
func ownMeeting(partstat string) string {
	start := fixedNow.Add(24 * time.Hour)
	return strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "BEGIN:VEVENT",
		"UID:own1@example.org", "DTSTAMP:20261101T080000Z", "SEQUENCE:0", "DTSTART:" + utcText(start),
		"DTEND:" + utcText(start.Add(time.Hour)), "SUMMARY:Review", "ORGANIZER:mailto:jk@example.org",
		"ATTENDEE;PARTSTAT=" + partstat + ";RSVP=TRUE:mailto:bo@example.org", "END:VEVENT", "END:VCALENDAR"}, "\r\n") + "\r\n"
}

// guestReply is bo@example.org's answer by mail to the account's own meeting.
func guestReply() []byte {
	start := fixedNow.Add(24 * time.Hour)
	ics := strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:REPLY", "BEGIN:VEVENT",
		"UID:own1@example.org", "DTSTAMP:20261102T080000Z", "SEQUENCE:0", "DTSTART:" + utcText(start),
		"DTEND:" + utcText(start.Add(time.Hour)), "SUMMARY:Review", "ORGANIZER:mailto:jk@example.org",
		"ATTENDEE;PARTSTAT=ACCEPTED:mailto:bo@example.org", "END:VEVENT", "END:VCALENDAR"}, "\r\n") + "\r\n"
	lines := []string{"From: Bo <bo@example.org>", "To: jk@example.org", "Subject: Accepted: Review",
		"Date: Thu, 05 Nov 2026 10:00:00 +0000", "Message-ID: <reply-own1@example.org>", "MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "Accepted.", "",
		"--b1", "Content-Type: text/calendar; charset=utf-8; method=REPLY", "", ics, "--b1--", ""}
	return []byte(strings.Join(lines, "\r\n"))
}

// storedContacts is every contact the store holds that the list shows, read page by page.
func storedContacts(ctx context.Context, st *store.Store) ([]model.Contact, error) {
	var all []model.Contact
	var at store.ContactAt
	for {
		page, next, more, err := st.ContactsAfter(ctx, nil, "", at, 100)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if !more {
			return all, nil
		}
		at = next
	}
}

const graphProvider model.ProviderID = "example-oauth"

type graphTokenProvider struct{ tokens *accounts.Tokens }

func (p graphTokenProvider) ID() model.ProviderID { return graphProvider }

func (p graphTokenProvider) Tokens() accounts.TokenSource { return p.tokens }

// withGraph makes the harness's account an OAuth one whose calendar and contacts are over Graph,
// signed in to a fake token endpoint (nothing held yet: the first sync renews); the fake Graph.
func withGraph(t *testing.T, h *harness) (*graphserver.Server, *oauthserver.Server) {
	t.Helper()
	o := oauthserver.Start(t, oauthserver.Config{})
	client := oauth.Client{Authorize: o.Authorize, Token: o.Token, ClientID: o.ClientID(), Redirect: "http://127.0.0.1:4711/",
		Scopes: []string{"offline_access"}}
	r := oauth.NewRequest()
	signIn, err := client.Exchange(h.ctx, o.IssueCode(oauth.Challenge(r.Verifier), client.Redirect), r.Verifier, client.Scopes)
	h.must(err)
	h.must(h.secrets.Remove(accounts.PasswordKey(h.account.ID)))
	h.must(accounts.KeepSignIn(h.secrets, h.account, signIn))
	tokens := &accounts.Tokens{Secrets: h.secrets,
		Refresher: accounts.OAuthRefresher{Client: client, Scopes: func(accounts.Resource) []string { return client.Scopes }}}
	h.accounts.Providers.Register(graphTokenProvider{tokens: tokens})
	h.account.Auth, h.account.Provider = model.AuthOAuth, graphProvider
	h.account.CalendarVia, h.account.ContactsVia = model.CalendarViaGraph, model.ContactsViaGraph
	h.must(h.store.SaveAccount(h.ctx, h.account))
	// The mail token, then the Graph one (the scripted refresh token is not the fake's own).
	o.Script(oauthserver.Answer("shared-access", "scripted-refresh", 3600), oauthserver.Answer("graph-access", "scripted-refresh", 3600))
	h.imap.AcceptToken("shared-access", "")
	return graphserver.Start(t), o
}

func (h *harness) graphService(base string) *Service {
	return New(Config{Store: h.store, Accounts: h.accounts, Locks: h.locks, Notifier: h.notifier, Events: h.events,
		Now: h.clock.Now, Zone: h.clock.Zone, GraphBases: map[model.ProviderID]string{graphProvider: base}})
}

func (h *harness) contacts() int {
	h.t.Helper()
	all, err := storedContacts(h.ctx, h.store)
	h.must(err)
	return len(all)
}

// deepInvitation is an invitation whose calendar part sits nine multiparts deep: deeper than the
// fake server describes a message's structure, so its sync does not know it for an invitation and
// only its body, fetched ahead, says so. Padded past the sample a sync takes of its text, so it
// does not come whole with its summary.
func deepInvitation(ics, date string) []byte {
	lines := []string{"From: Org <org@example.org>", "To: jk@example.org", "Subject: Invitation: Planning", "Date: " + date,
		"Message-ID: <deep-" + date + "@example.org>", "MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="b0"`, ""}
	const depth = 9
	for i := 1; i < depth; i++ {
		lines = append(lines, "--b"+string(rune('0'+i-1)), `Content-Type: multipart/mixed; boundary="b`+string(rune('0'+i))+`"`, "")
	}
	lines = append(lines, "--b"+string(rune('0'+depth-1)), "Content-Type: text/plain; charset=utf-8", "", "You are invited.", "",
		"--b"+string(rune('0'+depth-1)), "Content-Type: text/calendar; charset=utf-8; method=REQUEST", "", ics)
	for i := depth - 1; i >= 0; i-- {
		lines = append(lines, "--b"+string(rune('0'+i))+"--")
	}
	lines = append(lines, "")
	return []byte(strings.Join(lines, "\r\n") + strings.Repeat("\r\n", 2100))
}

// ownersWrites runs change while fetching ahead writes groups of bodies in a loop, and fails the
// test unless every write change makes is the owner's and the first of them waits for one group at
// most. The reminders s plans on its own goroutine are settled first: their write would wait at the
// gate beside fetching ahead's.
func ownersWrites(h *harness, s *Service, change func()) {
	h.t.Helper()
	h.must(s.SettleReminders(wait.Context(h.t)))
	folders, err := h.store.Folders(h.ctx, h.account.ID)
	h.must(err)
	if len(folders) == 0 {
		h.t.Fatal("no folders")
	}
	ids, err := h.store.UpsertMessages(h.ctx, folders[0].ID, []model.MessageRow{{UID: 90_000, Thread: "ahead",
		From: model.Address{Email: "bo@example.org"}, Subject: "Ahead", Date: fixedNow, InboxClass: model.InboxFocused}})
	h.must(err)
	var mu sync.Mutex
	var seen []store.GateEvent
	// One group of bodies is held in the gate while another waits behind it, until the change's
	// first write waits too: it must go before the waiting group.
	hold := make(chan struct{})
	letGo := sync.OnceFunc(func() { close(hold) })
	defer letGo()
	var holding atomic.Bool
	holding.Store(true)
	h.store.WatchGate(func(e store.GateEvent) {
		mu.Lock()
		seen = append(seen, e)
		mu.Unlock()
		if e.Op == "set bodies" && !e.Leave && holding.CompareAndSwap(true, false) {
			select {
			case <-hold:
			case <-wait.Timeout():
			}
		}
	})
	defer h.store.WatchGate(nil)
	// Fetching ahead stops however the test ends, so a failure leaves nothing writing.
	var stop atomic.Bool
	defer stop.Store(true)
	var ahead sync.WaitGroup
	for range 2 {
		ahead.Go(func() {
			for !stop.Load() {
				_ = h.store.SetBodies(h.ctx, []store.BodyWrite{{ID: ids[0], Raw: []byte("Subject: a\r\n\r\nahead\r\n"),
					Facts: store.BodyFacts{IndexText: "ahead"}}})
			}
		})
	}
	wait.Until(h.t, "a group held in the gate and another waiting", func() bool { return !holding.Load() && h.store.GateWaiters() == 1 })
	mu.Lock()
	asked := len(seen) - 1
	mu.Unlock()
	changed := make(chan struct{})
	go func() {
		defer close(changed)
		change()
	}()
	wait.Until(h.t, "the change's first write waiting at the gate", h.store.OwnerWaiting)
	letGo()
	wait.Recv(h.t, "the change's end", changed)
	stop.Store(true)
	wait.Returns(h.t, "fetching ahead stopped", ahead.Wait)
	mu.Lock()
	defer mu.Unlock()
	groups, owners := 0, 0
	for _, e := range seen[asked:] {
		switch {
		case e.Leave:
		case e.Op == "set bodies":
			if owners == 0 {
				groups++
			}
		default:
			owners++
			if !e.First {
				h.t.Errorf("a write of the change (%q) was not the owner's", e.Op)
			}
		}
	}
	if owners == 0 {
		h.t.Error("the change wrote nothing")
	}
	if groups > 1 {
		h.t.Errorf("the change waited for %d groups of fetching ahead, want 1 at most", groups)
	}
}

// An event the owner makes is written as the owner's, before the next group of fetching ahead.

// listContacts is every contact the Contacts tab's list holds, read page by page.
func listContacts(ctx context.Context, s *Service, books []model.AddressBookID, text string) ([]model.Contact, error) {
	var all []model.Contact
	var at ContactPlace
	for {
		page, next, more, err := s.ListContactsAfter(ctx, books, text, at, 100)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if !more {
			return all, nil
		}
		at = next
	}
}

func pngPhoto(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
