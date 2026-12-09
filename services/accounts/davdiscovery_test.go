// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// probe remembers every URL probed and answers for the ones in answers; the ones in silent, or
// every one when deaf, get no answer at all (the network down).
type probe struct {
	mu      sync.Mutex
	answers map[string]string
	silent  map[string]bool
	deaf    bool
	asked   []string
}

func (p *probe) ask(_ context.Context, u *url.URL) (*url.URL, bool, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, u.String())
	if p.deaf || p.silent[u.String()] {
		return nil, false, false
	}
	answer, ok := p.answers[u.String()]
	if !ok {
		return nil, false, true
	}
	found, err := url.Parse(answer)
	return found, err == nil, true
}

func (p *probe) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.asked)
}

var services = []struct {
	name    string
	service accounts.DAVService
}{{"carddav", accounts.CardDAV}, {"caldav", accounts.CalDAV}}

func davAccount(email, imapHost string) model.Account {
	return model.NewAccount(model.NewAccountID(), email,
		model.Endpoint{Host: imapHost, Port: 993, Security: "tls"},
		model.Endpoint{Host: "smtp.example.org", Port: 465, Security: "tls"})
}

func find(service accounts.DAVService, a model.Account, r doh.Resolver, p accounts.Probe) (accounts.DAVFound, bool) {
	found, ok, _ := accounts.FindDAV(context.Background(), service, a, r, p)
	return found, ok
}

// byHost answers every request with the status set for its host, else 404, and remembers each.
type byHost struct {
	mu       sync.Mutex
	statuses map[string]int
	seen     []*http.Request
}

func (b *byHost) RoundTrip(r *http.Request) (*http.Response, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seen = append(b.seen, r)
	status, ok := b.statuses[r.URL.Hostname()]
	if !ok {
		status = 404
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: http.NoBody, Request: r}, nil
}

func (b *byHost) requests() []*http.Request {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.seen)
}

// realProbe is dav.ProbeWellKnown over a transport that answers by host.
func realProbe(t http.RoundTripper) accounts.Probe {
	h := &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, u *url.URL) (*url.URL, bool, bool) { return dav.ProbeWellKnown(ctx, h, u) }
}

func TestACatchAllWebsiteDoesNotWin(t *testing.T) {
	for _, s := range services {
		t.Run(s.name, func(t *testing.T) {
			p := realProbe(&byHost{statuses: map[string]int{"example.org": 200, "imap.example.org": 401}})
			found, ok := find(s.service, davAccount("jk@example.org", "imap.example.org"), &fakes.DoH{}, p)
			if !ok || found.URL != "https://imap.example.org/.well-known/"+s.name {
				t.Errorf("found = %+v, %v", found, ok)
			}
		})
	}
}

func TestTheSRVTargetIsUsed(t *testing.T) {
	for _, s := range services {
		t.Run(s.name, func(t *testing.T) {
			r := &fakes.DoH{}
			r.SetSRV("_"+s.name+"s._tcp.example.org", doh.SRV{Target: "dav.example.org.", Port: 8443})
			wk := "https://dav.example.org:8443/.well-known/" + s.name
			p := &probe{answers: map[string]string{wk: "https://dav.example.org:8443/dav/"}}
			found, ok := find(s.service, davAccount("jk@example.org", "imap.example.org"), r, p.ask)
			if !ok || found != (accounts.DAVFound{URL: "https://dav.example.org:8443/dav/"}) {
				t.Errorf("found = %+v, %v", found, ok)
			}
			if got := p.seen(); !slices.Equal(got, []string{wk}) {
				t.Errorf("asked %v", got)
			}
		})
	}
}

func TestEachServiceAsksItsOwnRecord(t *testing.T) {
	r := &fakes.DoH{}
	r.SetSRV("_carddavs._tcp.example.org", doh.SRV{Target: "dav.example.org.", Port: 8443})
	p := &probe{}
	find(accounts.CalDAV, davAccount("jk@example.org", "imap.example.org"), r, p.ask)
	want := []string{"https://example.org/.well-known/caldav", "https://imap.example.org/.well-known/caldav"}
	if got := p.seen(); !slices.Equal(got, want) {
		t.Errorf("asked %v", got)
	}
}

