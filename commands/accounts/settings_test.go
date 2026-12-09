// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	accountscmd "github.com/outwright/outwright-engine/commands/accounts"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	accountservice "github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

// settingsFixture is changeFixture with the calendars and contacts beside the mail.
func newSettingsFixture(t *testing.T) *changeFixture {
	t.Helper()
	return newSettingsFixtureWith(t, func(d accountscmd.DAVSettings) accountscmd.DAVSettings { return d })
}

// newSettingsFixtureWith is newSettingsFixture with the calendars and contacts as wrap makes them.
func newSettingsFixtureWith(t *testing.T, wrap func(accountscmd.DAVSettings) accountscmd.DAVSettings) *changeFixture {
	t.Helper()
	f := &changeFixture{t: t, imap: imapserver.Start(t, imapserver.Options{}), smtp: smtpserver.Start(t, smtpserver.Options{}),
		env: mailtest.NewWith(t, mailtest.Options{DAV: true})}
	f.imap.AddFolder("Drafts", `\Drafts`)
	f.registry = commands.NewRegistry()
	deps := accountscmd.Deps{Accounts: f.env.Accounts, Mail: f.env.Coordinator, DAV: wrap(f.env.DAV)}
	for _, s := range slices.Concat(accountscmd.Read(f.env.Coordinator, nil), accountscmd.Change(deps), accountscmd.SignIn(deps),
		accountscmd.Settings(deps), accountscmd.Addresses(deps)) {
		f.registry.Add(s)
	}
	return f
}

func (f *changeFixture) add(password string, shape ...func(*model.Account)) model.Account {
	f.t.Helper()
	return f.env.AddAccount(f.t, "Göran", imapserver.User, password,
		mailtest.Loopback(f.imap.Host(), f.imap.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()), shape...)
}

func (f *changeFixture) get(id model.AccountID) accountscmd.Details {
	f.t.Helper()
	res, err := f.run("accounts.get", map[string]string{"id": string(id)}, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return payload[accountscmd.DetailsAnswer](f.t, res).Account
}

func (f *changeFixture) stored(id model.AccountID) model.Account {
	f.t.Helper()
	list, err := f.env.Coordinator.Accounts(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	for _, a := range list {
		if a.ID == id {
			return a
		}
	}
	f.t.Fatalf("no account %s", id)
	return model.Account{}
}

// accounts.list gives each account's colour.
func TestListGivesTheAccountsColour(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password, func(a *model.Account) { a.ColorIndex = 5 })
	if got := f.list(); len(got) != 1 || got[0].ID != string(a.ID) || got[0].Color != 5 {
		t.Errorf("listed %+v", got)
	}
}

// accounts.get gives what the account's settings show: its servers, user, how it signs in, its
// CalDAV and CardDAV addresses, the ones waiting for the owner's yes and whether each side is off,
// and never a secret.
func TestGetGivesTheAccountsSettings(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password, func(a *model.Account) {
		a.ColorIndex = 3
		a.CalDAV, a.CalDAVUnconfirmed = "https://cal.example.org/dav/", "https://elsewhere.example.net/cal/"
		a.CardDAVOff = true
	})
	// Use JMAP off, so the answer's JMAP fields are at their zero values: TestSetUseJMAPKeepsItAndTheOfferIsTold
	// is theirs.
	if err := f.env.Accounts.SetUseJMAP(context.Background(), a.ID, false); err != nil {
		t.Fatal(err)
	}
	got := f.get(a.ID)
	want := accountscmd.Details{ID: string(a.ID), Name: "Example", DefaultName: "Example", SenderName: "Göran", Address: imapserver.User, Provider: string(model.Standard),
		Color: 3, User: imapserver.User, Auth: string(model.AuthPassword),
		IMAP:   accountscmd.Server{Host: f.imap.Host(), Port: int(f.imap.Port()), Security: a.IMAP.Security},
		SMTP:   accountscmd.Server{Host: f.smtp.Host(), Port: int(f.smtp.Port()), Security: a.SMTP.Security},
		CalDAV: "https://cal.example.org/dav/", CalDAVWaiting: "https://elsewhere.example.net/cal/", CardDAVOff: true,
		MailVia: string(model.MailViaIMAP), CalendarsVia: string(model.CalendarViaCalDAV), ContactsVia: string(model.ContactsViaCardDAV)}
	if got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	res, _ := f.run("accounts.get", map[string]string{"id": string(a.ID)}, nil)
	if b := payloadJSON(t, res); strings.Contains(b, imapserver.Password) {
		t.Error("the answer carries the password")
	}
	if _, err := f.run("accounts.get", map[string]string{"id": "nobody"}, nil); failCode(err) != protocol.CodeNotFound {
		t.Errorf("an unknown account: %v", err)
	}
}

