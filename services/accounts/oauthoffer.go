// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// A password account on a server that now offers a sign-in by OAuth may switch to it from its
// settings (ServerSignIn): once a day its servers are asked, with no credential and never by a
// failing IMAP sign-in, whether they offer one covering every side it uses. Nothing asks the owner
// to switch: a password travels with the setup to a new device, a token does not. The switch is all
// or nothing: the new token must be granted, and taken by, every server the account uses
// before the account changes.

const (
	// offerCheckEvery is how often a password account's servers are asked whether they offer OAuth.
	offerCheckEvery = 24 * time.Hour
	// offerCheckTime bounds one daily check.
	offerCheckTime = time.Minute
	// maxOfferScopes bounds the scopes read back from the store.
	maxOfferScopes = 16
)

// The sides of an account a sign-in by OAuth must cover, as NotGrantedError names them.
const (
	SideMail      = "mail"
	SideCalendars = "calendars"
	SideContacts  = "contacts"
)

// NotGrantedError is a switch to OAuth that kept nothing: the sides (SideMail, SideCalendars,
// SideContacts) the sign-in was not granted, or whose server did not take its token.
type NotGrantedError struct {
	Sides []string
	// Err is the first server's refusal, where one refused; nil when only scopes were not granted.
	Err error
}

func (e *NotGrantedError) Error() string {
	return "accounts: the sign-in was not granted " + strings.Join(e.Sides, ", ")
}

func (e *NotGrantedError) Unwrap() error { return e.Err }

// ErrServerUnreachable is a switch to OAuth that kept nothing because a server the account uses
// could not be reached to try the new token on: whether it takes it is not known.
var ErrServerUnreachable = fmt.Errorf("accounts: a server of the account could not be reached: %w", oauth.ErrTransport)

// errSwitchedMeanwhile is a switch whose account another sign-in switched first.
var errSwitchedMeanwhile = errors.New("accounts: the account signs in by OAuth already")

// offerFound is what the daily check last found for an account (store.SettingOAuthOffer): when it
// ran, and the scopes its servers' offer would ask for (none: no offer).
type offerFound struct {
	At     time.Time `json:"at"`
	Scopes []string  `json:"scopes,omitempty"`
}

// offerFound is the daily check's last finding for the account; false before the first.
func (s *Service) offerFound(ctx context.Context, id model.AccountID) (offerFound, bool, error) {
	value, ok, err := s.Store.AccountSetting(ctx, id, store.SettingOAuthOffer)
	if err != nil || !ok {
		return offerFound{}, false, err
	}
	var f offerFound
	if json.Unmarshal([]byte(value), &f) != nil {
		// Unreadable: as never checked.
		return offerFound{}, false, nil
	}
	if len(f.Scopes) > maxOfferScopes {
		f.Scopes = f.Scopes[:maxOfferScopes]
	}
	return f, true, nil
}

// offerDue is whether a check made at was a day ago, or is in the future (a clock set back).
func (s *Service) offerDue(at time.Time) bool {
	now := s.now()
	return now.Sub(at) >= offerCheckEvery || now.Before(at)
}

// calendarsOn and contactsOn are whether the account uses that side over DAV.
func calendarsOn(a model.Account) bool {
	return a.CalendarVia == model.CalendarViaCalDAV && a.CalDAV != "" && !a.CalDAVOff
}

func contactsOn(a model.Account) bool {
	return a.ContactsVia == model.ContactsViaCardDAV && a.CardDAV != "" && !a.CardDAVOff
}

// notCovered are the sides the account uses whose scope is not among scopes.
func notCovered(a model.Account, scopes []string) []string {
	var out []string
	for _, side := range []struct {
		name, scope string
		on          bool
	}{{SideMail, scopeMail, true}, {SideCalendars, scopeCalendars, calendarsOn(a)}, {SideContacts, scopeContacts, contactsOn(a)}} {
		if side.on && !slices.Contains(scopes, side.scope) {
			out = append(out, side.name)
		}
	}
	return out
}

// serversOffer is whether the password account's servers offer a sign-in by OAuth covering every
// side it uses, from the check found.
func serversOffer(a model.Account, f offerFound) bool {
	return a.Provider == model.Standard && a.Auth == model.AuthPassword && len(f.Scopes) > 0 && len(notCovered(a, f.Scopes)) == 0
}

