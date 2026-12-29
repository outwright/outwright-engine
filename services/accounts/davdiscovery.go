// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/model"
)

// DAVService is the DAV service looked for: calendars or contacts.
type DAVService int

// The DAV services.
const (
	CalDAV DAVService = iota + 1
	CardDAV
)

// srvLabel is the SRV name (RFC 6764) of the service over TLS, without the domain.
func (s DAVService) srvLabel() string {
	if s == CardDAV {
		return "_carddavs._tcp."
	}
	return "_caldavs._tcp."
}

func (s DAVService) wellKnownPath() string {
	if s == CardDAV {
		return "/.well-known/carddav"
	}
	return "/.well-known/caldav"
}

// DAVFound is a CalDAV or CardDAV context found for an account.
type DAVFound struct {
	URL string
	// OffDomain: the host is neither the address's domain (or below it) nor one of the account's
	// mail hosts. The owner is asked before a password goes there.
	OffDomain bool
}

// Probe asks a /.well-known/ address, without credentials, where it leads (dav.ProbeWellKnown):
// ok is false when it leads to no DAV server, answered false when no answer came at all.
type Probe func(ctx context.Context, u *url.URL) (found *url.URL, ok, answered bool)

// FindDAV finds an account's CalDAV or CardDAV context (RFC 6764): the service's SRV target
// (_caldavs._tcp or _carddavs._tcp), else the domain, else the IMAP host, each asked at the
// service's /.well-known/ address without credentials. Only the domain is looked up; a nil
// resolver looks nothing up. ok is false when none leads to a DAV server. settled is false when
// that is not known, so the lookup is to be made again: ctx ended, the SRV lookup failed (an
// error, not "no such record"), the SRV target got no answer, or no host answered at all (the
// network down). A guessed host that does not answer while another
// does is taken to have no DAV server: an IMAP host with nothing on 443 keeps nothing open.
func FindDAV(ctx context.Context, service DAVService, a model.Account, r doh.Resolver, probe Probe) (found DAVFound, ok, settled bool) {
	domain, ok := Domain(a.Email)
	if !ok {
		return DAVFound{}, false, true
	}
	type hostPort struct {
		host string
		port uint16
		// named: the domain's SRV record names it, so its silence leaves the lookup open.
		named bool
	}
	var hosts []hostPort
	srvFailed := false
	if r != nil {
		records, err := r.SRV(ctx, service.srvLabel()+domain)
		srvFailed = err != nil
		if e, ok := best(records, ""); ok && err == nil {
			hosts = append(hosts, hostPort{e.Host, e.Port, true})
		}
	}
	hosts = append(hosts, hostPort{domain, 443, false})
	if imapHost := normalizeHost(a.IMAP.Host); doh.IsHostName(imapHost, false) {
		hosts = append(hosts, hostPort{imapHost, 443, false})
	}
	var tried []string
	anyAnswered, namedSilent := false, false
	for _, h := range hosts {
		if ctx.Err() != nil {
			return DAVFound{}, false, false
		}
		candidate := wellKnown(h.host, h.port, service.wellKnownPath())
		if slices.Contains(tried, candidate.String()) {
			continue
		}
		tried = append(tried, candidate.String())
		at, ok, answered := probe(ctx, candidate)
		if !answered {
			namedSilent = namedSilent || h.named
			continue
		}
		anyAnswered = true
		if !ok || at == nil || at.Hostname() == "" {
			continue
		}
		return DAVFound{URL: at.String(), OffDomain: !davTrusted(at.Hostname(), domain, a)}, true, true
	}
	return DAVFound{}, false, ctx.Err() == nil && anyAnswered && !namedSilent && !srvFailed
}

// GivenDAV is a DAV address the owner gave, trimmed: an https URL with a host, or http to the
// loopback (a test's server); empty is none given. One with a user name or password in it, or a
// fragment, is refused: what precedes an @ is no host, and a password is kept only as a secret.
func GivenDAV(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", nil
	}
	u, err := url.Parse(text)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.Contains(text, "#") {
		return "", ErrBadDAVAddress
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !IsLoopback(u.Hostname()) {
			return "", ErrBadDAVAddress
		}
	default:
		return "", ErrBadDAVAddress
	}
	return text, nil
}

// wellKnown is https://host[:port]/.well-known/….
func wellKnown(host string, port uint16, path string) *url.URL {
	u := &url.URL{Scheme: "https", Host: host, Path: path}
	if port != 443 {
		u.Host = net.JoinHostPort(host, strconv.Itoa(int(port)))
	}
	return u
}

