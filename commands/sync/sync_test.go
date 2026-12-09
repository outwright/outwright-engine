// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package sync_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	synccmd "github.com/outwright/outwright-engine/commands/sync"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

var ctx = context.Background()

// nobody is a sink no one listens on.
type nobody struct{}

func (nobody) Progress(string) {}
func (nobody) Ask(context.Context, protocol.Ask) (protocol.Answer, error) {
	return protocol.Answer{}, errors.New("nobody to ask")
}

// server is one fake IMAP and SMTP server, with an Archive beside the Inbox.
type server struct {
	imap *imapserver.Server
	smtp *smtpserver.Server
}

func newServer(t *testing.T) server {
	t.Helper()
	s := server{imap: imapserver.Start(t, imapserver.Options{}), smtp: smtpserver.Start(t, smtpserver.Options{})}
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Archive", `\Archive`}} {
		s.imap.AddFolder(folder[0], folder[1])
	}
	return s
}

type fixture struct {
	t        *testing.T
	env      *mailtest.Env
	registry *commands.Registry
}

func newFixture(t *testing.T, o mailtest.Options) *fixture {
	t.Helper()
	f := &fixture{t: t, env: mailtest.NewWith(t, o)}
	f.env.NoDAV()
	f.registry = commands.NewRegistry()
	for _, s := range synccmd.Commands(synccmd.Deps{Mail: f.env.Coordinator, DAV: f.env.DAV}) {
		f.registry.Add(s)
	}
	return f
}

func (f *fixture) add(s server, shape ...func(*model.Account)) model.Account {
	f.t.Helper()
	return f.env.AddAccount(f.t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(s.imap.Host(), s.imap.Port()), mailtest.Loopback(s.smtp.Host(), s.smtp.Port()), shape...)
}

func (f *fixture) run(name string, params map[string]string) (commands.Result, error) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve(name, params)
	if err != nil {
		return commands.Result{}, err
	}
	return spec.Run(ctx, commands.Request{Params: resolved, Account: resolved["account"], Owner: true}, nobody{})
}

func (f *fixture) mustRun(name string, params map[string]string) commands.Result {
	f.t.Helper()
	res, err := f.run(name, params)
	if err != nil {
		f.t.Fatalf("%s: %v", name, err)
	}
	// The reminders the command asked for are handed over beside its answer.
	f.env.Settle(f.t)
	return res
}