// checksOffer is whether the account has a daily check: every standard account, so what its servers
// offer stays known (ServerSignIn).
func checksOffer(a model.Account) bool {
	return a.Provider == model.Standard
}

// LookForOAuth has the account's daily check (CheckOAuthOffer) made behind the caller when it is
// due, one at a time per account; the sync of the account's calendars and contacts asks.
func (s *Service) LookForOAuth(ctx context.Context, a model.Account) {
	if !checksOffer(a) {
		return
	}
	last, held, err := s.offerFound(ctx, a.ID)
	if err != nil || held && !s.offerDue(last.At) {
		return
	}
	s.softwareMu.Lock()
	if s.offerChecking[a.ID] {
		s.softwareMu.Unlock()
		return
	}
	if s.offerChecking == nil {
		s.offerChecking = map[model.AccountID]bool{}
	}
	s.offerChecking[a.ID] = true
	s.softwareMu.Unlock()
	done := func() {
		s.softwareMu.Lock()
		delete(s.offerChecking, a.ID)
		s.softwareMu.Unlock()
	}
	started := s.behind().Go(ctx, func(behind context.Context) {
		defer done()
		look, cancel := context.WithTimeout(behind, offerCheckTime)
		defer cancel()
		s.CheckOAuthOffer(look, a)
	})
	if !started {
		done()
	}
}

// CheckOAuthOffer is the account's daily check, when due: for a standard password account, whether
// its servers offer a sign-in by OAuth (FindOAuth from its JMAP and DAV endpoints, never the IMAP
// server's failing sign-in), kept with the account; for every standard
// account, the secret a switch cut short left behind is let go (letGoLeftover). OAuthOfferChanged
// is told when whether its servers offer the sign-in changed. A check cut short keeps nothing.
func (s *Service) CheckOAuthOffer(ctx context.Context, a model.Account) {
	if !checksOffer(a) {
		return
	}
	last, held, err := s.offerFound(ctx, a.ID)
	if err != nil || held && !s.offerDue(last.At) {
		return
	}
	found := offerFound{At: s.now()}
	// The account as it is now, not as the caller read it: a switch may have changed how it signs in.
	a, ok := s.letGoLeftover(ctx, a.ID)
	if !ok {
		return
	}
	if a.Auth == model.AuthPassword {
		find := s.FindOAuth
		if s.LookupOAuth != nil {
			find = s.LookupOAuth
		}
		host := a.IMAP.Host
		if s.JMAPHost != nil {
			host = s.JMAPHost(a)
		}
		var calDAV, cardDAV string
		if calendarsOn(a) {
			calDAV = a.CalDAV
		}
		if contactsOn(a) {
			cardDAV = a.CardDAV
		}
		offer, ok := find(ctx, a.Email, Discovery{IMAP: a.IMAP, SMTP: a.SMTP}, jmapSession(host), calDAV, cardDAV, false)
		if ctx.Err() != nil {
			return
		}
		if ok {
			found.Scopes = slices.Clone(offer.Scopes)
		}
	}
	b, err := json.Marshal(found)
	if err != nil {
		return
	}
	if err := s.Store.SetAccountSetting(ctx, a.ID, store.SettingOAuthOffer, string(b)); err != nil {
		return
	}
	if serversOffer(a, last) != serversOffer(a, found) && s.OAuthOfferChanged != nil {
		s.OAuthOfferChanged(a.ID)
	}
}

// letGoLeftover lets go of the secret a switch stopped between its writes left beside the one the
// account signs in with: the password of an account that signs in on its server's page
// (switchToOAuth), the refresh token of a standard account that signs in with a password
// (switchToPassword). It is done in the account's turn, as the switches make their writes, so a
// switch under way never loses the secret it has just kept. It answers the account as read in the
// turn; false when it could not be read (removed, or ctx ended).
func (s *Service) letGoLeftover(ctx context.Context, id model.AccountID) (model.Account, bool) {
	release, err := s.turn(ctx, id)
	if err != nil {
		return model.Account{}, false
	}
	defer release()
	a, err := s.Store.Account(ctx, id)
	if err != nil {
		return model.Account{}, false
	}
	switch {
	case UsesOAuthBearer(a):
		_ = s.Secrets.Remove(PasswordKey(id))
	case a.Provider == model.Standard && a.Auth == model.AuthPassword:
		_ = s.Secrets.Remove(RefreshKey(id))
	}
	return a, true
}

