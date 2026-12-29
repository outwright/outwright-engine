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
	// mailServer is the account connect made's server.
	mailServer server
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
	d.mailServer = s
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

// refreshAsync runs sync.refresh with params in the background; the channel tells its end.
func (f *fixture) refreshAsync(params map[string]string) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := f.run("sync.refresh", params)
		done <- err
	}()
	return done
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

// A refresh of mail, calendars and contacts over two accounts: what each area brings in, which
// accounts it covers, how it ends and what it says.
func TestRefreshingSyncs(t *testing.T) {
	d := newDAVFixture(t)
	calURL, bookURL := d.connect()
	a := d.account
	sb := newServer(t)
	b := d.add(sb)
	sa := d.mailServer
	refresh := func(params map[string]string) commands.Result {
		t.Helper()
		return d.mustRun("sync.refresh", params)
	}
	accountsOf := func(res commands.Result) []synccmd.AccountState {
		return payload[synccmd.RefreshAnswer](t, res).Accounts
	}
	held := func(who model.Account, kind model.FolderKind) int { return d.held(who, kind) }

	if !t.Run("a refresh of what is shown brings in the folder named and nothing else", func(t *testing.T) {
		sa.imap.Deliver(mail("In the Inbox"), "INBOX")
		sa.imap.Deliver(mail("In the Archive"), "Archive")
		sb.imap.Deliver(mail("Second account"), "INBOX")
		refresh(map[string]string{"area": "shown", "folder": d.env.Folder(t, a.ID, model.FolderArchive).ID.Wire()})
		if held(a, model.FolderArchive) != 1 || held(a, model.FolderInbox) != 0 || held(b, model.FolderInbox) != 0 {
			t.Fatalf("held: archive %d, inbox %d, the other's inbox %d", held(a, model.FolderArchive), held(a, model.FolderInbox), held(b, model.FolderInbox))
		}
	}) {
		return
	}
	if !t.Run("what is shown without a folder is every account's Inbox", func(t *testing.T) {
		sa.imap.Deliver(mail("Filed"), "Archive")
		refresh(map[string]string{"area": "shown"})
		if held(a, model.FolderInbox) != 1 || held(b, model.FolderInbox) != 1 || held(a, model.FolderArchive) != 1 {
			t.Fatalf("held: %d, %d, archive %d", held(a, model.FolderInbox), held(b, model.FolderInbox), held(a, model.FolderArchive))
		}
	}) {
		return
	}
	if !t.Run("a refresh of the mail brings in every folder and answers how each account's sync stands", func(t *testing.T) {
		got := accountsOf(refresh(map[string]string{"area": "mail"}))
		if held(a, model.FolderArchive) != 2 {
			t.Fatalf("archive %d", held(a, model.FolderArchive))
		}
		ids := []string{}
		for _, st := range got {
			ids = append(ids, st.ID)
			if st.State != "synced" {
				t.Errorf("answer %+v", st)
			}
		}
		slices.Sort(ids)
		if want := []string{string(a.ID), string(b.ID)}; len(ids) != 2 || !slices.Equal(ids, slices.Sorted(slices.Values(want))) {
			t.Fatalf("answer %+v", got)
		}
	}) {
		return
	}
	if !t.Run("a refresh naming an account leaves the others alone", func(t *testing.T) {
		sa.imap.Deliver(mail("First again"), "INBOX")
		sb.imap.Deliver(mail("Second again"), "INBOX")
		got := accountsOf(refresh(map[string]string{"area": "all", "account": string(a.ID)}))
		if held(a, model.FolderInbox) != 2 || held(b, model.FolderInbox) != 1 {
			t.Fatalf("held: %d, %d", held(a, model.FolderInbox), held(b, model.FolderInbox))
		}
		if len(got) != 1 || got[0].ID != string(a.ID) {
			t.Fatalf("answer %+v", got)
		}
	}) {
		return
	}
	if !t.Run("a refresh of every account leaves out one turned off on this device", func(t *testing.T) {
		if err := d.env.Accounts.Store.SetAccountOff(ctx, b.ID, true); err != nil {
			t.Fatal(err)
		}
		got := accountsOf(refresh(map[string]string{"area": "mail"}))
		if len(got) != 1 || got[0].ID != string(a.ID) || held(b, model.FolderInbox) != 1 {
			t.Fatalf("answer %+v, the other's inbox %d", got, held(b, model.FolderInbox))
		}
		if err := d.env.Accounts.Store.SetAccountOff(ctx, b.ID, false); err != nil {
			t.Fatal(err)
		}
	}) {
		return
	}
	if !t.Run("a refresh says each account as it is done, by its address", func(t *testing.T) {
		for _, area := range []string{"all", "mail"} {
			spec, resolved, err := d.registry.Resolve("sync.refresh", map[string]string{"area": area})
			if err != nil {
				t.Fatal(err)
			}
			n := &notes{}
			if _, err := spec.Run(ctx, commands.Request{Params: resolved, Owner: true}, n); err != nil {
				t.Fatal(err)
			}
			d.env.Settle(t)
			for _, acc := range []model.Account{a, b} {
				if !slices.ContainsFunc(n.said, func(s string) bool { return strings.Contains(s, acc.Email) }) {
					t.Errorf("%s: %s not said: %q", area, acc.Email, n.said)
				}
			}
		}
	}) {
		return
	}
	if !t.Run("a refresh of what is not there is refused", func(t *testing.T) {
		for _, c := range []struct {
			what   string
			params map[string]string
			want   string
		}{
			{"an unknown account", map[string]string{"account": string(model.NewAccountID())}, protocol.CodeNotFound},
			{"an unknown folder", map[string]string{"area": "shown", "folder": "f999"}, protocol.CodeNotFound},
			{"not a folder's id", map[string]string{"area": "shown", "folder": "m3"}, protocol.CodeResolveFailed},
			{"an area that is none", map[string]string{"area": "everything"}, protocol.CodeResolveFailed},
			{"a folder outside what is shown", map[string]string{"area": "mail", "folder": "f1"}, protocol.CodeResolveFailed},
		} {
			if _, err := d.run("sync.refresh", c.params); code(err) != c.want {
				t.Errorf("%s: %v", c.what, err)
			}
		}
	}) {
		return
	}
	if !t.Run("a refresh told not to wait answers once the sync has started and the sync goes on", func(t *testing.T) {
		sa.imap.Deliver(mail("Came late"), "INBOX")
		sa.imap.HoldSelects("INBOX")
		t.Cleanup(sa.imap.ReleaseSelects)
		if err := wait.Recv(t, "the refresh answered while the server's SELECT is held",
			d.refreshAsync(map[string]string{"area": "mail", "wait": "no"})); err != nil {
			t.Fatal(err)
		}
		sa.imap.ReleaseSelects()
		wait.Until(t, "the sync the refresh started brought the mail", func() bool { return held(a, model.FolderInbox) == 3 })
	}) {
		return
	}
	if !t.Run("a refresh that says nothing of waiting answers after the sync", func(t *testing.T) {
		sa.imap.Deliver(mail("Came later"), "INBOX")
		sa.imap.HoldSelects("INBOX")
		t.Cleanup(sa.imap.ReleaseSelects)
		spec, resolved, err := d.registry.Resolve("sync.refresh", map[string]string{"area": "mail"})
		if err != nil {
			t.Fatal(err)
		}
		n := &notes{}
		done := make(chan error, 1)
		go func() {
			_, err := spec.Run(ctx, commands.Request{Params: resolved, Owner: true}, n)
			done <- err
		}()
		// The other account is done, and told, while this one's Inbox is held.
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
		sa.imap.ReleaseSelects()
		if err := wait.Recv(t, "the refresh's answer", done); err != nil {
			t.Fatal(err)
		}
		if held(a, model.FolderInbox) != 4 {
			t.Fatal("the refresh answered before the mail was in")
		}
	}) {
		return
	}
	if !t.Run("refreshes not waited for, asked faster than one runs, are coalesced", func(t *testing.T) {
		d.env.Settle(t)
		sa.imap.ForgetServedCommands()
		if err := <-d.refreshAsync(map[string]string{"area": "mail"}); err != nil {
			t.Fatal(err)
		}
		one := lists(sa)
		if one == 0 {
			t.Fatal("a refresh listed no folders: the test can't count refreshes")
		}
		sa.imap.ForgetServedCommands()
		sa.imap.HoldSelects("INBOX")
		for range 6 {
			if err := <-d.refreshAsync(map[string]string{"area": "mail", "wait": "no"}); err != nil {
				t.Fatal(err)
			}
		}
		sa.imap.ReleaseSelects()
		wait.Returns(t, "the refreshes begun ran out", d.env.Coordinator.Wait)
		if got := lists(sa); got > 2*one {
			t.Errorf("six refreshes listed the folders %d times, want at most two refreshes' %d", got, 2*one)
		}
	}) {
		return
	}
	if !t.Run("a refresh the background refused to begin holds nothing: the next of the same runs", func(t *testing.T) {
		if err := d.env.Coordinator.Pause(ctx); err != nil {
			t.Fatal(err)
		}
		sa.imap.Deliver(mail("Came while paused"), "INBOX")
		if err := <-d.refreshAsync(map[string]string{"area": "mail", "account": string(a.ID), "wait": "no"}); err != nil {
			t.Fatal(err)
		}
		if err := d.env.Coordinator.Resume(ctx); err != nil {
			t.Fatal(err)
		}
		before := held(a, model.FolderInbox)
		if err := <-d.refreshAsync(map[string]string{"area": "mail", "account": string(a.ID), "wait": "no"}); err != nil {
			t.Fatal(err)
		}
		wait.Until(t, "the refresh after the refused one ran", func() bool { return held(a, model.FolderInbox) == before+1 })
	}) {
		return
	}
	if !t.Run("a refresh of the calendars brings in an account's events and leaves its contacts, one of the contacts brings those", func(t *testing.T) {
		d.caldav.PutEvent(event("a", "Planning", now.Add(2*time.Hour), false), "a", calURL)
		d.carddav.PutCard(card("c1", "Bo"), "c1", bookURL)
		contactsBefore := d.contacts()
		refresh(map[string]string{"area": "calendars", "account": string(a.ID)})
		if got := d.events(); len(got) != 1 || got[0] != "Planning" {
			t.Fatalf("events %v", got)
		}
		if d.contacts() != contactsBefore {
			t.Fatalf("contacts came with the calendars")
		}
		refresh(map[string]string{"area": "contacts"})
		if d.contacts() != contactsBefore+1 {
			t.Fatalf("contacts %d, before %d", d.contacts(), contactsBefore)
		}
	}) {
		return
	}
	t.Run("a refresh that fails names the part and its code", func(t *testing.T) {
		sb.imap.Stop()
		// An unreachable server is the account's failure from the second sync that cannot reach it.
		refresh(map[string]string{"area": "mail", "account": string(b.ID)})
		got := accountsOf(refresh(map[string]string{"area": "mail", "account": string(b.ID)}))
		if len(got) != 1 || got[0].Area != "mail" || !strings.HasPrefix(got[0].Code, "imap.net") {
			t.Fatalf("answer %+v", got)
		}
	})
}