func payload[T any](t *testing.T, res commands.Result) T {
	t.Helper()
	b, err := json.Marshal(res.Payload)
	if err != nil {
		t.Fatal(err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func code(err error) string {
	var fail *commands.Failure
	if errors.As(err, &fail) {
		return fail.Code
	}
	return ""
}

// held is how many messages of the account's folder of a kind are held here.
func (f *fixture) held(a model.Account, kind model.FolderKind) int {
	f.t.Helper()
	return len(f.env.Messages(f.t, f.env.Folder(f.t, a.ID, kind).ID))
}

func mail(subject string) []byte {
	return []byte("From: Bo <bo@example.org>\r\nTo: " + imapserver.User + "\r\nSubject: " + subject +
		"\r\nDate: Thu, 19 Nov 2026 08:00:00 +0000\r\nMessage-ID: <" + strings.ReplaceAll(subject, " ", ".") +
		"@example.org>\r\n\r\nHello.\r\n")
}

// A refresh of the mail brings in every folder of every account, and answers how each one's sync
// stands.
func TestRefreshMailBringsEveryFolder(t *testing.T) {
	f := newFixture(t, mailtest.Options{})
	s := newServer(t)
	a := f.add(s)
	s.imap.Deliver(mail("In the Inbox"), "INBOX")
	s.imap.Deliver(mail("In the Archive"), "Archive")

	res := f.mustRun("sync.refresh", map[string]string{"area": "mail"})

	if f.held(a, model.FolderInbox) != 1 || f.held(a, model.FolderArchive) != 1 {
		t.Fatalf("held: inbox %d, archive %d", f.held(a, model.FolderInbox), f.held(a, model.FolderArchive))
	}
	got := payload[synccmd.RefreshAnswer](t, res).Accounts
	if len(got) != 1 || got[0].ID != string(a.ID) || got[0].State != "synced" {
		t.Fatalf("answer %+v", got)
	}
}

// A refresh of what is shown brings in the folder named and nothing else, so it ends quickly.
func TestRefreshShownBringsOnlyTheFolderShown(t *testing.T) {
	f := newFixture(t, mailtest.Options{})
	s := newServer(t)
	a := f.add(s)
	s.imap.Deliver(mail("In the Inbox"), "INBOX")
	s.imap.Deliver(mail("In the Archive"), "Archive")

	f.mustRun("sync.refresh", map[string]string{"area": "shown", "folder": f.env.Folder(t, a.ID, model.FolderArchive).ID.Wire()})

	if f.held(a, model.FolderArchive) != 1 || f.held(a, model.FolderInbox) != 0 {
		t.Fatalf("held: inbox %d, archive %d", f.held(a, model.FolderInbox), f.held(a, model.FolderArchive))
	}
}

// What is shown without a folder is every account's Inbox.
func TestRefreshShownWithoutAFolderIsEveryInbox(t *testing.T) {
	f := newFixture(t, mailtest.Options{})
	one, two := newServer(t), newServer(t)
	a, b := f.add(one), f.add(two)
	one.imap.Deliver(mail("First"), "INBOX")
	two.imap.Deliver(mail("Second"), "INBOX")
	one.imap.Deliver(mail("Filed"), "Archive")

	f.mustRun("sync.refresh", map[string]string{"area": "shown"})

	if f.held(a, model.FolderInbox) != 1 || f.held(b, model.FolderInbox) != 1 || f.held(a, model.FolderArchive) != 0 {
		t.Fatalf("held: %d, %d, archive %d", f.held(a, model.FolderInbox), f.held(b, model.FolderInbox),
			f.held(a, model.FolderArchive))
	}
}

// A refresh naming an account leaves the others alone.
func TestRefreshOfOneAccountLeavesTheOthers(t *testing.T) {
	f := newFixture(t, mailtest.Options{})
	one, two := newServer(t), newServer(t)
	a, b := f.add(one), f.add(two)
	one.imap.Deliver(mail("First"), "INBOX")
	two.imap.Deliver(mail("Second"), "INBOX")

	res := f.mustRun("sync.refresh", map[string]string{"area": "all", "account": string(a.ID)})

	if f.held(a, model.FolderInbox) != 1 || f.held(b, model.FolderInbox) != 0 {
		t.Fatalf("held: %d, %d", f.held(a, model.FolderInbox), f.held(b, model.FolderInbox))
	}
	if got := payload[synccmd.RefreshAnswer](t, res).Accounts; len(got) != 1 || got[0].ID != string(a.ID) {
		t.Fatalf("answer %+v", got)
	}
}

// A refresh that fails answers, beside the account's state, the part that failed and its code.
func TestARefreshThatFailsNamesThePartAndItsCode(t *testing.T) {
	f := newFixture(t, mailtest.Options{})
	s := newServer(t)
	a := f.add(s)
	s.imap.Stop()
	// An unreachable server is the account's failure from the second sync that cannot reach it.
	f.mustRun("sync.refresh", map[string]string{"area": "mail", "account": string(a.ID)})
	res := f.mustRun("sync.refresh", map[string]string{"area": "mail", "account": string(a.ID)})
	got := payload[synccmd.RefreshAnswer](t, res).Accounts
	if len(got) != 1 || got[0].Area != "mail" || !strings.HasPrefix(got[0].Code, "imap.net") {
		t.Fatalf("answer %+v", got)
	}
}

// An account or a folder no one has is not_found; an area that is none is resolve_failed.
func TestRefreshOfWhatIsNotThere(t *testing.T) {
	f := newFixture(t, mailtest.Options{})
	f.add(newServer(t))
	if _, err := f.run("sync.refresh", map[string]string{"account": string(model.NewAccountID())}); code(err) != protocol.CodeNotFound {
		t.Errorf("an unknown account: %v", err)
	}
	if _, err := f.run("sync.refresh", map[string]string{"area": "shown", "folder": "f999"}); code(err) != protocol.CodeNotFound {
		t.Errorf("an unknown folder: %v", err)
	}
	if _, err := f.run("sync.refresh", map[string]string{"area": "shown", "folder": "m3"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("not a folder's id: %v", err)
	}
	if _, err := f.run("sync.refresh", map[string]string{"area": "everything"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("an area that is none: %v", err)
	}
	if _, err := f.run("sync.refresh", map[string]string{"area": "mail", "folder": "f1"}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a folder outside what is shown: %v", err)
	}
}

// now is the calendar tests' clock: a Thursday morning.
var now = time.Date(2026, 11, 19, 8, 0, 0, 0, time.UTC)

var stockholm = zone("Europe/Stockholm")

func zone(name string) *time.Location {
	z, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return z
}

// davFixture is an account with its calendars and contacts on fake servers, the clock movable.
type davFixture struct {
	*fixture
	caldav  *davserver.CalDAV
	carddav *davserver.CardDAV
	clock   time.Time
	account model.Account
}

func newDAVFixture(t *testing.T) *davFixture {
	t.Helper()
	d := &davFixture{caldav: davserver.StartCalDAV(t, davserver.Options{}), carddav: davserver.StartCardDAV(t, davserver.Options{}),
		clock: now}
	d.fixture = newFixture(t, mailtest.Options{DAV: true, Now: func() time.Time { return d.clock },
		Zone: func() *time.Location { return stockholm }})
	return d
}

func utcText(t time.Time) string { return t.UTC().Format("20060102T150405Z") }

// event is a calendar object with one event, an hour long, starting hours after the clock; its
// start floating (no zone) when floating is set.
func event(uid, title string, start time.Time, floating bool, extra ...string) string {
	begin, end := "DTSTART:"+utcText(start), "DTEND:"+utcText(start.Add(time.Hour))
	if floating {
		begin, end = "DTSTART:"+start.Format("20060102T150405"), "DTEND:"+start.Add(time.Hour).Format("20060102T150405")
	}
	lines := []string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "BEGIN:VEVENT", "UID:" + uid,
		"DTSTAMP:20261101T080000Z", begin, end, "SUMMARY:" + title}
	lines = append(lines, extra...)
	return strings.Join(append(lines, "END:VEVENT", "END:VCALENDAR"), "\r\n") + "\r\n"
}

func card(uid, name string) string {
	return strings.Join([]string{"BEGIN:VCARD", "VERSION:3.0", "UID:" + uid, "FN:" + name, "N:" + name + ";;;;",
		"EMAIL:" + strings.ToLower(name) + "@example.org", "END:VCARD"}, "\r\n") + "\r\n"
}

func (d *davFixture) connect() (cal, book *url.URL) {
	d.t.Helper()
	s := newServer(d.t)
	calendar := d.caldav.AddCalendar("Work", davserver.Calendar{})
	contacts := d.carddav.AddBook("Contacts", false)
	d.account = d.add(s, func(a *model.Account) {
		a.CalDAV, a.CardDAV = d.caldav.URL("/").String(), d.carddav.URL("/").String()
	})
	return calendar, contacts
}

func (d *davFixture) events() []string {
	d.t.Helper()
	list, err := d.env.DAV.Occurrences(ctx, d.clock.Add(-24*time.Hour), d.clock.Add(60*24*time.Hour), nil)
	if err != nil {
		d.t.Fatal(err)
	}
	var out []string
	for _, e := range list {
		out = append(out, e.Occurrence.Details.Title)
	}
	return out
}

func (d *davFixture) contacts() int {
	d.t.Helper()
	list, err := d.env.DAV.SearchContacts(ctx, "", nil, 0, 50)
	if err != nil {
		d.t.Fatal(err)
	}
	return len(list)
}

// A refresh of the calendars brings in an account's events and leaves its contacts; one of the
// contacts brings those.
func TestRefreshCalendarsAndContactsApart(t *testing.T) {
	d := newDAVFixture(t)
	calURL, bookURL := d.connect()
	d.caldav.PutEvent(event("a", "Planning", now.Add(2*time.Hour), false), "a", calURL)
	d.carddav.PutCard(card("c1", "Bo"), "c1", bookURL)
	contactsBefore := d.contacts()

	d.mustRun("sync.refresh", map[string]string{"area": "calendars", "account": string(d.account.ID)})
	if got := d.events(); len(got) != 1 || got[0] != "Planning" {
		t.Fatalf("events %v", got)
	}
	if d.contacts() != contactsBefore {
		t.Fatalf("contacts came with the calendars")
	}

	d.mustRun("sync.refresh", map[string]string{"area": "contacts"})
	if d.contacts() != contactsBefore+1 {
		t.Fatalf("contacts %d, before %d", d.contacts(), contactsBefore)
	}
}

// A new day plans the reminders the moved window brings, with nothing fetched.
func TestDayChangedPlansTheNewDaysReminders(t *testing.T) {
	d := newDAVFixture(t)
	calURL, _ := d.connect()
	alarm := []string{"BEGIN:VALARM", "ACTION:DISPLAY", "DESCRIPTION:Soon", "TRIGGER:-PT15M", "END:VALARM"}
	d.caldav.PutEvent(event("far", "Far off", now.Add(16*24*time.Hour), false, alarm...), "far", calURL)
	d.mustRun("sync.refresh", map[string]string{"area": "calendars"})
	if n := len(d.env.Notifier.Pending()); n != 0 {
		t.Fatalf("%d reminders planned beyond the window", n)
	}

	d.clock = now.Add(3 * 24 * time.Hour)
	d.mustRun("sync.day_changed", nil)

	if n := len(d.env.Notifier.Pending()); n != 1 {
		t.Fatalf("%d reminders planned after the new day", n)
	}
}

// blockedZoneChange is a zone change whose reminders the system is slow to take: the far event's
// reminder comes into the window, and the notifier holds every schedule until release is called.
// The command runs on a goroutine of its own; its answer comes on answered.
func blockedZoneChange(t *testing.T) (d *davFixture, release func(), answered chan error) {
	t.Helper()
	d = newDAVFixture(t)
	calURL, _ := d.connect()
	alarm := []string{"BEGIN:VALARM", "ACTION:DISPLAY", "DESCRIPTION:Soon", "TRIGGER:-PT15M", "END:VALARM"}
	d.caldav.PutEvent(event("far", "Far off", now.Add(16*24*time.Hour), false, alarm...), "far", calURL)
	d.mustRun("sync.refresh", map[string]string{"area": "calendars"})
	if n := len(d.env.Notifier.Pending()); n != 0 {
		t.Fatalf("%d reminders planned beyond the window", n)
	}
	held := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(held) }) }
	t.Cleanup(release)
	d.env.Notifier.Before = func(op, _ string) {
		if op == "schedule" {
			<-held
		}
	}
	d.clock = now.Add(3 * 24 * time.Hour)
	answered = make(chan error, 1)
	go func() {
		_, err := d.run("sync.zone_changed", map[string]string{"zone": "Europe/Stockholm"})
		answered <- err
	}()
	return d, release, answered
}

// The zone the app tells at its start is answered at once, while the system is still taking the
// reminders: the app's first reads wait on nothing (#178).
func TestZoneChangedAnswersWhileTheRemindersWait(t *testing.T) {
	_, _, answered := blockedZoneChange(t)
	if err := wait.Recv(t, "the zone change answered while the notifier is held", answered); err != nil {
		t.Fatal(err)
	}
}

// The reminders a zone change plans are handed over all the same, once the system takes them.
func TestZoneChangedPlansTheRemindersOnceTheSystemTakesThem(t *testing.T) {
	d, release, answered := blockedZoneChange(t)
	release()
	if err := wait.Recv(t, "the zone change's answer", answered); err != nil {
		t.Fatal(err)
	}
	wait.Until(t, "one reminder planned after the zone change", func() bool { return len(d.env.Notifier.Pending()) == 1 })
}

// The zone the app says the phone is in lays the floating events out in it.
func TestZoneChangedLaysTheEventsOutInIt(t *testing.T) {
	d := newDAVFixture(t)
	calURL, _ := d.connect()
	noon := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	d.caldav.PutEvent(event("lunch", "Lunch", noon, true), "lunch", calURL)
	d.mustRun("sync.refresh", map[string]string{"area": "calendars"})
	start := func() time.Time {
		list, err := d.env.DAV.Occurrences(ctx, now.Add(-48*time.Hour), now.Add(10*24*time.Hour), nil)
		if err != nil || len(list) != 1 {
			t.Fatalf("occurrences %v, %v", list, err)
		}
		return list[0].Occurrence.Start
	}
	if got := start(); !got.Equal(time.Date(2026, 11, 20, 12, 0, 0, 0, stockholm)) {
		t.Fatalf("in Stockholm at %v", got)
	}

	d.mustRun("sync.zone_changed", map[string]string{"zone": "Asia/Tokyo"})

	if got := start(); !got.Equal(time.Date(2026, 11, 20, 12, 0, 0, 0, zone("Asia/Tokyo"))) {
		t.Fatalf("in Tokyo at %v", got)
	}
	if _, err := d.run("sync.zone_changed", map[string]string{"zone": "Nowhere/Atlantis"}); code(err) != protocol.CodeResolveFailed {
		t.Fatalf("a zone that is none: %v", err)
	}
}

// Another network: every Inbox is watched again on a new connection. Before the watching starts
// it does nothing.
func TestNetworkChangedWatchesAgainOnNewConnections(t *testing.T) {
	f := newFixture(t, mailtest.Options{})
	s := newServer(t)
	f.add(s)
	f.mustRun("sync.network_changed", nil)
	if n := s.imap.IdlingSessions(); n != 0 {
		t.Fatalf("%d sessions idling before the watching started", n)
	}

	run, stop := context.WithCancel(ctx)
	t.Cleanup(stop)
	if err := f.env.Coordinator.Start(run); err != nil {
		t.Fatal(err)
	}
	s.imap.WaitUntilIdling()
	before := len(s.imap.SessionStarts())

	f.mustRun("sync.network_changed", nil)

	wait.Until(t, "the Inbox watched again on a new session", func() bool {
		return len(s.imap.SessionStarts()) != before && s.imap.IdlingSessions() == 1
	})
}

// sync.metered hands the system's word to the mail's sync, which fetches ahead by it
// (services/mail: TestWhatWaitedOnAMeteredConnectionComesOnceItIsNot).
func TestMeteredTellsTheSyncWhetherTheConnectionIs(t *testing.T) {
	f := newFixture(t, mailtest.Options{})
	res := f.mustRun("sync.metered", map[string]string{"metered": protocol.BoolYes})
	if !f.env.Coordinator.Metered() || !payload[synccmd.MeteredAnswer](t, res).Metered {
		t.Fatal("metered was not taken")
	}
	res = f.mustRun("sync.metered", map[string]string{"metered": protocol.BoolNo})
	if f.env.Coordinator.Metered() || payload[synccmd.MeteredAnswer](t, res).Metered {
		t.Fatal("not metered was not taken")
	}
}

// The owner turned calendars or contacts back on: the account's addresses are looked for again on
// the next refresh, though they were looked for earlier in this run.
func TestDAVLookupLooksForTheAddressesAgain(t *testing.T) {
	f := newFixture(t, mailtest.Options{DAV: true})
	var asked atomic.Int32
	f.env.Accounts.Probe = func(context.Context, *url.URL) (*url.URL, bool, bool) {
		asked.Add(1)
		return nil, false, true
	}
	a := f.add(newServer(t))
	refresh := func() int32 {
		before := asked.Load()
		f.mustRun("sync.refresh", map[string]string{"area": "contacts", "account": string(a.ID)})
		return asked.Load() - before
	}
	refresh()
	if n := refresh(); n != 0 {
		t.Fatalf("looked for again unasked: %d", n)
	}
	res := f.mustRun("accounts.dav_lookup", map[string]string{"account": string(a.ID)})
	if got := payload[synccmd.LookupAnswer](t, res); got.Account != string(a.ID) {
		t.Errorf("answered %+v", got)
	}
	if n := refresh(); n == 0 {
		t.Error("not looked for again")
	}
	if _, err := f.run("accounts.dav_lookup", map[string]string{"account": "nobody"}); code(err) != protocol.CodeNotFound {
		t.Errorf("no such account: %v", err)
	}
}

// The phone shows reminders differently now (Do Not Disturb began or ended): every planned
// reminder is handed to the system again, though none changed.
func TestRemindersAgainHandsEveryReminderOver(t *testing.T) {
	d := newDAVFixture(t)
	calURL, _ := d.connect()
	alarm := []string{"BEGIN:VALARM", "ACTION:DISPLAY", "DESCRIPTION:Soon", "TRIGGER:-PT15M", "END:VALARM"}
	d.caldav.PutEvent(event("soon", "Soon", now.Add(2*time.Hour), false, alarm...), "soon", calURL)
	d.caldav.PutEvent(event("later", "Later", now.Add(26*time.Hour), false, alarm...), "later", calURL)
	d.mustRun("sync.refresh", map[string]string{"area": "calendars"})
	scheduled := func() int {
		n := 0
		for _, c := range d.env.Notifier.Calls() {
			if c.Op == "schedule" {
				n++
			}
		}
		return n
	}
	before := scheduled()
	if before != 2 {
		t.Fatalf("%d scheduled", before)
	}
	d.mustRun("sync.day_changed", nil)
	if n := scheduled(); n != before {
		t.Fatalf("an unchanged plan was handed over again: %d", n-before)
	}
	res := d.mustRun("sync.reminders_again", nil)
	if _, ok := res.Payload.(synccmd.Done); !ok {
		t.Errorf("answered %#v", res.Payload)
	}
	if n := scheduled(); n != before+2 {
		t.Errorf("%d handed again, want 2", n-before)
	}
	if n := len(d.env.Notifier.Pending()); n != 2 {
		t.Errorf("%d pending", n)
	}
}

// notes is a sink that keeps what a command says while it runs.
type notes struct {
	nobody
	mu   sync.Mutex
	said []string
}

func (n *notes) Progress(note string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.said = append(n.said, note)
}

// A refresh says each account as it is done, by its address, for every area that refreshes
// accounts.
func TestARefreshSaysEachAccountAsItIsDone(t *testing.T) {
	for _, area := range []string{"all", "mail"} {
		f := newFixture(t, mailtest.Options{})
		a, b := f.add(newServer(t)), f.add(newServer(t))
		spec, resolved, err := f.registry.Resolve("sync.refresh", map[string]string{"area": area})
		if err != nil {
			t.Fatal(err)
		}
		n := &notes{}
		if _, err := spec.Run(ctx, commands.Request{Params: resolved, Owner: true}, n); err != nil {
			t.Fatal(err)
		}
		f.env.Settle(t)
		for _, acc := range []model.Account{a, b} {
			if !slices.ContainsFunc(n.said, func(s string) bool { return strings.Contains(s, acc.Email) }) {
				t.Errorf("%s: %s not said: %q", area, acc.Email, n.said)
			}
		}
	}
}

// refreshAsync runs sync.refresh with params in the background; the channel tells its end.
func (f *fixture) refreshAsync(params map[string]string) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := f.run("sync.refresh", params)
		done <- err
	}()
	return done
}