// switchToOAuth switches the password account existing to the OAuth sign-in tokens came from
// (server), all or nothing: every side it uses must have been granted (tokens' scopes) and its
// servers must take the token, else NotGrantedError and nothing changes. Then, in this order, the
// refresh token is kept, the account becomes OAuth in one store write, and the password goes; a
// stop between any two leaves the account with a credential that works (a password account with an
// unused refresh token beside it, or an OAuth account with its password beside it, the leftover let
// go by the daily check), never with none.
func (s *Service) switchToOAuth(ctx context.Context, existing model.Account, server model.OAuthServer, tokens oauth.Tokens) (model.Account, error) {
	if tokens.Refresh.IsZero() {
		return model.Account{}, oauth.ErrMalformed
	}
	a := existing
	// The user name stays the account's: the servers taking the token for it is what says the
	// mailbox is the same one.
	a.Auth, a.OAuth = model.AuthOAuth, &server
	if sides := notCovered(a, tokens.Scopes); len(sides) > 0 {
		return model.Account{}, &NotGrantedError{Sides: sides}
	}
	if err := s.takesToken(ctx, a, tokens.Access); err != nil {
		return model.Account{}, err
	}
	release, err := s.turn(ctx, a.ID)
	if err != nil {
		return model.Account{}, err
	}
	defer release()
	current, err := s.Store.Account(ctx, a.ID)
	switch {
	case errors.Is(err, store.ErrNoSuchAccount):
		return model.Account{}, ErrNoSuchAccount
	case err != nil:
		return model.Account{}, err
	case current.Auth != model.AuthPassword:
		return model.Account{}, errSwitchedMeanwhile
	case !sameSides(current, existing):
		return model.Account{}, ErrChangedMeanwhile
	}
	if err := KeepSignIn(s.Secrets, a, tokens); err != nil {
		return model.Account{}, err
	}
	var kept model.Account
	err = s.Store.ChangeAccount(ctx, a.ID, func(c model.Account) (model.Account, error) {
		if c.Auth != model.AuthPassword {
			return c, errSwitchedMeanwhile
		}
		if !sameSides(c, existing) {
			return c, ErrChangedMeanwhile
		}
		c.Auth, c.OAuth = model.AuthOAuth, &server
		kept = c
		return c, nil
	})
	if err != nil {
		if !errors.Is(err, errSwitchedMeanwhile) {
			// Still a password account: the refresh token kept for it goes again.
			_ = s.Secrets.Remove(RefreshKey(a.ID))
		}
		if errors.Is(err, store.ErrNoSuchAccount) {
			return model.Account{}, ErrNoSuchAccount
		}
		return model.Account{}, err
	}
	// A failure here leaves the password for the account's next daily check to let go.
	_ = s.Secrets.Remove(PasswordKey(a.ID))
	s.ForgetJMAP(a.ID)
	s.holdOwn(a.ID, tokens)
	if s.OAuthOfferChanged != nil {
		s.OAuthOfferChanged(a.ID)
	}
	return kept, nil
}

// sameSides is whether two copies of an account sign in to the same servers as the same user and
// use the same calendars and contacts.
func sameSides(a, b model.Account) bool {
	return a.IMAP == b.IMAP && a.SMTP == b.SMTP && a.User == b.User && a.MailVia == b.MailVia &&
		calendarsOn(a) == calendarsOn(b) && a.CalDAV == b.CalDAV && contactsOn(a) == contactsOn(b) && a.CardDAV == b.CardDAV
}