func normalizeHost(host string) string { return strings.TrimRight(strings.ToLower(host), ".") }

// errNoDAVService is a DAVService that is neither CalDAV nor CardDAV.
var errNoDAVService = errors.New("accounts: no such DAV service")

// collections is how many calendars (CalDAV) or address books (CardDAV) the account has at address,
// asked with its password, or why the server could not be asked.
func collections(ctx context.Context, service DAVService, address string, a model.Account, password model.Secret, h *http.Client) (int, error) {
	at, err := url.Parse(address)
	if err != nil || at.Hostname() == "" {
		return 0, ErrBadDAVAddress
	}
	client := dav.Client{HTTP: h, User: a.User, Password: password, Hosts: DAVHosts(at, a)}
	switch service {
	case CalDAV:
		calendars, err := dav.NewCalDAV(client, at).Calendars(ctx)
		return len(calendars), err
	case CardDAV:
		books, err := dav.NewCardDAV(client, at).AddressBooks(ctx)
		return len(books), err
	}
	return 0, errNoDAVService
}

// LookForDAV is the account with its CalDAV and CardDAV addresses looked for, where it has neither
// a confirmed nor a found one, the owner did not turn the service off, and it comes over DAV (not
// Graph). An address on the account's domain or mail hosts is filled in; one elsewhere waits in
// …Unconfirmed for the owner, and no password goes there. Nothing is asked with a credential.
// settled is false when a lookup it made could not tell (FindDAV), so it is to be made again.
func (s *Service) LookForDAV(ctx context.Context, a model.Account) (_ model.Account, settled bool) {
	probe := s.probe()
	settled = true
	if a.CalendarVia != model.CalendarViaGraph && a.CalDAV == "" && a.CalDAVUnconfirmed == "" && !a.CalDAVOff {
		found, ok, done := FindDAV(ctx, CalDAV, a, s.DoH, probe)
		settled = settled && done
		if ok {
			if found.OffDomain {
				a.CalDAVUnconfirmed = found.URL
			} else {
				a.CalDAV = found.URL
			}
		}
	}
	if a.ContactsVia != model.ContactsViaGraph && a.CardDAV == "" && a.CardDAVUnconfirmed == "" && !a.CardDAVOff {
		found, ok, done := FindDAV(ctx, CardDAV, a, s.DoH, probe)
		settled = settled && done
		if ok {
			if found.OffDomain {
				a.CardDAVUnconfirmed = found.URL
			} else {
				a.CardDAV = found.URL
			}
		}
	}
	return a, settled
}

// confirmDAV turns off the DAV addresses the server says have nothing behind them for this
// account, the address kept for the owner to turn on later (#60); one that could not be asked
// stays on, and sync reports what is wrong.
func (s *Service) confirmDAV(ctx context.Context, a model.Account, password model.Secret) (model.Account, []DAVRefusal) {
	h := s.httpClient()
	var refused []DAVRefusal
	if a.CalDAV != "" && !a.CalDAVOff {
		switch n, err := collections(ctx, CalDAV, a.CalDAV, a, password, h); {
		case err != nil:
			refused = append(refused, DAVRefusal{Service: CalDAV, Err: err})
		case n == 0:
			a.CalDAVOff = true
		}
	}
	if a.CardDAV != "" && !a.CardDAVOff {
		switch n, err := collections(ctx, CardDAV, a.CardDAV, a, password, h); {
		case err != nil:
			refused = append(refused, DAVRefusal{Service: CardDAV, Err: err})
		case n == 0:
			a.CardDAVOff = true
		}
	}
	return a, refused
}

// Added is an account just added, with what its DAV servers refused when asked with its password.
type Added struct {
	Account model.Account
	// Refused is each DAV side that stays on but could not be asked: sync reports it from then on.
	Refused []DAVRefusal
}

// DAVRefusal is a DAV side the server would not answer, and why.
type DAVRefusal struct {
	Service DAVService
	Err     error
}

// probe is the service's Probe, dav.ProbeWellKnown over its HTTP client when it has none.
func (s *Service) probe() Probe {
	if s.Probe != nil {
		return s.Probe
	}
	h := s.httpClient()
	return func(ctx context.Context, u *url.URL) (*url.URL, bool, bool) { return dav.ProbeWellKnown(ctx, h, u) }
}

// httpClient is an HTTP client for DAV, over the service's TLS settings.
func (s *Service) httpClient() *http.Client { return dav.NewHTTPClient(s.TLS) }