// A refresh told not to wait answers once the sync has started, before the server has answered
// (the Mac's Sync button: the status line shows the work); the sync goes on and brings the mail.
func TestRefreshWithoutWaitAnswersAtOnce(t *testing.T) {
	f := newFixture(t, mailtest.Options{})
	s := newServer(t)
	a := f.add(s)
	s.imap.Deliver(mail("Came late"), "INBOX")
	s.imap.HoldSelects("INBOX")
	t.Cleanup(s.imap.ReleaseSelects)
	if err := wait.Recv(t, "the refresh answered while the server's SELECT is held",
		f.refreshAsync(map[string]string{"area": "mail", "wait": "no"})); err != nil {
		t.Fatal(err)
	}
	s.imap.ReleaseSelects()
	wait.Until(t, "the sync the refresh started brought the mail", func() bool { return f.held(a, model.FolderInbox) == 1 })
}

// A refresh that says nothing of waiting answers after the sync, as an older client expects.
func TestRefreshWaitsByDefault(t *testing.T) {
	f := newFixture(t, mailtest.Options{})
	s := newServer(t)
	a := f.add(s)
	f.add(newServer(t))
	s.imap.Deliver(mail("Came late"), "INBOX")
	s.imap.HoldSelects("INBOX")
	t.Cleanup(s.imap.ReleaseSelects)
	spec, resolved, err := f.registry.Resolve("sync.refresh", map[string]string{"area": "mail"})
	if err != nil {
		t.Fatal(err)
	}
	n := &notes{}
	done := make(chan error, 1)
	go func() {
		_, err := spec.Run(ctx, commands.Request{Params: resolved, Owner: true}, n)
		done <- err
	}()
	// The other account is done, and told, while this one's Inbox is held: the refresh is under
	// way, and has not answered.
	wait.Until(t, "the other account told done while the Inbox is held", func() bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		return len(n.said) > 0
	})
	select {
	case <-done:
		t.Fatal("the refresh answered before the server did")
	default:
	}
	s.imap.ReleaseSelects()
	if err := wait.Recv(t, "the refresh's answer", done); err != nil {
		t.Fatal(err)
	}
	if f.held(a, model.FolderInbox) != 1 {
		t.Fatal("the refresh answered before the mail was in")
	}
}