func TestTheWellKnownAddressOnTheDomainIsUsed(t *testing.T) {
	for _, s := range services {
		t.Run(s.name, func(t *testing.T) {
			p := &probe{answers: map[string]string{"https://example.org/.well-known/" + s.name: "https://example.org/dav/"}}
			found, ok := find(s.service, davAccount("jk@example.org", "imap.example.org"), &fakes.DoH{}, p.ask)
			if !ok || found != (accounts.DAVFound{URL: "https://example.org/dav/"}) {
				t.Errorf("found = %+v, %v", found, ok)
			}
		})
	}
}

func TestTheIMAPHostIsTriedLast(t *testing.T) {
	for _, s := range services {
		t.Run(s.name, func(t *testing.T) {
			a := davAccount("jk@example.org", "imap.example.org")
			p := &probe{answers: map[string]string{"https://imap.example.org/.well-known/" + s.name: "https://imap.example.org/dav/"}}
			found, ok := find(s.service, a, &fakes.DoH{}, p.ask)
			if !ok || found.URL != "https://imap.example.org/dav/" {
				t.Errorf("found = %+v, %v", found, ok)
			}
			want := []string{"https://example.org/.well-known/" + s.name, "https://imap.example.org/.well-known/" + s.name}
			if got := p.seen(); !slices.Equal(got, want) {
				t.Errorf("asked %v", got)
			}
			if found, ok := find(s.service, a, &fakes.DoH{}, (&probe{}).ask); ok {
				t.Errorf("found %+v with nothing answering", found)
			}
		})
	}
}

func TestTheIMAPHostCountsAsTrusted(t *testing.T) {
	for _, s := range services {
		t.Run(s.name, func(t *testing.T) {
			a := davAccount("bo@corp.example.org", "mail.host.example.net")
			p := &probe{answers: map[string]string{"https://mail.host.example.net/.well-known/" + s.name: "https://mail.host.example.net/dav/"}}
			found, ok := find(s.service, a, &fakes.DoH{}, p.ask)
			if !ok || found != (accounts.DAVFound{URL: "https://mail.host.example.net/dav/"}) {
				t.Errorf("found = %+v, %v", found, ok)
			}
		})
	}
}

func TestARedirectElsewhereIsOffDomain(t *testing.T) {
	for _, s := range services {
		t.Run(s.name, func(t *testing.T) {
			p := &probe{answers: map[string]string{"https://example.org/.well-known/" + s.name: "https://dav.other.example.net/dav/"}}
			found, ok := find(s.service, davAccount("jk@example.org", "imap.example.org"), &fakes.DoH{}, p.ask)
			if !ok || found != (accounts.DAVFound{URL: "https://dav.other.example.net/dav/", OffDomain: true}) {
				t.Errorf("found = %+v, %v", found, ok)
			}
		})
	}
}

// An address found off the domain is the owner's question at the add, with the mail servers
// outside it, as Add account asked on main: without the yes nothing is kept and nothing carrying a
// credential went anywhere, not even to the mail servers; with it the address is used.
func TestAnAddressOffTheDomainIsAskedAboutBeforeAnyPassword(t *testing.T) {
	for _, s := range services {
		t.Run(s.name, func(t *testing.T) {
			h := newHarness(t)
			r := &fakes.DoH{}
			r.SetSRV("_"+s.name+"s._tcp.example.org", doh.SRV{Target: "dav.other.example.net.", Port: 443})
			h.service.DoH = r
			seen := &byHost{statuses: map[string]int{"dav.other.example.net": 401}}
			h.service.Probe = realProbe(seen)
			_, err := h.service.Add(context.Background(), h.request(imapserver.Password))
			var consent *accounts.NeedsConsentError
			if !errors.As(err, &consent) || !slices.Equal(consent.Hosts, []string{"dav.other.example.net"}) {
				t.Fatalf("err = %v", err)
			}
			if n := len(h.imap.SessionStarts()); n != 0 {
				t.Errorf("%d IMAP connections before the yes", n)
			}
			if saved := h.list(t); len(saved) != 0 {
				t.Errorf("saved = %+v", saved)
			}
			for _, r := range seen.requests() {
				if r.URL.Hostname() != "dav.other.example.net" && r.URL.Hostname() != "example.org" &&
					r.URL.Hostname() != "127.0.0.1" {
					t.Errorf("asked %s", r.URL.Hostname())
				}
				if r.Header.Get("Authorization") != "" {
					t.Errorf("a credential went to %s", r.URL.Hostname())
				}
			}
			yes := h.request(imapserver.Password)
			yes.ConsentOutsideDomain = true
			a, err := h.service.Add(context.Background(), yes)
			if err != nil {
				t.Fatal(err)
			}
			want := "https://dav.other.example.net/.well-known/" + s.name
			url, unconfirmed := a.CalDAV, a.CalDAVUnconfirmed
			if s.service == accounts.CardDAV {
				url, unconfirmed = a.CardDAV, a.CardDAVUnconfirmed
			}
			if url != want || unconfirmed != "" {
				t.Errorf("address %q, unconfirmed %q", url, unconfirmed)
			}
		})
	}
}

