// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"net"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
)

const (
	// offerHeld is how long the offer Add account's lookup found is the one its sign-in uses.
	offerHeld = 10 * time.Minute
	// maxHeldOffers bounds the offers held at once.
	maxHeldOffers = 32
	// ownOAuthLookup bounds OwnOAuth's whole lookup: Add account waits on it, and a server that
	// has not answered by then offers no sign-in by OAuth (the password form shows).
	ownOAuthLookup = 5 * time.Second
)

// heldOffer is an offer of a sign-in by OAuth found for an address, and when.
type heldOffer struct {
	offer OAuthOffer
	at    time.Time
}

// OwnOAuth is the offer of a sign-in by OAuth that an address's own servers make, looked up from
// the servers found for it (d, and its calendars' and contacts' addresses; its JMAP session at
// its IMAP host, RFC 8620 section 2.2), the IMAP server made to name it when nothing else does. Only
// Add account and a sign-in the owner starts ask, as the IMAP server sees a sign-in fail. An offer
// found is held for the address (HeldOAuth), so the sign-in that follows does not look again. The
// whole lookup has ownOAuthLookup: past it, there is no offer.
func (s *Service) OwnOAuth(ctx context.Context, email string, d Discovery, calDAV, cardDAV string) (OAuthOffer, bool) {
	host := d.IMAP.Host
	if s.JMAPHost != nil {
		host = s.JMAPHost(model.Account{Email: email, IMAP: d.IMAP, SMTP: d.SMTP})
	}
	find := s.FindOAuth
	if s.LookupOAuth != nil {
		find = s.LookupOAuth
	}
	after := s.oauthAfter
	if after == nil {
		after = time.After
	}
	look, cancel := context.WithCancelCause(ctx)
	defer cancel(context.Canceled)
	passed := after(ownOAuthLookup)
	go func() {
		select {
		case <-passed:
			cancel(context.DeadlineExceeded)
		case <-look.Done():
		}
	}()
	offer, ok := find(look, email, d, jmapSession(host), calDAV, cardDAV, true)
	if !ok || look.Err() != nil {
		return OAuthOffer{}, false
	}
	s.offersMu.Lock()
	defer s.offersMu.Unlock()
	now := s.now()
	if s.offers == nil {
		s.offers = map[string]heldOffer{}
	}
	for address, h := range s.offers {
		if now.Sub(h.at) >= offerHeld || len(s.offers) >= maxHeldOffers {
			delete(s.offers, address)
		}
	}
	s.offers[strings.ToLower(strings.TrimSpace(email))] = heldOffer{offer: offer, at: now}
	return offer, true
}

// OwnOAuthFor is OwnOAuth for an account kept: its servers, and its calendars' and contacts'
// addresses only where those sides are on, so a side switched off asks for no scope.
func (s *Service) OwnOAuthFor(ctx context.Context, a model.Account) (OAuthOffer, bool) {
	var calDAV, cardDAV string
	if calendarsOn(a) {
		calDAV = a.CalDAV
	}
	if contactsOn(a) {
		cardDAV = a.CardDAV
	}
	return s.OwnOAuth(ctx, a.Email, Discovery{IMAP: a.IMAP, SMTP: a.SMTP}, calDAV, cardDAV)
}

// HeldOAuth is the offer OwnOAuth found for the address in the last ten minutes.
func (s *Service) HeldOAuth(email string) (OAuthOffer, bool) {
	s.offersMu.Lock()
	defer s.offersMu.Unlock()
	h, ok := s.offers[strings.ToLower(strings.TrimSpace(email))]
	if !ok || s.now().Sub(h.at) >= offerHeld {
		return OAuthOffer{}, false
	}
	return h.offer, true
}

// jmapSession is the JMAP session's well-known URL on host (host or host:port, or either with its
// scheme, as JMAPHost may name it; https without one); "" for none.
func jmapSession(host string) string {
	scheme := "https"
	for _, s := range []string{"https", "http"} {
		if rest, ok := strings.CutPrefix(host, s+"://"); ok {
			scheme, host = s, rest
			break
		}
	}
	if host == "" {
		return ""
	}
	if ip := net.ParseIP(host); ip != nil && strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return scheme + "://" + host + "/.well-known/jmap"
}
