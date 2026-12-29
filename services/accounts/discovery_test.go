// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/gmail"
)

// Finding the servers of a new address: mail by SRV and the usual names, DAV by SRV and
// well-known, JMAP by a probe, Gmail by its MX.
func TestDiscovery(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	discover := func(r doh.Resolver, email string) accounts.Discovery {
		t.Helper()
		d, err := accounts.Discover(ctx, r, email)
		if err != nil {
			t.Fatalf("Discover(%q): %v", email, err)
		}
		return d
	}
	davAt := func(host string) accounts.DAVFound { return accounts.DAVFound{URL: host} }

	if !t.Run("mail: SRV first by priority, then the usual names, hostile targets ignored, a failing resolver guesses", func(t *testing.T) {
		r := &fakes.DoH{}
		r.SetSRV("_imaps._tcp.example.org",
			doh.SRV{Target: "backup.example.org.", Port: 993, Priority: 20}, doh.SRV{Target: "mail.example.org.", Port: 993, Priority: 10})
		r.SetSRV("_submissions._tcp.example.org", doh.SRV{Target: "smtp.example.org.", Port: 465})
		r.SetSRV("_submission._tcp.plain.example", doh.SRV{Target: "relay.plain.example.", Port: 587})
		r.SetSRV("_imaps._tcp.none.example", doh.SRV{Target: ".", Port: 0})
		r.SetSRV("_imaps._tcp.hostile.example", doh.SRV{Target: "evil host\r\n.example.", Port: 993}, doh.SRV{Target: "mail.hostile.example", Port: 0})

		found := discover(r, "jk@Example.org")
		if found.IMAP != (model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}) ||
			found.SMTP != (model.Endpoint{Host: "smtp.example.org", Port: 465, Security: "tls"}) || found.OutsideDomain || found.Guessed {
			t.Errorf("SRV: %+v", found)
		}
		plain := discover(r, "a@plain.example")
		if plain.IMAP.Host != "imap.plain.example" || plain.SMTP != (model.Endpoint{Host: "relay.plain.example", Port: 587, Security: "starttls"}) || !plain.Guessed {
			t.Errorf("one side named: %+v", plain)
		}
		if none := discover(r, "a@none.example"); none.IMAP.Host != "imap.none.example" || none.SMTP.Host != "smtp.none.example" || !none.Guessed {
			t.Errorf("a refused record: %+v", none)
		}
		if host := discover(r, "a@hostile.example").IMAP.Host; host != "imap.hostile.example" {
			t.Errorf("a hostile target was used: %q", host)
		}
		for _, name := range r.Asked() {
			if strings.Contains(name, "jk") || strings.Contains(name, "@") {
				t.Errorf("asked %q", name)
			}
		}
		down := discover(&fakes.DoH{Err: errors.New("the network is down")}, "jk@example.org")
		if down.IMAP.Host != "imap.example.org" || down.SMTP.Host != "smtp.example.org" || !down.Guessed {
			t.Errorf("a failing resolver: %+v", down)
		}
	}) {
		return
	}

	if !t.Run("servers off the domain are said to be, an ended context ends it, an address without a domain finds nothing", func(t *testing.T) {
		r := &fakes.DoH{}
		r.SetSRV("_imaps._tcp.example.org", doh.SRV{Target: "imap.hoster.example.", Port: 993})
		r.SetSRV("_imaps._tcp.sub.example", doh.SRV{Target: "mail.sub.example.", Port: 993})
		r.SetSRV("_submissions._tcp.sub.example", doh.SRV{Target: "x.mail.sub.example.", Port: 465})
		r.SetSRV("_imaps._tcp.evil.example", doh.SRV{Target: "notevil.example.", Port: 993})
		for email, want := range map[string]bool{"a@example.org": true, "a@sub.example": false, "a@evil.example": true} {
			if got := discover(r, email).OutsideDomain; got != want {
				t.Errorf("%s: OutsideDomain = %v", email, got)
			}
		}
		gone, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := accounts.Discover(gone, &fakes.DoH{}, "jk@example.org"); !errors.Is(err, context.Canceled) {
			t.Errorf("an ended context: %v", err)
		}
		for _, email := range []string{"nobody", "a@", "a@localhost", "a@exa mple.org", "a@-bad.example", "a@b..example", "a@b.example\r\nX"} {
			r := &fakes.DoH{}
			if _, err := accounts.Discover(ctx, r, email); !errors.Is(err, accounts.ErrNoDomain) || len(r.Asked()) != 0 {
				t.Errorf("%q: %v, asked %v", email, err, r.Asked())
			}
		}
	}) {
		return
	}

	if !t.Run("DAV: SRV target, its own record per service, well-known on the domain, the IMAP host last and trusted", func(t *testing.T) {
		for _, s := range services {
			a := davAccount("jk@example.org", "imap.example.org")
			r := &fakes.DoH{}
			r.SetSRV("_"+s.name+"s._tcp.example.org", doh.SRV{Target: "dav.example.org.", Port: 8443})
			wk := "https://dav.example.org:8443/.well-known/" + s.name
			p := &probe{answers: map[string]string{wk: "https://dav.example.org:8443/dav/"}}
			if found, ok := find(s.service, a, r, p.ask); !ok || found != davAt("https://dav.example.org:8443/dav/") || !slices.Equal(p.seen(), []string{wk}) {
				t.Errorf("%s SRV: %+v %v asked %v", s.name, found, ok, p.seen())
			}
			on := &probe{answers: map[string]string{"https://example.org/.well-known/" + s.name: "https://example.org/dav/"}}
			if found, ok := find(s.service, a, &fakes.DoH{}, on.ask); !ok || found.URL != "https://example.org/dav/" {
				t.Errorf("%s well-known: %+v", s.name, found)
			}
			last := &probe{answers: map[string]string{"https://imap.example.org/.well-known/" + s.name: "https://imap.example.org/dav/"}}
			want := []string{"https://example.org/.well-known/" + s.name, "https://imap.example.org/.well-known/" + s.name}
			if found, ok := find(s.service, a, &fakes.DoH{}, last.ask); !ok || found.URL != "https://imap.example.org/dav/" || !slices.Equal(last.seen(), want) {
				t.Errorf("%s IMAP host last: %+v asked %v", s.name, found, last.seen())
			}
			if found, ok := find(s.service, a, &fakes.DoH{}, (&probe{}).ask); ok {
				t.Errorf("%s: found %+v with nothing answering", s.name, found)
			}
			hosted := davAccount("bo@corp.example.org", "mail.host.example.net")
			trusted := &probe{answers: map[string]string{"https://mail.host.example.net/.well-known/" + s.name: "https://mail.host.example.net/dav/"}}
			if found, ok := find(s.service, hosted, &fakes.DoH{}, trusted.ask); !ok || found != davAt("https://mail.host.example.net/dav/") {
				t.Errorf("%s: the IMAP host is not trusted: %+v", s.name, found)
			}
			away := &probe{answers: map[string]string{"https://example.org/.well-known/" + s.name: "https://dav.other.example.net/dav/"}}
			if found, ok := find(s.service, a, &fakes.DoH{}, away.ask); !ok || !found.OffDomain {
				t.Errorf("%s: a redirect elsewhere is on the domain: %+v", s.name, found)
			}
			catchAll := realProbe(&byHost{statuses: map[string]int{"example.org": 200, "imap.example.org": 401}})
			if found, ok := find(s.service, a, &fakes.DoH{}, catchAll); !ok || found.URL != "https://imap.example.org/.well-known/"+s.name {
				t.Errorf("%s: a catch-all website won: %+v", s.name, found)
			}
		}
		r := &fakes.DoH{}
		r.SetSRV("_carddavs._tcp.example.org", doh.SRV{Target: "dav.example.org.", Port: 8443})
		p := &probe{}
		find(accounts.CalDAV, davAccount("jk@example.org", "imap.example.org"), r, p.ask)
		if !slices.Equal(p.seen(), []string{"https://example.org/.well-known/caldav", "https://imap.example.org/.well-known/caldav"}) {
			t.Errorf("CalDAV asked CardDAV's record: %v", p.seen())
		}
	}) {
		return
	}

	if !t.Run("DAV at an add: asked about before any password, a side switched off is not looked for, an address on the domain is filled in", func(t *testing.T) {
		h.fresh(t)
		saved := h.service.DoH
		t.Cleanup(func() { h.service.DoH, h.service.Probe = saved, (&probe{}).ask })
		r := &fakes.DoH{}
		r.SetSRV("_caldavs._tcp.example.org", doh.SRV{Target: "dav.other.example.net.", Port: 443})
		h.service.DoH = r
		seen := &byHost{statuses: map[string]int{"dav.other.example.net": 401}}
		h.service.Probe = realProbe(seen)
		sessions := len(h.imap.SessionStarts())
		_, err := h.service.Add(ctx, h.request(imapserver.Password))
		var consent *accounts.NeedsConsentError
		if !errors.As(err, &consent) || !slices.Equal(consent.Hosts, []string{"dav.other.example.net"}) {
			t.Fatalf("err = %v", err)
		}
		if len(h.imap.SessionStarts()) != sessions || len(h.list(t)) != 0 {
			t.Error("a password went out or an account was kept before the yes")
		}
		for _, q := range seen.requests() {
			if q.Header.Get("Authorization") != "" {
				t.Errorf("a credential went to %s", q.URL.Hostname())
			}
		}
		yes := h.request(imapserver.Password)
		yes.ConsentOutsideDomain = true
		if a, err := h.service.Add(ctx, yes); err != nil || a.CalDAV != "https://dav.other.example.net/.well-known/caldav" || a.CalDAVUnconfirmed != "" {
			t.Errorf("with consent: %+v %v", a, err)
		}

		h.fresh(t)
		p := &probe{}
		h.service.Probe = p.ask
		off := h.request(imapserver.Password)
		off.NoCalendars, off.NoContacts, off.CalDAV = true, true, "https://cal.example.org/dav/"
		if a, err := h.service.Add(ctx, off); err != nil || !a.CalDAVOff || !a.CardDAVOff || a.CalDAV != off.CalDAV || len(p.seen()) != 0 {
			t.Errorf("sides switched off: %+v %v asked %v", a, err, p.seen())
		}
		turnedOff, graph := davAccount("jk@example.org", "imap.example.org"), davAccount("jk@example.org", "imap.example.org")
		turnedOff.CalDAVOff, turnedOff.CardDAVOff = true, true
		graph.CalendarVia, graph.ContactsVia = model.CalendarViaGraph, model.ContactsViaGraph
		for _, a := range []model.Account{turnedOff, graph} {
			if got, _ := h.service.LookForDAV(ctx, a); !reflect.DeepEqual(got, a) || len(p.seen()) != 0 {
				t.Errorf("looked for DAV where none is wanted: %+v asked %v", got, p.seen())
			}
		}

		h.fresh(t)
		cal, book := davserver.StartCalDAV(t, davserver.Options{}), davserver.StartCardDAV(t, davserver.Options{})
		cal.AddCalendar("Work", davserver.Calendar{})
		r2 := &fakes.DoH{}
		r2.SetSRV("_caldavs._tcp.example.org", doh.SRV{Target: "127.0.0.1.", Port: port(t, cal.URL("/"))})
		r2.SetSRV("_carddavs._tcp.example.org", doh.SRV{Target: "127.0.0.1.", Port: port(t, book.URL("/"))})
		h.service.DoH, h.service.Probe = r2, plainLoopback
		added, err := h.service.AddAccount(ctx, h.request(imapserver.Password))
		if err != nil {
			t.Fatal(err)
		}
		a := added.Account
		if len(added.Refused) != 0 {
			t.Errorf("servers that answered are told as refused: %+v", added.Refused)
		}
		if a.CalDAV != cal.URL("/principals/jk/").String() || a.CalDAVOff || a.CalDAVUnconfirmed != "" {
			t.Errorf("a calendar behind the address: %q off %v", a.CalDAV, a.CalDAVOff)
		}
		if a.CardDAV == "" || !a.CardDAVOff {
			t.Errorf("nothing behind the address book is kept off: %q off %v", a.CardDAV, a.CardDAVOff)
		}

		h.fresh(t)
		wrong := davserver.StartCalDAV(t, davserver.Options{Password: "another"})
		wrong.AddCalendar("Work", davserver.Calendar{})
		r3 := &fakes.DoH{}
		r3.SetSRV("_caldavs._tcp.example.org", doh.SRV{Target: "127.0.0.1.", Port: port(t, wrong.URL("/"))})
		h.service.DoH = r3
		added, err = h.service.AddAccount(ctx, h.request(imapserver.Password))
		if a := added.Account; err != nil || a.CalDAV == "" || a.CalDAVOff || len(h.list(t)) != 1 {
			t.Errorf("a DAV server that cannot be asked failed the add: %+v %v", a, err)
		}
		// The owner is told at once which side the server refused, not only once sync runs.
		if len(added.Refused) != 1 || added.Refused[0].Service != accounts.CalDAV || added.Refused[0].Err == nil {
			t.Errorf("the refused calendar is not told: %+v", added.Refused)
		}

		// An address book address the server refuses (one cut short, as typed in a hurry) is told too.
		h.fresh(t)
		h.service.DoH = &fakes.DoH{}
		books := davserver.StartCardDAV(t, davserver.Options{})
		cut := h.request(imapserver.Password)
		cut.CardDAV = books.URL("/.we").String()
		added, err = h.service.AddAccount(ctx, cut)
		if err != nil || added.Account.CardDAV == "" || added.Account.CardDAVOff {
			t.Errorf("a refused address book failed the add or was turned off: %+v %v", added.Account, err)
		}
		if len(added.Refused) != 1 || added.Refused[0].Service != accounts.CardDAV {
			t.Errorf("the refused address book is not told: %+v", added.Refused)
		}
	}) {
		return
	}

	if !t.Run("DAV: given addresses are kept unlooked-up, bad ones refused, existence is known or unknown, the password goes to named hosts", func(t *testing.T) {
		h.fresh(t)
		cal, book := davserver.StartCalDAV(t, davserver.Options{}), davserver.StartCardDAV(t, davserver.Options{})
		cal.AddCalendar("Work", davserver.Calendar{})
		p := &probe{}
		h.service.Probe = p.ask
		r := h.request(imapserver.Password)
		r.CalDAV, r.CardDAV = cal.URL("/").String(), " "+book.URL("/").String()+" "
		a, err := h.service.Add(ctx, r)
		if err != nil || a.CalDAV != cal.URL("/").String() || a.CalDAVOff || a.CardDAV != book.URL("/").String() || !a.CardDAVOff || len(p.seen()) != 0 {
			t.Errorf("given addresses: %+v %v looked up %v", a, err, p.seen())
		}
		for _, bad := range []string{"dav.example.org", "http://dav.example.org/", "ftp://dav.example.org/", "https:///x", "https://dav.example.org@attacker.example/", "https://me:secret@dav.example.org/", "https://dav.example.org/#x"} {
			h.fresh(t)
			r := h.request(imapserver.Password)
			r.CalDAV = bad
			if _, err := h.service.Add(ctx, r); !errors.Is(err, accounts.ErrBadDAVAddress) || len(h.list(t)) != 0 {
				t.Errorf("%q: err = %v", bad, err)
			}
		}
		if found, known := exist(accounts.CalDAV, cal.URL("/"), "secret"); !found || !known {
			t.Errorf("a calendar: %v %v", found, known)
		}
		empty := davserver.StartCalDAV(t, davserver.Options{})
		if found, known := exist(accounts.CalDAV, empty.URL("/"), "secret"); found || !known {
			t.Errorf("no calendar: %v %v", found, known)
		}
		books := davserver.StartCardDAV(t, davserver.Options{})
		books.AddBook("Contacts", false)
		if found, known := exist(accounts.CardDAV, books.URL("/"), "secret"); !found || !known {
			t.Errorf("an address book: %v %v", found, known)
		}
		if found, known := exist(accounts.CardDAV, book.URL("/"), "secret"); found || !known {
			t.Errorf("no address book: %v %v", found, known)
		}
		if _, known := exist(accounts.CalDAV, cal.URL("/"), "wrong"); known {
			t.Error("a refused password told something")
		}
		gone := httptest.NewServer(http.NotFoundHandler())
		at, _ := url.Parse(gone.URL)
		gone.Close()
		if _, known := exist(accounts.CalDAV, at, "secret"); known {
			t.Error("an unreachable server told something")
		}
		dav, _ := url.Parse("https://dav.example.net/dav/")
		if got := accounts.DAVHosts(dav, davAccount("jk@example.org", "imap.example.org")); !slices.Equal(got, []string{"imap.example.org", "smtp.example.org", "dav.example.net"}) {
			t.Errorf("the password goes to %v", got)
		}
		browser := davAccount("jk@example.org", "imap.example.org")
		browser.Auth = model.AuthOAuth
		if got := accounts.DAVHosts(dav, browser); len(got) != 0 {
			t.Errorf("a browser sign-in's token goes to %v", got)
		}
	}) {
		return
	}

	if !t.Run("settled-ness: no answer, cut short, an SRV target with none or a failing lookup are unsettled, another host answering is settled", func(t *testing.T) {
		a := davAccount("jk@example.org", "imap.example.org")
		h.service.Probe = (&probe{deaf: true}).ask
		if got, settled := h.service.LookForDAV(ctx, a); settled || got.CalDAV != "" || got.CardDAV != "" {
			t.Errorf("a lookup that got no answer: settled %v, %+v", settled, got)
		}
		gone, cancel := context.WithCancel(ctx)
		cancel()
		if _, ok, settled := accounts.FindDAV(gone, accounts.CalDAV, a, &fakes.DoH{}, (&probe{}).ask); ok || settled {
			t.Errorf("cut short: %v %v", ok, settled)
		}
		r := &fakes.DoH{}
		r.SetSRV("_caldavs._tcp.example.org", doh.SRV{Target: "dav.example.org.", Port: 443})
		silent := &probe{silent: map[string]bool{"https://dav.example.org/.well-known/caldav": true}}
		if _, ok, settled := accounts.FindDAV(ctx, accounts.CalDAV, a, r, silent.ask); ok || settled {
			t.Errorf("an SRV target with no answer: %v %v", ok, settled)
		}
		if _, ok, settled := accounts.FindDAV(ctx, accounts.CalDAV, a, &fakes.DoH{Err: errors.New("down")}, (&probe{}).ask); ok || settled {
			t.Errorf("a failing lookup: %v %v", ok, settled)
		}
		other := &probe{silent: map[string]bool{"https://imap.example.org/.well-known/caldav": true}}
		if _, ok, settled := accounts.FindDAV(ctx, accounts.CalDAV, a, &fakes.DoH{}, other.ask); ok || !settled {
			t.Errorf("another host answered: %v %v", ok, settled)
		}
		h.service.Probe = (&probe{}).ask
	}) {
		return
	}

	if !t.Run("JMAP: offered once an Email/get is answered, refused or unreachable, kept until turned off, followed through changes", func(t *testing.T) {
		h.fresh(t)
		srv := jmapserver.New(t)
		srv.AcceptPassword(imapserver.User, imapserver.Password)
		h.service.JMAPHost = func(model.Account) string { return srv.URL() }
		t.Cleanup(func() { h.service.JMAPHost = nil })
		if err := h.service.Store.SaveAccount(ctx, h.account); err != nil {
			t.Fatal(err)
		}
		if err := h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret(imapserver.Password)); err != nil {
			t.Fatal(err)
		}
		offered, err := h.service.ProbeJMAP(ctx, h.account)
		if asked := srv.Requests(); err != nil || !offered || !slices.Contains(asked, "session") || !slices.Contains(asked, "Email/get") {
			t.Fatalf("probe: %v %v asked %v", offered, err, asked)
		}
		if kept, err := h.service.JMAPOffered(ctx, h.account.ID); err != nil || !kept {
			t.Errorf("the offer is not kept: %v %v", kept, err)
		}
		if on, err := h.service.UseJMAP(ctx, h.account.ID); err != nil || !on {
			t.Errorf("Use JMAP before it is set: %v %v", on, err)
		}
		if err := h.service.SetUseJMAP(ctx, h.account.ID, false); err != nil {
			t.Fatal(err)
		}
		if on, _ := h.service.UseJMAP(ctx, h.account.ID); on {
			t.Error("Use JMAP stayed on")
		}
		h.service.ForgetJMAP(h.account.ID)
		srv.Refuse(404)
		if offered, err := h.service.ProbeJMAP(ctx, h.account); err != nil || offered {
			t.Errorf("a refusing server: %v %v", offered, err)
		}
		if kept, _ := h.service.JMAPOffered(ctx, h.account.ID); kept {
			t.Error("the refusal is not kept")
		}
		srv.Refuse(0)
		h.service.JMAPHost = func(model.Account) string { return "127.0.0.1:1" }
		if _, err := h.service.ProbeJMAP(ctx, h.account); err == nil {
			t.Error("a server out of reach answered whether it offers JMAP")
		}
		h.service.JMAPHost = func(model.Account) string { return srv.URL() }

		c, err := h.service.JMAP(ctx, h.account)
		if err != nil {
			t.Fatal(err)
		}
		was := c.Session().State
		srv.SetLimits(jmapserver.Limits{MaxObjectsInGet: 7})
		if _, err := c.EmailState(ctx); err != nil {
			t.Fatal(err)
		}
		if again, err := h.service.JMAP(ctx, h.account); err != nil || again.Session().State == was || again.Session().Limits.MaxObjectsInGet != 7 {
			t.Errorf("a session whose state changed was not read again: %v", err)
		}
		const changed = "changed"
		srv.AcceptPassword(imapserver.User, changed)
		h.imap.AcceptPassword(changed)
		h.smtp.AcceptPassword(changed)
		t.Cleanup(func() { h.imap.AcceptPassword(imapserver.Password); h.smtp.AcceptPassword(imapserver.Password) })
		secret := model.NewSecret(changed)
		if _, err := h.service.Change(ctx, h.account.ID, accounts.Edit{Password: &secret}); err != nil {
			t.Fatal(err)
		}
		if c, err := h.service.JMAP(ctx, h.account); err != nil {
			t.Fatal(err)
		} else if _, err := c.EmailState(ctx); err != nil {
			t.Errorf("the session after the new password: %v", err)
		}
		if !h.service.KeptSession(h.account.ID) {
			t.Fatal("no session kept: the reset check proves nothing")
		}
		if err := h.service.Reset(ctx, h.account.ID, func(context.Context) error { return nil }); err != nil || h.service.KeptSession(h.account.ID) {
			t.Errorf("a reset left the session kept: %v", err)
		}
		if _, err := h.service.JMAP(ctx, h.account); err != nil {
			t.Fatal(err)
		}
		if err := h.service.Remove(ctx, h.account.ID); err != nil || h.service.KeptSession(h.account.ID) {
			t.Errorf("a removed account's session is kept: %v", err)
		}
	}) {
		return
	}

	if !t.Run("JMAP: only a provider that says so may try, never a loopback IMAP host without a JMAP host", func(t *testing.T) {
		h.fresh(t)
		h.service.Providers.Register(gmail.Provider{})
		h.service.JMAPHost = func(model.Account) string { return "https://jmap.example.org" }
		t.Cleanup(func() { h.service.JMAPHost = nil })
		own, g, unknown := h.account, h.account, h.account
		g.Provider, unknown.Provider = gmail.ID, "not-in-this-build"
		if !h.service.MayTryJMAP(own) || h.service.MayTryJMAP(g) || h.service.MayTryJMAP(unknown) {
			t.Error("only the own server's provider may try JMAP")
		}
		h.service.JMAPHost = nil
		var asked atomic.Int32
		at := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked.Add(1); http.NotFound(w, r) }))
		t.Cleanup(at.Close)
		u, _ := url.Parse(at.URL)
		n, _ := strconv.ParseUint(u.Port(), 10, 16)
		loop := h.account
		loop.IMAP.Host, loop.IMAP.Port = u.Hostname(), uint16(n)
		if err := h.service.Store.SaveAccount(ctx, loop); err != nil {
			t.Fatal(err)
		}
		_ = h.secrets.Set(accounts.PasswordKey(loop.ID), model.NewSecret(imapserver.Password))
		if h.service.MayTryJMAP(loop) {
			t.Error("a loopback IMAP host may try JMAP")
		}
		_, _ = h.service.ProbeJMAP(ctx, loop)
		if asked.Load() != 0 {
			t.Errorf("the loopback server was asked %d times", asked.Load())
		}
		off := h.request(imapserver.Password)
		no := false
		off.UseJMAP = &no
		a, err := h.service.Add(ctx, off)
		if err != nil {
			t.Fatal(err)
		}
		if on, err := h.service.UseJMAP(ctx, a.ID); err != nil || on {
			t.Errorf("an account added with Use JMAP off has it %v: %v", on, err)
		}
	}) {
		return
	}

	if !t.Run("Gmail: its MX answers Gmail's servers", func(t *testing.T) {
		g, _ := gmailHarness(t)
		d, provider, err := g.service.DiscoverFor(ctx, imapserver.User)
		if err != nil || provider != gmail.ID || d.IMAP != g.account.IMAP || d.SMTP != g.account.SMTP || d.Guessed || d.OutsideDomain {
			t.Errorf("discovery = %+v, %q, %v", d, provider, err)
		}
	}) {
		return
	}
}