// A side the owner switched off on Add account is neither looked for nor asked about, and is off.
func TestASideSwitchedOffAtTheAddIsNeitherLookedForNorAsked(t *testing.T) {
	h := newHarness(t)
	r := &fakes.DoH{}
	r.SetSRV("_caldavs._tcp.example.org", doh.SRV{Target: "dav.other.example.net.", Port: 443})
	r.SetSRV("_carddavs._tcp.example.org", doh.SRV{Target: "dav.other.example.net.", Port: 443})
	h.service.DoH = r
	p := &probe{}
	h.service.Probe = p.ask
	req := h.request(imapserver.Password)
	req.NoCalendars, req.NoContacts = true, true
	// An address given for a side switched off is kept, for when it is turned on again.
	req.CalDAV = "https://cal.example.org/dav/"
	a, err := h.service.Add(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !a.CalDAVOff || !a.CardDAVOff || a.CalDAV != req.CalDAV || a.CardDAV != "" {
		t.Errorf("account = %+v", a)
	}
	if asked := p.seen(); len(asked) != 0 {
		t.Errorf("asked %v", asked)
	}
}

func TestAServiceTurnedOffIsNotLookedFor(t *testing.T) {
	h := newHarness(t)
	p := &probe{}
	h.service.Probe = p.ask
	a := davAccount("jk@example.org", "imap.example.org")
	a.CalDAVOff, a.CardDAVOff = true, true
	if got, _ := h.service.LookForDAV(context.Background(), a); !reflect.DeepEqual(got, a) {
		t.Errorf("account = %+v", got)
	}
	if asked := p.seen(); len(asked) != 0 {
		t.Errorf("asked %v", asked)
	}
}

// An account whose calendars and contacts come through Graph looks for neither over DAV.
func TestAGraphAccountLooksForNoDAV(t *testing.T) {
	h := newHarness(t)
	p := &probe{answers: map[string]string{
		"https://example.org/.well-known/carddav": "https://example.org/dav/",
		"https://example.org/.well-known/caldav":  "https://example.org/dav/",
	}}
	h.service.Probe = p.ask
	a := davAccount("jk@example.org", "imap.example.org")
	a.CalendarVia, a.ContactsVia = model.CalendarViaGraph, model.ContactsViaGraph
	if got, _ := h.service.LookForDAV(context.Background(), a); !reflect.DeepEqual(got, a) {
		t.Errorf("account = %+v", got)
	}
	if asked := p.seen(); len(asked) != 0 {
		t.Errorf("asked %v", asked)
	}
}

// The fakes speak plain HTTP on loopback: the probe asks there, and finds nothing anywhere else.
func plainLoopback(ctx context.Context, u *url.URL) (*url.URL, bool, bool) {
	if u.Hostname() != "127.0.0.1" {
		return nil, false, true
	}
	plain := *u
	plain.Scheme = "http"
	return dav.ProbeWellKnown(ctx, nil, &plain)
}

// The fakes send their well-known address on to the principal, which is what is kept.
func TestAnAddressOnTheDomainIsFilledInAndConfirmed(t *testing.T) {
	cal := davserver.StartCalDAV(t, davserver.Options{})
	cal.AddCalendar("Work", davserver.Calendar{})
	book := davserver.StartCardDAV(t, davserver.Options{})
	book.AddBook("Contacts", false)
	h := newHarness(t)
	r := &fakes.DoH{}
	r.SetSRV("_caldavs._tcp.example.org", doh.SRV{Target: "127.0.0.1.", Port: port(t, cal.URL("/"))})
	r.SetSRV("_carddavs._tcp.example.org", doh.SRV{Target: "127.0.0.1.", Port: port(t, book.URL("/"))})
	h.service.DoH = r
	h.service.Probe = plainLoopback
	a, err := h.service.Add(context.Background(), h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	if a.CalDAV != cal.URL("/principals/jk/").String() || a.CalDAVOff || a.CalDAVUnconfirmed != "" {
		t.Errorf("CalDAV %q off %v unconfirmed %q", a.CalDAV, a.CalDAVOff, a.CalDAVUnconfirmed)
	}
	if a.CardDAV != book.URL("/principals/jk/").String() || a.CardDAVOff || a.CardDAVUnconfirmed != "" {
		t.Errorf("CardDAV %q off %v unconfirmed %q", a.CardDAV, a.CardDAVOff, a.CardDAVUnconfirmed)
	}
	if saved := h.list(t); len(saved) != 1 || !reflect.DeepEqual(saved[0], a) {
		t.Errorf("saved = %+v", saved)
	}
}

// An address with no calendar or address book behind it for this password is kept turned off,
// to be turned on in the account's settings (#60).
func TestAnAddressWithNothingBehindItIsKeptOff(t *testing.T) {
	cal := davserver.StartCalDAV(t, davserver.Options{})
	book := davserver.StartCardDAV(t, davserver.Options{})
	h := newHarness(t)
	r := &fakes.DoH{}
	r.SetSRV("_caldavs._tcp.example.org", doh.SRV{Target: "127.0.0.1.", Port: port(t, cal.URL("/"))})
	r.SetSRV("_carddavs._tcp.example.org", doh.SRV{Target: "127.0.0.1.", Port: port(t, book.URL("/"))})
	h.service.DoH = r
	h.service.Probe = plainLoopback
	a, err := h.service.Add(context.Background(), h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	if a.CalDAV == "" || !a.CalDAVOff || a.CardDAV == "" || !a.CardDAVOff {
		t.Errorf("account = %+v", a)
	}
}

// A DAV server that cannot be asked never fails the add: mail works without it, and the address
// stays on for sync to report what is wrong.
func TestADAVServerThatCannotBeAskedNeverFailsTheAdd(t *testing.T) {
	cal := davserver.StartCalDAV(t, davserver.Options{Password: "another"})
	cal.AddCalendar("Work", davserver.Calendar{})
	h := newHarness(t)
	r := &fakes.DoH{}
	r.SetSRV("_caldavs._tcp.example.org", doh.SRV{Target: "127.0.0.1.", Port: port(t, cal.URL("/"))})
	h.service.DoH = r
	h.service.Probe = plainLoopback
	a, err := h.service.Add(context.Background(), h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	if a.CalDAV == "" || a.CalDAVOff || a.CardDAV != "" || a.CardDAVOff {
		t.Errorf("account = %+v", a)
	}
	if len(h.list(t)) != 1 {
		t.Error("the account was not kept")
	}
}

func port(t *testing.T, u *url.URL) uint16 {
	t.Helper()
	n, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil {
		t.Fatal(err)
	}
	return uint16(n)
}

// The account for CollectionsExist: its mail hosts on loopback.
func localAccount() model.Account {
	local := model.Endpoint{Host: "127.0.0.1", Port: 1, Security: "plainLoopbackOnly"}
	return model.NewAccount(model.NewAccountID(), "jk@example.org", local, local)
}

func exist(service accounts.DAVService, at *url.URL, password string) (bool, bool) {
	return accounts.CollectionsExist(context.Background(), service, at.String(), localAccount(), model.NewSecret(password), nil)
}

func TestACalendarIsFound(t *testing.T) {
	s := davserver.StartCalDAV(t, davserver.Options{})
	s.AddCalendar("Work", davserver.Calendar{})
	if found, known := exist(accounts.CalDAV, s.URL("/"), "secret"); !found || !known {
		t.Errorf("exist = %v, %v", found, known)
	}
}

func TestNoCalendarIsNone(t *testing.T) {
	s := davserver.StartCalDAV(t, davserver.Options{})
	if found, known := exist(accounts.CalDAV, s.URL("/"), "secret"); found || !known {
		t.Errorf("exist = %v, %v", found, known)
	}
}

func TestAnAddressBookIsFound(t *testing.T) {
	s := davserver.StartCardDAV(t, davserver.Options{})
	s.AddBook("Contacts", false)
	if found, known := exist(accounts.CardDAV, s.URL("/"), "secret"); !found || !known {
		t.Errorf("exist = %v, %v", found, known)
	}
}

func TestNoAddressBookIsNone(t *testing.T) {
	s := davserver.StartCardDAV(t, davserver.Options{})
	if found, known := exist(accounts.CardDAV, s.URL("/"), "secret"); found || !known {
		t.Errorf("exist = %v, %v", found, known)
	}
}

// Only an answer that lists nothing is "none": a refusal says nothing about what is there.
func TestARefusedPasswordIsUnknown(t *testing.T) {
	s := davserver.StartCalDAV(t, davserver.Options{})
	s.AddCalendar("Work", davserver.Calendar{})
	if _, known := exist(accounts.CalDAV, s.URL("/"), "wrong"); known {
		t.Error("a refused password told something")
	}
}

func TestAnUnreachableServerIsUnknown(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := &url.URL{Scheme: "http", Host: l.Addr().String(), Path: "/"}
	_ = l.Close()
	if _, known := exist(accounts.CalDAV, at, "secret"); known {
		t.Error("an unreachable server told something")
	}
}

// The password goes only to the DAV address's host and the account's mail hosts.
func TestThePasswordGoesOnlyToTheDAVHostAndTheMailHosts(t *testing.T) {
	a := davAccount("jk@example.org", "imap.example.org")
	at, _ := url.Parse("https://dav.example.net/dav/")
	got := accounts.DAVHosts(at, a)
	want := []string{"imap.example.org", "smtp.example.org", "dav.example.net"}
	if !slices.Equal(got, want) {
		t.Errorf("hosts = %v", got)
	}
}

// An account that signs in in the browser has its token from its provider, which names no DAV host:
// it goes to none, whatever DAV address the account has.
func TestABrowserSignInsTokenGoesToNoDAVHost(t *testing.T) {
	a := davAccount("jk@example.org", "imap.example.org")
	a.Auth = model.AuthOAuth
	at, _ := url.Parse("https://dav.example.org/dav/")
	if got := accounts.DAVHosts(at, a); len(got) != 0 {
		t.Errorf("hosts = %v", got)
	}
}

// The addresses the owner gives are the account's, as Add Account's typed ones are: a server
// whose /.well-known/ address answers its web page (Radicale's 200) is found by none, and is
// still reached. Nothing is looked up for a given address, and it is confirmed with the password.
func TestGivenDAVAddressesAreKeptWithoutLookingThemUp(t *testing.T) {
	cal := davserver.StartCalDAV(t, davserver.Options{})
	cal.AddCalendar("Work", davserver.Calendar{})
	book := davserver.StartCardDAV(t, davserver.Options{})
	h := newHarness(t)
	p := &probe{}
	h.service.Probe = p.ask
	r := h.request(imapserver.Password)
	r.CalDAV, r.CardDAV = cal.URL("/").String(), " "+book.URL("/").String()+" "
	a, err := h.service.Add(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if a.CalDAV != cal.URL("/").String() || a.CalDAVOff || a.CalDAVUnconfirmed != "" {
		t.Errorf("CalDAV %q off %v unconfirmed %q", a.CalDAV, a.CalDAVOff, a.CalDAVUnconfirmed)
	}
	// No address book behind it: kept, and off, as a found one is.
	if a.CardDAV != book.URL("/").String() || !a.CardDAVOff {
		t.Errorf("CardDAV %q off %v", a.CardDAV, a.CardDAVOff)
	}
	if asked := p.seen(); len(asked) != 0 {
		t.Errorf("looked up %v", asked)
	}
}

// A given address that is not an https URL (http only to loopback) is refused, and nothing kept.
func TestAGivenDAVAddressThatIsNoHTTPSURLIsRefused(t *testing.T) {
	for _, bad := range []string{"dav.example.org", "http://dav.example.org/", "ftp://dav.example.org/", "https:///x",
		"https://dav.example.org@attacker.example/", "https://me:secret@dav.example.org/", "https://dav.example.org/#x"} {
		h := newHarness(t)
		r := h.request(imapserver.Password)
		r.CalDAV = bad
		if _, err := h.service.Add(context.Background(), r); !errors.Is(err, accounts.ErrBadDAVAddress) {
			t.Errorf("%q: err = %v", bad, err)
		}
		if len(h.list(t)) != 0 {
			t.Errorf("%q: an account was kept", bad)
		}
	}
}

// A lookup that got no answer (the network down, the app suspended) is not settled: nothing is
// found, and it is to be made again.
func TestLookForDAVIsUnsettledWhenTheProbeGetsNoAnswer(t *testing.T) {
	h := newHarness(t)
	h.service.Probe = (&probe{deaf: true}).ask
	a := davAccount("jk@example.org", "imap.example.org")
	got, settled := h.service.LookForDAV(context.Background(), a)
	if settled {
		t.Error("a lookup that got no answer is settled")
	}
	if got.CalDAV != "" || got.CalDAVUnconfirmed != "" || got.CardDAV != "" || got.CardDAVUnconfirmed != "" {
		t.Errorf("account = %+v", got)
	}
}

// A lookup cut short (its context ended) is not settled.
func TestFindDAVIsUnsettledWhenCutShort(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, ok, settled := accounts.FindDAV(ctx, accounts.CalDAV, davAccount("jk@example.org", "imap.example.org"), &fakes.DoH{}, (&probe{}).ask)
	if ok || settled {
		t.Errorf("ok %v settled %v", ok, settled)
	}
}

// The domain's own SRV record names the DAV server: when that server gets no answer, the lookup is
// not settled, though the other hosts answered that they have none.
func TestFindDAVIsUnsettledWhenTheSRVTargetGetsNoAnswer(t *testing.T) {
	r := &fakes.DoH{}
	r.SetSRV("_caldavs._tcp.example.org", doh.SRV{Target: "dav.example.org.", Port: 443})
	p := &probe{silent: map[string]bool{"https://dav.example.org/.well-known/caldav": true}}
	_, ok, settled := accounts.FindDAV(context.Background(), accounts.CalDAV, davAccount("jk@example.org", "imap.example.org"), r, p.ask)
	if ok || settled {
		t.Errorf("ok %v settled %v", ok, settled)
	}
}

// A guessed host that never answers (an IMAP host with nothing on 443) does not keep the lookup
// open when another host answered: the network works, and there is no DAV server to find.
func TestFindDAVIsSettledWhenAnotherHostAnswered(t *testing.T) {
	p := &probe{silent: map[string]bool{"https://imap.example.org/.well-known/caldav": true}}
	_, ok, settled := accounts.FindDAV(context.Background(), accounts.CalDAV, davAccount("jk@example.org", "imap.example.org"), &fakes.DoH{}, p.ask)
	if ok || !settled {
		t.Errorf("ok %v settled %v", ok, settled)
	}
}

// An SRV lookup that failed (other than "no such record") may have hidden the DAV server the domain
// names: the lookup is not settled, though the guessed hosts answered that they have none.
func TestFindDAVIsUnsettledWhenTheSRVLookupFails(t *testing.T) {
	r := &fakes.DoH{Err: errors.New("the resolver could not be reached")}
	_, ok, settled := accounts.FindDAV(context.Background(), accounts.CalDAV, davAccount("jk@example.org", "imap.example.org"), r, (&probe{}).ask)
	if ok || settled {
		t.Errorf("ok %v settled %v", ok, settled)
	}
}