// lists is how many LIST commands the server has served: each refresh of an account's mail lists
// its folders.
func lists(s server) int {
	n := 0
	for _, c := range s.imap.ServedCommands() {
		if strings.Contains(c, " LIST ") {
			n++
		}
	}
	return n
}

// Refreshes that do not wait, asked faster than one runs (a client tapping Sync), are coalesced:
// one runs and one waits after it, never a pile of them.
func TestRefreshesWithoutWaitAreCoalesced(t *testing.T) {
	f := newFixture(t, mailtest.Options{})
	s := newServer(t)
	f.add(s)
	if err := <-f.refreshAsync(map[string]string{"area": "mail"}); err != nil {
		t.Fatal(err)
	}
	one := lists(s)
	if one == 0 {
		t.Fatal("a refresh listed no folders: the test can't count refreshes")
	}
	s.imap.ForgetServedCommands()
	s.imap.HoldSelects("INBOX")
	for range 6 {
		if err := <-f.refreshAsync(map[string]string{"area": "mail", "wait": "no"}); err != nil {
			t.Fatal(err)
		}
	}
	s.imap.ReleaseSelects()
	// Every refresh begun runs in the coordinator's background, never started here: once its
	// goroutines are done, no refresh is left to run.
	wait.Returns(t, "the refreshes begun ran out", f.env.Coordinator.Wait)
	if got := lists(s); got > 2*one {
		t.Errorf("six refreshes listed the folders %d times, want at most two refreshes' %d", got, 2*one)
	}
}