// #228: accounts.get says which protocol the account's mail comes over, as it was decided.
func TestGetSaysWhatTheMailComesOver(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	stored := f.stored(a.ID)
	stored.MailVia = model.MailViaJMAP
	if err := f.env.Accounts.Store.SaveAccount(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	if got := f.get(a.ID).MailVia; got != string(model.MailViaJMAP) {
		t.Errorf("mail via %q", got)
	}
}

// accounts.set names the account, its mail still going out under the sender name; a blank
// name gives it back its domain's.
func TestSetNameNamesTheAccount(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	res, err := f.run("accounts.set", setting(a, "name", "Work"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.DetailsAnswer](t, res).Account; got.ID != string(a.ID) || got.Name != "Work" || got.SenderName != "Göran" {
		t.Errorf("answered %+v", got)
	}
	if got := f.list(); len(got) != 1 || got[0].Name != "Work" {
		t.Errorf("listed %+v", got)
	}
	if got := f.stored(a.ID); got.DisplayName != "Göran" {
		t.Errorf("the sender name became %q", got.DisplayName)
	}
	if _, err := f.run("accounts.set", setting(a, "name", " "), nil); err != nil {
		t.Fatal(err)
	}
	if got := f.list(); got[0].Name != "Example" {
		t.Errorf("a blank name: listed %+v", got)
	}
	if _, err := f.run("accounts.set", map[string]string{"account": "nobody", "name": "X"}, nil); failCode(err) != protocol.CodeNotFound {
		t.Errorf("an unknown account: %v", err)
	}
}

// accounts.set changes the name the mail goes out under, and the account's syncers take it;
// the account keeps its own name.
func TestSetSenderNameChangesWhatTheMailGoesOutUnder(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	if _, err := f.run("accounts.set", setting(a, "sender-name", "Ann Smith"), nil); err != nil {
		t.Fatal(err)
	}
	if got := f.list(); got[0].SenderName != "Ann Smith" || got[0].Name != "Example" {
		t.Errorf("listed %+v", got)
	}
	syncer, ok := f.env.Coordinator.Syncer(a.ID)
	if !ok || syncer.Account().DisplayName != "Ann Smith" {
		t.Error("the account's syncer did not follow")
	}
}

// accounts.set keeps the owner's initials for the account's badge, at most three characters;
// blank ones give the badge back its name's.
func TestSetInitialsKeepsTheBadgesLetters(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	if _, err := f.run("accounts.set", setting(a, "initials", " VK "), nil); err != nil {
		t.Fatal(err)
	}
	if got := f.get(a.ID); got.Initials != "VK" {
		t.Errorf("got %+v", got)
	}
	if _, err := f.run("accounts.set", setting(a, "initials", "ABCD"), nil); failCode(err) != protocol.CodeInvalidInput {
		t.Errorf("four letters: %v", err)
	}
	if _, err := f.run("accounts.set", setting(a, "initials", ""), nil); err != nil {
		t.Fatal(err)
	}
	if got := f.list(); got[0].Initials != "" {
		t.Errorf("listed %+v", got)
	}
	if _, err := f.run("accounts.set", map[string]string{"account": string(a.ID)}, nil); failCode(err) != protocol.CodeInvalidInput {
		t.Errorf("nothing to change: %v", err)
	}
}

// An accounts.set the engine would refuse fails before the owner is asked anything about it.
func TestASetItWouldRefuseIsNeverAsked(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	for _, params := range []map[string]string{
		{"account": string(a.ID)}, setting(a, "initials", "A B"), setting(a, "initials", "ABCD"),
		setting(a, "imap", ""), setting(a, "imap", "mail.example.org:x"), setting(a, "smtp", "mail.example.org/ssl"),
		setting(a, "imap", "not a host"), setting(a, "smtp", "-bad.example.org:465"),
	} {
		spec, resolved, err := f.registry.Resolve("accounts.set", params)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := spec.Prepare(context.Background(), commands.Request{Params: resolved}); failCode(err) != protocol.CodeInvalidInput {
			t.Errorf("%v: prepared, %v", params, err)
		}
	}
}

// Every account carries the name its domain gives it, beside its own, for the screens to offer.
func TestAnAccountCarriesItsDefaultName(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password, func(a *model.Account) { a.Label = "Work" })
	if got := f.list(); got[0].Name != "Work" || got[0].DefaultName != "Example" {
		t.Errorf("listed %+v", got)
	}
	if got := f.get(a.ID); got.DefaultName != "Example" {
		t.Errorf("got %+v", got)
	}
}

// accounts.set password signs in to both servers with the new password before it keeps it: one the
// server refuses keeps nothing; one it takes replaces the old, and the account signs in with it.
func TestAPasswordIsCheckedBeforeItIsKept(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	f.oldPassword(a.ID)
	if _, err := f.run("accounts.set", password(a, "still wrong"), nil); failCode(err) != protocol.CodeSignInNeeded {
		t.Fatalf("a refused password: %v", err)
	}
	if f.kept(a.ID) != "an old password" {
		t.Error("a refused password was kept")
	}
	if check, _ := f.run("accounts.check", map[string]string{"id": string(a.ID)}, nil); payload[accountscmd.CheckAnswer](t, check).OK {
		t.Fatal("the old password signs in")
	}
	res, err := f.run("accounts.set", password(a, imapserver.Password), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.DetailsAnswer](t, res).Account; got.ID != string(a.ID) {
		t.Errorf("answered %+v", got)
	}
	if strings.Contains(payloadJSON(t, res)+res.Answer, imapserver.Password) {
		t.Error("the answer carries the password")
	}
	if f.kept(a.ID) != imapserver.Password {
		t.Error("the new password was not kept")
	}
	if check, _ := f.run("accounts.check", map[string]string{"id": string(a.ID)}, nil); !payload[accountscmd.CheckAnswer](t, check).OK {
		t.Error("the new password does not sign in")
	}
}

// A server that fails otherwise than by refusing the password is server_failed, and nothing is kept.
func TestAPasswordAServerCannotCheckIsNotKept(t *testing.T) {
	f := newChangeFixture(t)
	refusing := smtpserver.Start(t, smtpserver.Options{GreetingCode: 554})
	a := f.env.AddAccount(t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(f.imap.Host(), f.imap.Port()), mailtest.Loopback(refusing.Host(), refusing.Port()))
	f.oldPassword(a.ID)
	if _, err := f.run("accounts.set", password(a, imapserver.Password), nil); failCode(err) != protocol.CodeServerFailed {
		t.Fatalf("got %v", err)
	}
	if kept, _, _ := accountservice.ReadSecret(f.env.Secrets(), accountservice.PasswordKey(a.ID), f.stored(a.ID)); kept.Reveal() != "an old password" {
		t.Error("the password was kept")
	}
}

// accounts.set calendar-address uses the address typed in place of the one waiting for a yes, and the account's
// calendars come from it on the next sync; blank where one was turns the calendars off and drops
// what they held here; an address that is no https URL is resolve_failed, and nothing changes.
func TestSetCalendarAddressUsesTheAddressTyped(t *testing.T) {
	f := newSettingsFixture(t)
	first, second := davserver.StartCalDAV(t, davserver.Options{}), davserver.StartCalDAV(t, davserver.Options{})
	first.AddCalendar("Old", davserver.Calendar{})
	second.AddCalendar("New", davserver.Calendar{})
	a := f.add(imapserver.Password, func(a *model.Account) {
		a.CalDAV, a.CalDAVUnconfirmed, a.CardDAVOff = first.URL("/").String(), "https://elsewhere.example.net/", true
	})
	if names := f.calendarNames(); !slices.Equal(names, []string{"Old"}) {
		t.Fatalf("calendars %v", names)
	}

	if _, err := f.run("accounts.set", setting(a, "calendar-address", "http://cal.example.org/"), nil); failCode(err) != protocol.CodeInvalidInput {
		t.Fatalf("an http address: %v", err)
	}
	if got := f.get(a.ID); got.CalDAV != first.URL("/").String() || got.CalDAVWaiting == "" {
		t.Fatalf("changed by a refused address: %+v", got)
	}

	res, err := f.run("accounts.set", setting(a, "calendar-address", " "+second.URL("/").String()+" "), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.DetailsAnswer](t, res).Account; got.CalDAV != second.URL("/").String() || got.CalDAVWaiting != "" || got.CalDAVOff {
		t.Errorf("answered %+v", got)
	}
	f.refreshCalendars(a)
	if names := f.calendarNames(); !slices.Equal(names, []string{"New"}) {
		t.Errorf("calendars after the change %v", names)
	}

	if _, err := f.run("accounts.set", setting(a, "calendar-address", ""), nil); err != nil {
		t.Fatal(err)
	}
	if got := f.get(a.ID); got.CalDAV != "" || !got.CalDAVOff {
		t.Errorf("blanked %+v", got)
	}
	if names := f.calendarNames(); len(names) != 0 {
		t.Errorf("calendars held after blanking %v", names)
	}
	if _, err := f.run("accounts.set", map[string]string{"account": "nobody", "carddav": ""}, nil); failCode(err) != protocol.CodeNotFound {
		t.Errorf("an unknown account: %v", err)
	}
}

// Blank where there never was an address is no address, and the side is not turned off: one is
// looked for again.
func TestSetCalendarAddressBlankWhereNoneWasLeavesItOn(t *testing.T) {
	f := newSettingsFixture(t)
	a := f.add(imapserver.Password, func(a *model.Account) { a.CardDAVOff = true })
	if _, err := f.run("accounts.set", setting(a, "calendar-address", ""), nil); err != nil {
		t.Fatal(err)
	}
	if got := f.get(a.ID); got.CalDAV != "" || got.CalDAVOff {
		t.Errorf("got %+v", got)
	}
	// The contacts were off: an address given turns them on.
	if _, err := f.run("accounts.set", setting(a, "contacts-address", "https://card.example.org/"), nil); err != nil {
		t.Fatal(err)
	}
	if got := f.get(a.ID); got.CardDAV != "https://card.example.org/" || got.CardDAVOff {
		t.Errorf("contacts %+v", got)
	}
}

// accounts.dav_confirm: a yes uses the address found off the domain; a no drops it, and turns the
// side off when that leaves it no address, dropping what it held.
func TestDAVConfirmTakesTheOwnersAnswer(t *testing.T) {
	f := newSettingsFixture(t)
	server := davserver.StartCalDAV(t, davserver.Options{})
	server.AddCalendar("Work", davserver.Calendar{})
	waiting := server.URL("/").String()
	a := f.add(imapserver.Password, func(a *model.Account) { a.CalDAVUnconfirmed, a.CardDAVOff = waiting, true })
	res, err := f.run("accounts.dav_confirm", map[string]string{"account": string(a.ID), "kind": "calendars", "yes": "yes"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.DetailsAnswer](t, res).Account; got.CalDAV != waiting || got.CalDAVWaiting != "" || got.CalDAVOff {
		t.Errorf("a yes: %+v", got)
	}
	f.refreshCalendars(a)
	if names := f.calendarNames(); !slices.Equal(names, []string{"Work"}) {
		t.Errorf("calendars after a yes %v", names)
	}

	// A no to an address waiting beside one in use keeps the one in use.
	stored := f.stored(a.ID)
	stored.CalDAVUnconfirmed = "https://other.example.net/"
	if err := f.env.Accounts.Store.SaveAccount(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("accounts.dav_confirm", map[string]string{"account": string(a.ID), "kind": "calendars", "yes": "no"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.get(a.ID); got.CalDAV != waiting || got.CalDAVWaiting != "" || got.CalDAVOff {
		t.Errorf("a no beside one in use: %+v", got)
	}

	// A no that leaves no address turns the side off, and drops what it held.
	stored = f.stored(a.ID)
	stored.CalDAV, stored.CalDAVUnconfirmed = "", "https://other.example.net/"
	if err := f.env.Accounts.Store.SaveAccount(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("accounts.dav_confirm", map[string]string{"account": string(a.ID), "kind": "calendars", "yes": "no"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.get(a.ID); got.CalDAV != "" || got.CalDAVWaiting != "" || !got.CalDAVOff {
		t.Errorf("a no leaving none: %+v", got)
	}
	if names := f.calendarNames(); len(names) != 0 {
		t.Errorf("calendars held after a no %v", names)
	}
}

// The answer to an address found elsewhere is asked by its host, and kept for that address only:
// another one waiting by the time it runs keeps nothing.
func TestDAVConfirmIsForTheAddressAskedAbout(t *testing.T) {
	f := newSettingsFixture(t)
	a := f.add(imapserver.Password, func(a *model.Account) { a.CalDAVUnconfirmed = "https://dav.other.example.net/cal/" })
	params := map[string]string{"account": string(a.ID), "kind": "calendars", "yes": "yes"}
	spec, resolved, err := f.registry.Resolve("accounts.dav_confirm", params)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := spec.Prepare(context.Background(), commands.Request{Params: resolved})
	if err != nil {
		t.Fatal(err)
	}
	if ask := spec.Confirm(commands.Request{Params: resolved, Prepared: prepared}); !strings.Contains(ask.Text, "dav.other.example.net") {
		t.Errorf("asked %q", ask.Text)
	}
	stored := f.stored(a.ID)
	stored.CalDAVUnconfirmed = "https://dav.attacker.example/"
	if err := f.env.Accounts.Store.SaveAccount(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	_, err = spec.Run(context.Background(), commands.Request{Params: resolved, Prepared: prepared}, &owner{})
	if failCode(err) != accountscmd.CodeChangedMeanwhile {
		t.Fatalf("got %v", err)
	}
	if got := f.get(a.ID); got.CalDAV != "" || got.CalDAVWaiting != "https://dav.attacker.example/" {
		t.Errorf("kept %+v", got)
	}
}

// accounts.discover gives the servers the domain's SRV records name, else the usual names as a
// guess; an address without a domain is resolve_failed.
func TestDiscoverGivesTheDomainsServers(t *testing.T) {
	f := newChangeFixture(t)
	f.env.Discover("example.org", "mail.example.org", 993, "smtp.example.org", 465)
	res, err := f.run("accounts.discover", map[string]string{"email": "jo@example.org"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := payload[accountscmd.DiscoverAnswer](t, res)
	if got.IMAP != (accountscmd.Server{Host: "mail.example.org", Port: 993, Security: "tls"}) ||
		got.SMTP != (accountscmd.Server{Host: "smtp.example.org", Port: 465, Security: "tls"}) || got.Guessed {
		t.Errorf("found %+v", got)
	}
	res, err = f.run("accounts.discover", map[string]string{"email": "jo@example.net"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.DiscoverAnswer](t, res); got.IMAP.Host != "imap.example.net" || got.SMTP.Host != "smtp.example.net" || !got.Guessed {
		t.Errorf("guessed %+v", got)
	}
	if _, err := f.run("accounts.discover", map[string]string{"email": "nobody"}, nil); failCode(err) != protocol.CodeResolveFailed {
		t.Errorf("no domain: %v", err)
	}
}

// accounts.discover also finds the CalDAV and CardDAV addresses (RFC 6764), so Add account shows
// them filled in, as on main; whether one is outside the domain is the add's question.
func TestDiscoverFindsTheCalendarAndContactsAddresses(t *testing.T) {
	f := newChangeFixture(t)
	f.env.Discover("example.org", "mail.example.org", 993, "smtp.example.org", 465)
	f.env.Accounts.Probe = func(_ context.Context, u *url.URL) (*url.URL, bool, bool) {
		switch u.String() {
		case "https://example.org/.well-known/caldav":
			found, _ := url.Parse("https://dav.example.org/cal/jo/")
			return found, true, true
		case "https://example.org/.well-known/carddav":
			found, _ := url.Parse("https://dav.provider.example/book/jo/")
			return found, true, true
		}
		return nil, false, true
	}
	res, err := f.run("accounts.discover", map[string]string{"email": "jo@example.org"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := payload[accountscmd.DiscoverAnswer](t, res)
	if got.CalDAV != "https://dav.example.org/cal/jo/" || got.CardDAV != "https://dav.provider.example/book/jo/" {
		t.Errorf("found %+v", got)
	}
	// What was found outside the domain is named, the mail servers inside it are not.
	if !slices.Equal(got.Outside, []string{"dav.provider.example"}) {
		t.Errorf("outside %v", got.Outside)
	}
	f.env.Discover("example.net", "imap.provider.example", 993, "smtp.example.net", 465)
	f.env.NoDAV()
	res, err = f.run("accounts.discover", map[string]string{"email": "jo@example.net"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.DiscoverAnswer](t, res); !slices.Equal(got.Outside, []string{"imap.provider.example"}) {
		t.Errorf("outside %v", got.Outside)
	}
}

// accounts.software is what the account's servers say they run, for the usage statistics the
// owner consented to: the IMAP server's ID, and the DAV servers' Server header; the app's own. It
// answers what they said when last asked: the first read asks them in the background, and a later
// one answers what they said.
func TestSoftwareIsWhatTheServersSayTheyRun(t *testing.T) {
	f := newSettingsFixture(t)
	f.imap.Identify(map[string]string{"name": "Dovecot", "version": "2.4.1"})
	a := f.add(imapserver.Password)
	var got accountscmd.SoftwareAnswer
	wait.Until(t, "what the servers say answered", func() bool {
		res, err := f.run("accounts.software", map[string]string{"account": string(a.ID)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		got = payload[accountscmd.SoftwareAnswer](t, res)
		return got.Mail.Name != ""
	})
	if got.Mail.Name != "Dovecot" || got.Mail.Version != "2.4.1" || got.Calendars.Name != "" || got.Contacts.Name != "" || got.Checking {
		t.Errorf("software %+v", got)
	}
	if s, _ := f.registry.Lookup("accounts.software"); s.Class != protocol.ClassRead || !s.NotForAgents || s.CLIPath != "" {
		t.Errorf("accounts.software %+v", s.Command)
	}
	if _, err := f.run("accounts.software", map[string]string{"account": "nobody"}, nil); failCode(err) != protocol.CodeNotFound {
		t.Errorf("no such account: %v", err)
	}
}

// The new commands' classes: what changes an account is the accounts class, the gate asking; the
// account's settings are read; the form's lookup is the app's alone.
func TestTheSettingsCommandsClasses(t *testing.T) {
	f := newSettingsFixture(t)
	for _, name := range []string{"accounts.set", "accounts.dav_confirm"} {
		if s, _ := f.registry.Lookup(name); s.Class != protocol.ClassAccounts || s.Confirm == nil {
			t.Errorf("%s is %s", name, s.Class)
		}
	}
	if s, _ := f.registry.Lookup("accounts.get"); s.Class != protocol.ClassRead || s.NotForAgents {
		t.Errorf("accounts.get %+v", s.Command)
	}
	if s, _ := f.registry.Lookup("accounts.discover"); s.Class != protocol.ClassRead || !s.NotForAgents || s.CLIPath != "" {
		t.Errorf("accounts.discover %+v", s.Command)
	}
	spec, _ := f.registry.Lookup("accounts.set")
	ask := spec.Confirm(commands.Request{Params: password(model.Account{ID: "x"}, "hunter2-distinctive")})
	if strings.Contains(ask.Text+string(ask.Report), "hunter2-distinctive") {
		t.Errorf("asked %+v", ask)
	}
}

func (f *changeFixture) calendarNames() []string {
	f.t.Helper()
	list, err := f.env.DAV.Calendars(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	var names []string
	for _, c := range list {
		names = append(names, c.Name)
	}
	slices.Sort(names)
	return names
}

func (f *changeFixture) refreshCalendars(a model.Account) {
	f.t.Helper()
	if err := f.env.DAV.RefreshParts(wait.Context(f.t), f.stored(a.ID), true, false); err != nil {
		f.t.Fatal(err)
	}
}

func payloadJSON(t *testing.T, res commands.Result) string {
	t.Helper()
	b, err := json.Marshal(res.Payload)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// oldPassword keeps a password the servers do not take in place of the account's.
func (f *changeFixture) oldPassword(id model.AccountID) {
	f.t.Helper()
	if err := f.env.Secrets().Set(accountservice.PasswordKey(id), model.NewSecret("an old password")); err != nil {
		f.t.Fatal(err)
	}
}

// kept is the account's password as kept for its servers.
func (f *changeFixture) kept(id model.AccountID) string {
	f.t.Helper()
	v, _, err := accountservice.ReadSecret(f.env.Secrets(), accountservice.PasswordKey(id), f.stored(id))
	if err != nil {
		f.t.Fatal(err)
	}
	return v.Reveal()
}

// setting is the params of accounts.set for one of the account's settings, named as the command
// line names it.
func setting(a model.Account, name, value string) map[string]string {
	param := map[string]string{"sender-name": "sender_name", "username": "user", "calendar-address": "caldav",
		"contacts-address": "carddav"}[name]
	if param == "" {
		param = name
	}
	return map[string]string{"account": string(a.ID), param: value}
}

// password is the params of accounts.set for the account's password, which is a param of its own.
func password(a model.Account, value string) map[string]string {
	return map[string]string{"account": string(a.ID), "password": value}
}

// The user name is proven with both servers before it is kept: one they refuse keeps nothing; one
// they take is kept, and answered as the account's settings show it.
func TestSetUsernameIsCheckedBeforeItIsKept(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	if _, err := f.run("accounts.set", setting(a, "username", "somebody-else"), nil); failCode(err) != protocol.CodeSignInNeeded {
		t.Fatalf("a refused user name: %v", err)
	}
	if got := f.stored(a.ID).User; got != imapserver.User {
		t.Errorf("a refused user name was kept: %q", got)
	}
	res, err := f.run("accounts.set", setting(a, "username", imapserver.User), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.DetailsAnswer](t, res).Account; got.User != imapserver.User {
		t.Errorf("answered %+v", got)
	}
	// Blank is the address, as when the account was added.
	if _, err := f.run("accounts.set", setting(a, "username", " "), nil); err != nil {
		t.Fatal(err)
	}
	if got := f.stored(a.ID).User; got != a.Email {
		t.Errorf("a blank user name became %q, not the address %q", got, a.Email)
	}
}

// A mail server is proven with the account's password before it is kept: one that cannot be reached
// keeps nothing (server_failed); one that takes the password is kept, with the port and security
// as written, and the account's syncer follows.
func TestSetServersAreCheckedBeforeTheyAreKept(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	other := imapserver.Start(t, imapserver.Options{})
	gone := imapserver.Start(t, imapserver.Options{})
	goneAt := net.JoinHostPort(gone.Host(), strconv.Itoa(int(gone.Port())))
	gone.Stop()
	if _, err := f.run("accounts.set", setting(a, "imap", goneAt+"/plain-loopback"), nil); failCode(err) != protocol.CodeServerFailed {
		t.Fatalf("a server that is not there: %v", err)
	}
	if got := f.stored(a.ID).IMAP; got != a.IMAP {
		t.Errorf("an unreachable server was kept: %+v", got)
	}
	at := net.JoinHostPort(other.Host(), strconv.Itoa(int(other.Port())))
	res, err := f.run("accounts.set", setting(a, "imap", at+"/plain-loopback"), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := accountscmd.Server{Host: other.Host(), Port: int(other.Port()), Security: "plain-loopback"}
	if got := payload[accountscmd.DetailsAnswer](t, res).Account.IMAP; got != want {
		t.Errorf("answered %+v", got)
	}
	if got := f.stored(a.ID).IMAP; got.Host != other.Host() || got.Port != other.Port() {
		t.Errorf("kept %+v", got)
	}
	// The SMTP server the same way, here one that is the account's own.
	same := net.JoinHostPort(f.smtp.Host(), strconv.Itoa(int(f.smtp.Port())))
	if _, err := f.run("accounts.set", setting(a, "smtp", same+"/plain-loopback"), nil); err != nil {
		t.Fatal(err)
	}
}

// A password goes with the other settings in one call, checked with the servers it goes with; an
// empty one is refused before anything is asked or kept.
func TestSetPasswordGoesWithTheOtherSettings(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	f.oldPassword(a.ID)
	spec, _ := f.registry.Lookup("accounts.set")
	for _, params := range []map[string]string{password(a, ""), password(a, "  ")} {
		_, resolved, err := f.registry.Resolve("accounts.set", params)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := spec.Prepare(context.Background(), commands.Request{Params: resolved}); failCode(err) != protocol.CodeInvalidInput {
			t.Errorf("%v: prepared, %v", params, err)
		}
	}
	if _, err := f.run("accounts.set", map[string]string{"account": string(a.ID), "password": "wrong", "name": "Work"}, nil); failCode(err) != protocol.CodeSignInNeeded {
		t.Fatalf("a refused password: %v", err)
	}
	if got := f.stored(a.ID); got.Label != a.Label {
		t.Errorf("the name changed with a refused password: %q", got.Label)
	}
	if _, err := f.run("accounts.set", map[string]string{"account": string(a.ID), "password": imapserver.Password, "name": "Work"}, nil); err != nil {
		t.Fatal(err)
	}
	if f.kept(a.ID) != imapserver.Password {
		t.Error("the password was not kept")
	}
	if got := f.stored(a.ID); got.Label != "Work" {
		t.Errorf("the name is %q", got.Label)
	}
}

// Several settings are applied in one call, asked about in one question, and answered together.
func TestSetChangesSeveralSettingsTogether(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	params := map[string]string{"account": string(a.ID), "name": "Work", "sender_name": "Ann Smith", "initials": "AS", "user": imapserver.User}
	spec, resolved, err := f.registry.Resolve("accounts.set", params)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := spec.Prepare(context.Background(), commands.Request{Params: resolved})
	if err != nil {
		t.Fatal(err)
	}
	var report map[string]string
	if err := json.Unmarshal(spec.Confirm(commands.Request{Params: resolved, Prepared: prepared}).Report, &report); err != nil {
		t.Fatal(err)
	}
	if report["name"] != "Work" || report["sender_name"] != "Ann Smith" || report["initials"] != "AS" || report["user"] != imapserver.User {
		t.Errorf("the one question names %v", report)
	}
	res, err := f.run("accounts.set", params, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.DetailsAnswer](t, res).Account; got.Name != "Work" || got.SenderName != "Ann Smith" || got.Initials != "AS" {
		t.Errorf("answered %+v", got)
	}
	if got := f.stored(a.ID); got.Label != "Work" || got.DisplayName != "Ann Smith" || got.Initials != "AS" {
		t.Errorf("kept %+v", got)
	}
}

// One bad setting among several keeps none of them: one that cannot be written is refused before the
// owner is asked, one a server refuses when it is tried.
func TestSetOneBadSettingAmongSeveralKeepsNothing(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	spec, _ := f.registry.Lookup("accounts.set")
	bad := map[string]string{"account": string(a.ID), "name": "Work", "initials": "ABCD"}
	_, resolved, _ := f.registry.Resolve("accounts.set", bad)
	if _, err := spec.Prepare(context.Background(), commands.Request{Params: resolved}); failCode(err) != protocol.CodeInvalidInput {
		t.Errorf("prepared %v", err)
	}
	refused := map[string]string{"account": string(a.ID), "name": "Work", "sender_name": "Ann Smith", "user": "somebody-else"}
	if _, err := f.run("accounts.set", refused, nil); failCode(err) != protocol.CodeSignInNeeded {
		t.Fatalf("a refused user name: %v", err)
	}
	for _, params := range []map[string]string{bad, refused} {
		_, _ = f.run("accounts.set", params, nil)
		if got := f.stored(a.ID); got.Label != a.Label || got.DisplayName != a.DisplayName || got.User != a.User {
			t.Errorf("%v: kept %+v", params, got)
		}
	}
}

// An SMTP server that fails the check is not kept either.
func TestSetSMTPServerIsCheckedBeforeItIsKept(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	refusing := smtpserver.Start(t, smtpserver.Options{GreetingCode: 554})
	at := net.JoinHostPort(refusing.Host(), strconv.Itoa(int(refusing.Port())))
	if _, err := f.run("accounts.set", setting(a, "smtp", at+"/plain-loopback"), nil); failCode(err) != protocol.CodeServerFailed {
		t.Fatalf("a server that refuses the connection: %v", err)
	}
	if got := f.stored(a.ID).SMTP; got != a.SMTP {
		t.Errorf("a failing server was kept: %+v", got)
	}
}

// An account that signs in in the browser has its provider's servers and user name, and no
// password: those settings are refused before the owner is asked, and nothing changes; the account's
// own names and addresses are still its owner's.
func TestSetRefusesAnAccountThatSignsInInTheBrowserWhatIsItsProviders(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	// Signed in in the browser from here on: the store has it so, as a Microsoft account is.
	a.Auth, a.MailVia = model.AuthOAuth, model.MailViaGraph
	if err := f.env.Accounts.Store.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	for _, params := range []map[string]string{
		setting(a, "imap", "mail.example.org"), setting(a, "smtp", "mail.example.org"), setting(a, "username", "x"),
		password(a, "x"),
	} {
		spec, resolved, err := f.registry.Resolve("accounts.set", params)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := spec.Prepare(context.Background(), commands.Request{Params: resolved}); err == nil {
			t.Errorf("%v: prepared", params)
		}
		if _, err := f.run("accounts.set", params, nil); err == nil {
			t.Errorf("%v: changed", params)
		}
	}
	if got := f.stored(a.ID); got.IMAP != a.IMAP || got.SMTP != a.SMTP || got.User != a.User {
		t.Errorf("changed to %+v", got)
	}
	if _, err := f.run("accounts.set", setting(a, "name", "Work"), nil); err != nil {
		t.Errorf("a name: %v", err)
	}
}

// The question about a server says it is someone else's only for a host that is new and outside the
// address's domain: not for the same host on another port.
func TestSetAsksAboutAServerRunByAnotherOnlyWhenItIsNew(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password, func(a *model.Account) {
		a.IMAP = model.Endpoint{Host: "mail.hosting.example.net", Port: 993, Security: "tls"}
	})
	spec, _ := f.registry.Lookup("accounts.set")
	elsewhere := func(value string) string {
		_, resolved, err := f.registry.Resolve("accounts.set", setting(a, "imap", value))
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := spec.Prepare(context.Background(), commands.Request{Params: resolved})
		if err != nil {
			t.Fatal(err)
		}
		var report map[string]string
		if err := json.Unmarshal(spec.Confirm(commands.Request{Params: resolved, Prepared: prepared}).Report, &report); err != nil {
			t.Fatal(err)
		}
		return report["elsewhere"]
	}
	if got := elsewhere("mail.hosting.example.net:143/starttls"); got != "" {
		t.Errorf("the same host on another port is %q", got)
	}
	if got := elsewhere("imap.other.example.com"); got != "imap.other.example.com" {
		t.Errorf("a new host outside the domain is %q", got)
	}
}

// The account's own settings and its calendars' and contacts' addresses are kept together, in one
// call and one answer.
func TestSetOwnSettingsAndDAVAddressesTogether(t *testing.T) {
	f := newSettingsFixture(t)
	server := davserver.StartCalDAV(t, davserver.Options{})
	server.AddCalendar("New", davserver.Calendar{})
	a := f.add(imapserver.Password)
	params := map[string]string{"account": string(a.ID), "name": "Work", "caldav": server.URL("/").String(), "carddav": "https://card.example.org/"}
	res, err := f.run("accounts.set", params, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := payload[accountscmd.DetailsAnswer](t, res).Account
	if got.Name != "Work" || got.CalDAV != server.URL("/").String() || got.CardDAV != "https://card.example.org/" {
		t.Errorf("answered %+v", got)
	}
	f.refreshCalendars(f.stored(a.ID))
	if names := f.calendarNames(); !slices.Equal(names, []string{"New"}) {
		t.Errorf("calendars %v", names)
	}
}

// A calendars' address that is fine with a contacts' address that is not keeps neither, nor the
// account's own settings given with them.
func TestSetADAVAddressThatIsNotFineKeepsNothing(t *testing.T) {
	f := newSettingsFixture(t)
	a := f.add(imapserver.Password)
	params := map[string]string{"account": string(a.ID), "name": "Work", "caldav": "https://cal.example.org/", "carddav": "http://card.example.org/"}
	if _, err := f.run("accounts.set", params, nil); failCode(err) != protocol.CodeInvalidInput {
		t.Fatalf("got %v", err)
	}
	if got := f.get(a.ID); got.CalDAV != "" || got.CardDAV != "" || got.Name != "Example" {
		t.Errorf("kept %+v", got)
	}
}

// An account removed is not found, and is not brought back by a change.
func TestSetNeverBringsARemovedAccountBack(t *testing.T) {
	f := newSettingsFixture(t)
	a := f.add(imapserver.Password)
	if _, err := f.run("accounts.remove", map[string]string{"id": string(a.ID)}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("accounts.set", setting(a, "name", "Work"), nil); failCode(err) != protocol.CodeNotFound {
		t.Errorf("got %v", err)
	}
	if got := f.list(); len(got) != 0 {
		t.Errorf("listed %+v", got)
	}
}

// A password of nothing but white space is no password, as an empty one is none.
func TestSetAWhitespacePasswordIsInvalidInput(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	if _, err := f.run("accounts.set", password(a, " \n"), nil); failCode(err) != protocol.CodeInvalidInput {
		t.Errorf("got %v", err)
	}
}

// A user name or server is tried with the account's password: one it has none of is sign_in_needed.
func TestSetWithoutAKeptPasswordIsSignInNeeded(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	if err := f.env.Secrets().Remove(accountservice.PasswordKey(a.ID)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("accounts.set", setting(a, "username", "other"), nil); failCode(err) != protocol.CodeSignInNeeded {
		t.Errorf("got %v", err)
	}
}

// Both servers moved to hosts outside the address's domain are both named in the question.
func TestSetNamesEveryNewHostOutsideTheDomain(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	spec, _ := f.registry.Lookup("accounts.set")
	_, resolved, err := f.registry.Resolve("accounts.set", map[string]string{"account": string(a.ID), "imap": "imap.other.example.com", "smtp": "smtp.other.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := spec.Prepare(context.Background(), commands.Request{Params: resolved})
	if err != nil {
		t.Fatal(err)
	}
	var report map[string]string
	if err := json.Unmarshal(spec.Confirm(commands.Request{Params: resolved, Prepared: prepared}).Report, &report); err != nil {
		t.Fatal(err)
	}
	if got := report["elsewhere"]; !strings.Contains(got, "imap.other.example.com") || !strings.Contains(got, "smtp.other.example.com") {
		t.Errorf("elsewhere %q", got)
	}
}

// failingDrop is the calendars and contacts beside the mail, whose dropping of a side's data fails.
type failingDrop struct {
	accountscmd.DAVSettings
	sides []bool
}

func (d *failingDrop) SideChanged(_ context.Context, _ model.Account, calendars bool) error {
	d.sides = append(d.sides, calendars)
	return errors.New("the store is full")
}

// What fails after the settings are kept leaves them kept, and is answered as kept: the syncers are
// told, the other side's drop is tried too, and the failure is logged, the next refresh dropping what
// is left.
func TestSetAFailureAfterTheChangeIsKeptAnswersItKept(t *testing.T) {
	drop := &failingDrop{}
	f := newSettingsFixtureWith(t, func(d accountscmd.DAVSettings) accountscmd.DAVSettings {
		drop.DAVSettings = d
		return drop
	})
	a := f.add(imapserver.Password, func(a *model.Account) { a.CalDAV, a.CardDAV = "https://cal.example.org/", "https://card.example.org/" })
	res, err := f.run("accounts.set", map[string]string{"account": string(a.ID), "sender_name": "Ann Smith", "caldav": "", "carddav": ""}, nil)
	if err != nil {
		t.Fatalf("the settings were kept, and the answer is an error: %v", err)
	}
	if got := payload[accountscmd.DetailsAnswer](t, res); got.Account.SenderName != "Ann Smith" || !got.Account.CalDAVOff || !got.Account.CardDAVOff {
		t.Errorf("answered %+v", got)
	}
	if !slices.Equal(drop.sides, []bool{true, false}) || len(res.Log) == 0 {
		t.Errorf("the drops tried: %v, logged %v", drop.sides, res.Log)
	}
	if syncer, ok := f.env.Coordinator.Syncer(a.ID); !ok || syncer.Account().DisplayName != "Ann Smith" {
		t.Error("the account's syncers were not told")
	}
}

// question is the question accounts.set asks for params, and its report.
func (f *changeFixture) question(params map[string]string) (protocol.Ask, map[string]any, any) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve("accounts.set", params)
	if err != nil {
		f.t.Fatal(err)
	}
	prepared, err := spec.Prepare(context.Background(), commands.Request{Params: resolved})
	if err != nil {
		f.t.Fatal(err)
	}
	ask := spec.Confirm(commands.Request{Params: resolved, Prepared: prepared})
	var report map[string]any
	if err := json.Unmarshal(ask.Report, &report); err != nil {
		f.t.Fatal(err)
	}
	return ask, report, prepared
}

// A calendars or contacts address on a host outside the address's domain gets the password: the
// question says so before the names, and its report names the host; an http address on this
// computer is said to be sent it unencrypted.
func TestSetAsksAboutADAVAddressElsewhere(t *testing.T) {
	f := newSettingsFixture(t)
	a := f.add(imapserver.Password)
	ask, report, _ := f.question(map[string]string{"account": string(a.ID), "name": strings.Repeat("N", 90),
		"caldav": "https://dav.other.example.com/cal/", "carddav": "http://127.0.0.1:8008/"})
	if report["elsewhere"] != "dav.other.example.com" || report["unencrypted"] != "127.0.0.1" {
		t.Errorf("report %v", report)
	}
	if i, n := strings.Index(ask.Text, "is sent its password"), strings.Index(ask.Text, "NNN"); i < 0 || n < i {
		t.Errorf("the password's host does not come first: %q", ask.Text)
	}
}

// A calendars or contacts address with a user name or password in it, or a fragment, is refused
// before the owner is asked: what precedes an @ is no host.
func TestSetRefusesADAVAddressWithAUserInIt(t *testing.T) {
	f := newSettingsFixture(t)
	a := f.add(imapserver.Password)
	spec, _ := f.registry.Lookup("accounts.set")
	for _, bad := range []string{"https://dav.example.org@attacker.example/", "https://me:secret@dav.example.org/", "https://dav.example.org/#x"} {
		_, resolved, err := f.registry.Resolve("accounts.set", setting(a, "calendar-address", bad))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := spec.Prepare(context.Background(), commands.Request{Params: resolved}); failCode(err) != protocol.CodeInvalidInput {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// A name, sender name or user name past its length is refused before the owner is asked.
func TestSetRefusesAValueTooLong(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	spec, _ := f.registry.Lookup("accounts.set")
	for _, p := range []string{"name", "sender_name", "user"} {
		_, resolved, err := f.registry.Resolve("accounts.set", map[string]string{"account": string(a.ID), p: strings.Repeat("x", 300)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := spec.Prepare(context.Background(), commands.Request{Params: resolved}); failCode(err) != protocol.CodeInvalidInput {
			t.Errorf("%s: %v", p, err)
		}
	}
}

// A server's port and security are said when they change, an unencrypted one so.
func TestSetSaysAServersPortAndSecurityWhenTheyChange(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	ask, _, _ := f.question(setting(a, "imap", a.IMAP.Host+":1993/plain-loopback"))
	if !strings.Contains(ask.Text, "1993") {
		t.Errorf("asked %q", ask.Text)
	}
	if ask, _, _ := f.question(setting(a, "username", "")); strings.Contains(ask.Text, "port") {
		t.Errorf("no server given, and asked %q", ask.Text)
	}
}

// Blanking an address whose side holds changes not on the server yet asks first, whoever calls,
// with how many are lost.
func TestSetBlankingAnAddressSaysWhatIsLost(t *testing.T) {
	f := newSettingsFixture(t)
	server := davserver.StartCalDAV(t, davserver.Options{})
	server.AddCalendar("Old", davserver.Calendar{})
	a := f.add(imapserver.Password, func(a *model.Account) { a.CalDAV = server.URL("/").String() })
	f.refreshCalendars(a)
	cals, err := f.env.DAV.Calendars(context.Background())
	if err != nil || len(cals) == 0 {
		t.Fatalf("calendars %v, %v", cals, err)
	}
	start := time.Now().Add(2 * time.Hour)
	if _, err := f.env.DAV.CreateEvent(context.Background(), model.EventDetails{Title: "One", Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour))}, nil, cals[0].ID); err != nil {
		t.Fatal(err)
	}
	ask, report, prepared := f.question(setting(a, "calendar-address", ""))
	if report["unsent_calendars"] != float64(1) || !strings.Contains(ask.Text, "1 event change") {
		t.Errorf("asked %q, %v", ask.Text, report)
	}
	if m, ok := prepared.(interface{ MustAsk() bool }); !ok || !m.MustAsk() {
		t.Error("an owner's app is not asked")
	}
}

// An account that signs in in the browser takes no calendars or contacts address: its provider's
// token goes to no DAV host.
func TestSetRefusesADAVAddressForABrowserSignIn(t *testing.T) {
	f := newSettingsFixture(t)
	a := f.add(imapserver.Password)
	a.Auth, a.MailVia = model.AuthOAuth, model.MailViaGraph
	if err := f.env.Accounts.Store.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("accounts.set", setting(a, "calendar-address", "https://dav.example.org/"), nil); failCode(err) != protocol.CodeInvalidInput {
		t.Errorf("got %v", err)
	}
}

// pushes is the push to the phone, as accounts.set tells it.
type pushes struct{ changed, moved []model.Account }

func (p *pushes) AccountChanged(_ context.Context, a model.Account) { p.changed = append(p.changed, a) }
func (p *pushes) MailboxChanged(_ context.Context, a model.Account) error {
	p.moved = append(p.moved, a)
	return nil
}

// Push follows the account: a new name is taken into its registration, another mailbox (a new user
// name) has push made again there.
func TestSetTellsPushOfTheAccount(t *testing.T) {
	f := newChangeFixture(t)
	p := &pushes{}
	deps := accountscmd.Deps{Accounts: f.env.Accounts, Mail: f.env.Coordinator, Push: p}
	f.registry = commands.NewRegistry()
	for _, s := range slices.Concat(accountscmd.Read(f.env.Coordinator, nil), accountscmd.Settings(deps)) {
		f.registry.Add(s)
	}
	a := f.add(imapserver.Password)
	if _, err := f.run("accounts.set", setting(a, "name", "Work"), nil); err != nil {
		t.Fatal(err)
	}
	if len(p.changed) != 1 || p.changed[0].Label != "Work" || len(p.moved) != 0 {
		t.Errorf("told %+v", p)
	}
	other := imapserver.Start(t, imapserver.Options{})
	if _, err := f.run("accounts.set", setting(a, "imap", "localhost:"+strconv.Itoa(int(other.Port()))+"/plain-loopback"), nil); err != nil {
		t.Fatal(err)
	}
	if len(p.moved) != 1 || p.moved[0].IMAP.Host != "localhost" {
		t.Errorf("told %+v", p)
	}
}

// An account removed while its change is being checked stays removed: the change is not_found.
func TestSetWhileTheAccountIsRemoved(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	f.imap.OnLogin(func() {
		if err := f.env.Accounts.Store.RemoveAccount(context.Background(), a.ID); err != nil {
			t.Error(err)
		}
	})
	if _, err := f.run("accounts.set", map[string]string{"account": string(a.ID), "password": imapserver.Password}, nil); failCode(err) != protocol.CodeNotFound {
		t.Fatalf("got %v", err)
	}
	if list := f.list(); len(list) != 0 {
		t.Errorf("accounts %+v", list)
	}
}

// A user name the servers refuse, given with a calendars address left blank, drops nothing and keeps
// no address off.
func TestSetARefusedServerCheckDropsNothing(t *testing.T) {
	f := newSettingsFixture(t)
	server := davserver.StartCalDAV(t, davserver.Options{})
	server.AddCalendar("Old", davserver.Calendar{})
	a := f.add(imapserver.Password, func(a *model.Account) { a.CalDAV = server.URL("/").String() })
	if _, err := f.run("accounts.set", map[string]string{"account": string(a.ID), "user": "somebody-else", "caldav": ""}, nil); failCode(err) != protocol.CodeSignInNeeded {
		t.Fatalf("got %v", err)
	}
	if names := f.calendarNames(); !slices.Equal(names, []string{"Old"}) {
		t.Errorf("calendars after the refusal %v", names)
	}
	if got := f.get(a.ID); got.CalDAV != server.URL("/").String() || got.CalDAVOff {
		t.Errorf("kept %+v", got)
	}
}

// accounts.set keeps Use JMAP, on until turned off; accounts.get and accounts.list say whether the
// server offers JMAP, so the setting is shown only then.
func TestSetUseJMAPKeepsItAndTheOfferIsTold(t *testing.T) {
	f := newChangeFixture(t)
	a := f.add(imapserver.Password)
	if got := f.get(a.ID); got.JMAPOffered || !got.UseJMAP {
		t.Fatalf("before any answer: offered %v, use %v", got.JMAPOffered, got.UseJMAP)
	}
	if err := f.env.Accounts.SetJMAPOffered(context.Background(), a.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := f.list(); len(got) != 1 || !got[0].JMAPOffered {
		t.Fatalf("listed %+v, want the offer", got)
	}
	res, err := f.run("accounts.set", setting(a, "use_jmap", "no"), &owner{answers: []bool{true}})
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.DetailsAnswer](t, res).Account; !got.JMAPOffered || got.UseJMAP {
		t.Fatalf("answered offered %v, use %v", got.JMAPOffered, got.UseJMAP)
	}
	if on, err := f.env.Accounts.UseJMAP(context.Background(), a.ID); err != nil || on {
		t.Fatalf("Use JMAP kept as %v (%v)", on, err)
	}
	if _, err := f.run("accounts.set", setting(a, "use_jmap", "yes"), &owner{answers: []bool{true}}); err != nil {
		t.Fatal(err)
	}
	if got := f.get(a.ID); !got.UseJMAP {
		t.Fatal("Use JMAP not turned on again")
	}
	if _, err := f.run("accounts.set", setting(a, "use_jmap", "perhaps"), nil); err == nil {
		t.Fatal("a value that is no yes or no was taken")
	}
}