// takesToken is whether every server the account uses takes the token: IMAP and SMTP by
// OAUTHBEARER, its JMAP session where its mail comes over JMAP, and its calendars' and contacts'
// servers where those are on. A NotGrantedError names the sides that did not; a server that could
// not be reached is ErrServerUnreachable instead.
func (s *Service) takesToken(ctx context.Context, a model.Account, token model.Secret) error {
	var sides []string
	var first, unreached error
	refused := func(side string, err error) {
		if unreachable(err) {
			unreached = cmp.Or(unreached, err)
			return
		}
		sides = append(sides, side)
		first = cmp.Or(first, err)
	}
	if err := Check(ctx, a, Credential{AccessToken: token, Bearer: true}, s.TLS); err != nil {
		refused(SideMail, err)
	} else if a.MailVia == model.MailViaJMAP {
		host := a.IMAP.Host
		if s.JMAPHost != nil {
			host = s.JMAPHost(a)
		}
		if _, _, err := jmap.Open(ctx, s.JMAPHTTP, host, jmap.Auth{User: a.User, Token: token}); err != nil {
			refused(SideMail, err)
		}
	}
	if calendarsOn(a) {
		if err := s.davTakes(ctx, CalDAV, a.CalDAV, a, Credential{AccessToken: token, Bearer: true}); err != nil {
			refused(SideCalendars, err)
		}
	}
	if contactsOn(a) {
		if err := s.davTakes(ctx, CardDAV, a.CardDAV, a, Credential{AccessToken: token, Bearer: true}); err != nil {
			refused(SideContacts, err)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if unreached != nil {
		// Whether the token is taken there is not known: no side is said not to be granted.
		return fmt.Errorf("%w: %w", ErrServerUnreachable, unreached)
	}
	if len(sides) > 0 {
		return &NotGrantedError{Sides: sides, Err: first}
	}
	return nil
}

// unreachable is whether err is a server that could not be reached or did not answer, not one
// that refused.
func unreachable(err error) bool {
	var ne net.Error
	return errors.Is(err, dav.ErrNet) || errors.Is(err, dav.ErrCertificate) || errors.Is(err, dav.ErrUnknownHost) || errors.As(err, &ne)
}

// davTakes lists the account's calendars or address books at address with the credential (its
// access token, else its password), which goes only to the account's DAV hosts (DAVHosts).
func (s *Service) davTakes(ctx context.Context, service DAVService, address string, a model.Account, c Credential) error {
	at, err := url.Parse(address)
	if err != nil || at.Hostname() == "" {
		return ErrBadDAVAddress
	}
	client := dav.Client{HTTP: s.httpClient(), User: a.User, Password: c.Password, Token: c.AccessToken, Hosts: DAVHosts(at, a)}
	if service == CalDAV {
		_, err = dav.NewCalDAV(client, at).Calendars(ctx)
	} else {
		_, err = dav.NewCardDAV(client, at).AddressBooks(ctx)
	}
	return err
}

// ServerSignIn is whether the account may sign in on its own server's page: its servers offer a
// sign-in covering every side it uses (as the daily check last found, the owner's dismissal aside),
// or it signs in that way now (UsesOAuthBearer). False for every other provider's account.
func (s *Service) ServerSignIn(ctx context.Context, a model.Account) (bool, error) {
	if UsesOAuthBearer(a) {
		return true, nil
	}
	if a.Provider != model.Standard || a.Auth != model.AuthPassword {
		return false, nil
	}
	f, _, err := s.offerFound(ctx, a.ID)
	if err != nil {
		return false, err
	}
	return serversOffer(a, f), nil
}

// PasswordRefusedError is a switch back to a password that kept nothing because the account's JMAP
// session, calendars' or contacts' server (Server: ServerJMAP, SideCalendars or SideContacts) did
// not take the password; Err wraps ErrServerUnreachable where it could not be reached instead. A
// refusal by the IMAP or SMTP server is a *CheckError.
type PasswordRefusedError struct {
	Server string
	Err    error
}

func (e *PasswordRefusedError) Error() string {
	if e.Err == nil {
		return "accounts: the " + e.Server + " server did not take the password"
	}
	return "accounts: the " + e.Server + " server did not take the password: " + e.Err.Error()
}

func (e *PasswordRefusedError) Unwrap() error { return e.Err }

// ServerJMAP names the account's JMAP session in a PasswordRefusedError.
const ServerJMAP = "jmap"