// The device tells the sync what changes under it: a new day, another zone, another network, a
// metered connection, reminders shown differently, calendars turned back on.
func TestTheDeviceTellsTheSync(t *testing.T) {
	d := newDAVFixture(t)
	calURL, _ := d.connect()
	s := d.mailServer
	alarm := []string{"BEGIN:VALARM", "ACTION:DISPLAY", "DESCRIPTION:Soon", "TRIGGER:-PT15M", "END:VALARM"}
	pending := func() int { return len(d.env.Notifier.Pending()) }
	scheduled := func() int {
		n := 0
		for _, c := range d.env.Notifier.Calls() {
			if c.Op == "schedule" {
				n++
			}
		}
		return n
	}
	if !t.Run("a new day plans the reminders the moved window brings, with nothing fetched", func(t *testing.T) {
		d.caldav.PutEvent(event("far", "Far off", now.Add(16*24*time.Hour), false, alarm...), "far", calURL)
		d.mustRun("sync.refresh", map[string]string{"area": "calendars"})
		if n := pending(); n != 0 {
			t.Fatalf("%d reminders planned beyond the window", n)
		}
		d.clock = now.Add(3 * 24 * time.Hour)
		d.mustRun("sync.day_changed", nil)
		if n := pending(); n != 1 {
			t.Fatalf("%d reminders planned after the new day", n)
		}
	}) {
		return
	}
	if !t.Run("a zone change is answered at once while the system is still taking the reminders, which are handed over once it does", func(t *testing.T) {
		d.caldav.PutEvent(event("farther", "Farther off", now.Add(19*24*time.Hour), false, alarm...), "farther", calURL)
		d.mustRun("sync.refresh", map[string]string{"area": "calendars"})
		if n := pending(); n != 1 {
			t.Fatalf("%d reminders planned beyond the window", n)
		}
		held := make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(held) }) }
		t.Cleanup(release)
		d.env.Notifier.Before = func(op, _ string) {
			if op == "schedule" {
				<-held
			}
		}
		d.clock = now.Add(6 * 24 * time.Hour)
		answered := make(chan error, 1)
		go func() {
			_, err := d.run("sync.zone_changed", map[string]string{"zone": "Europe/Stockholm"})
			answered <- err
		}()
		if err := wait.Recv(t, "the zone change answered while the notifier is held", answered); err != nil {
			t.Fatal(err)
		}
		release()
		wait.Until(t, "the second reminder planned after the zone change", func() bool { return pending() == 2 })
	}) {
		return
	}
	if !t.Run("the zone the phone is in lays the floating events out in it, and a zone that is none is refused", func(t *testing.T) {
		noon := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
		d.caldav.PutEvent(event("lunch", "Lunch", noon, true), "lunch", calURL)
		d.mustRun("sync.refresh", map[string]string{"area": "calendars"})
		start := func() time.Time {
			list, err := d.env.DAV.Occurrences(ctx, now.Add(-48*time.Hour), now.Add(10*24*time.Hour), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range list {
				if o.Occurrence.Details.Title == "Lunch" {
					return o.Occurrence.Start
				}
			}
			t.Fatalf("no lunch in %v", list)
			return time.Time{}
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
	}) {
		return
	}
	if !t.Run("reminders again hands every planned reminder over though none changed, and a new day with no change does not", func(t *testing.T) {
		before, planned := scheduled(), pending()
		d.mustRun("sync.day_changed", nil)
		if n := scheduled(); n != before {
			t.Fatalf("an unchanged plan was handed over again: %d", n-before)
		}
		res := d.mustRun("sync.reminders_again", nil)
		if _, ok := res.Payload.(synccmd.Done); !ok {
			t.Errorf("answered %#v", res.Payload)
		}
		if n := scheduled(); n != before+planned {
			t.Errorf("%d handed again, want %d", n-before, planned)
		}
	}) {
		return
	}
	if !t.Run("the metered word reaches the mail's sync, both ways", func(t *testing.T) {
		res := d.mustRun("sync.metered", map[string]string{"metered": protocol.BoolYes})
		if !d.env.Coordinator.Metered() || !payload[synccmd.MeteredAnswer](t, res).Metered {
			t.Fatal("metered was not taken")
		}
		res = d.mustRun("sync.metered", map[string]string{"metered": protocol.BoolNo})
		if d.env.Coordinator.Metered() || payload[synccmd.MeteredAnswer](t, res).Metered {
			t.Fatal("not metered was not taken")
		}
	}) {
		return
	}
	if !t.Run("turning calendars back on looks for the account's addresses again on the next refresh", func(t *testing.T) {
		var asked atomic.Int32
		d.env.Accounts.Probe = func(context.Context, *url.URL) (*url.URL, bool, bool) {
			asked.Add(1)
			return nil, false, true
		}
		other := d.add(newServer(t))
		refresh := func() int32 {
			before := asked.Load()
			d.mustRun("sync.refresh", map[string]string{"area": "contacts", "account": string(other.ID)})
			return asked.Load() - before
		}
		refresh()
		if n := refresh(); n != 0 {
			t.Fatalf("looked for again unasked: %d", n)
		}
		res := d.mustRun("accounts.dav_lookup", map[string]string{"account": string(other.ID)})
		if got := payload[synccmd.LookupAnswer](t, res); got.Account != string(other.ID) {
			t.Errorf("answered %+v", got)
		}
		if n := refresh(); n == 0 {
			t.Error("not looked for again")
		}
		if _, err := d.run("accounts.dav_lookup", map[string]string{"account": "nobody"}); code(err) != protocol.CodeNotFound {
			t.Errorf("no such account: %v", err)
		}
	}) {
		return
	}
	t.Run("another network watches every Inbox again on a new connection, once the watching has started", func(t *testing.T) {
		d.mustRun("sync.network_changed", nil)
		if n := s.imap.IdlingSessions(); n != 0 {
			t.Fatalf("%d sessions idling before the watching started", n)
		}
		run, stop := context.WithCancel(ctx)
		t.Cleanup(stop)
		if err := d.env.Coordinator.Start(run); err != nil {
			t.Fatal(err)
		}
		s.imap.WaitUntilIdling(t)
		before := len(s.imap.SessionStarts())
		d.mustRun("sync.network_changed", nil)
		wait.Until(t, "the Inbox watched again on a new session", func() bool {
			return len(s.imap.SessionStarts()) != before && s.imap.IdlingSessions() == 1
		})
	})
}
