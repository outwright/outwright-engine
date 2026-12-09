// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package gmail is Gmail and Google Workspace as a provider: an account signs in with an app
// password, its mail at Google's IMAP and SMTP, its calendars and contacts at the CalDAV and
// CardDAV addresses that take an app password. What Gmail does differently in sync is keyed by
// the server's own capability, in the mail service, not here.
package gmail

import (
	"context"
	"net/url"
	"strings"
	"unicode"

	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// ID is the provider's id, as its accounts carry it.
const ID model.ProviderID = "gmail"

// Google's servers. The current CalDAV endpoint (apidata.googleusercontent.com/caldav/v2)
// refuses an app password; the older one takes it.
var (
	imapAt      = model.Endpoint{Host: "imap.gmail.com", Port: 993, Security: "tls"}
	smtpAt      = model.Endpoint{Host: "smtp.gmail.com", Port: 465, Security: "tls"}
	calDAVBase  = "https://www.google.com/calendar/dav/"
	cardDAVBase = "https://www.googleapis.com/carddav/v1/principals/"
	ownDomains  = map[string]bool{"gmail.com": true, "googlemail.com": true}
	exchangers  = []string{".google.com", ".googlemail.com"}
)

// Provider is Gmail. Its zero value is Google's servers; a test sets its own in their place (the
// DAV addresses then the same for every address).
type Provider struct {
	IMAP, SMTP      model.Endpoint
	CalDAV, CardDAV string
}

var (
	_ accounts.PasswordProvider = Provider{}
	_ accounts.Claimer          = Provider{}
	_ accounts.RecordKeeper     = Provider{}
	_ accounts.JMAPTrier        = Provider{}
)

// ID is ID.
func (Provider) ID() model.ProviderID { return ID }

// TriesJMAP is false: Gmail offers no JMAP, and its server is never asked.
func (Provider) TriesJMAP() bool { return false }

// Tokens is nil: Gmail's accounts sign in with an app password here.
func (Provider) Tokens() accounts.TokenSource { return nil }

// Preset is the address's servers: the CalDAV principal path-escaped (as Google names it), the
// CardDAV one as the address stands.
func (p Provider) Preset(email string) accounts.PresetServers {
	address := strings.ToLower(strings.TrimSpace(email))
	s := accounts.PresetServers{IMAP: imapAt, SMTP: smtpAt,
		CalDAV:  calDAVBase + calendarName(address) + "/user/",
		CardDAV: cardDAVBase + address + "/"}
	if p.IMAP.Host != "" {
		s.IMAP = p.IMAP
	}
	if p.SMTP.Host != "" {
		s.SMTP = p.SMTP
	}
	if p.CalDAV != "" {
		s.CalDAV = p.CalDAV
	}
	if p.CardDAV != "" {
		s.CardDAV = p.CardDAV
	}
	return s
}

// NormalizePassword drops the spaces Google shows an app password with, and any other white
// space pasted along.
func (Provider) NormalizePassword(password model.Secret) model.Secret {
	return model.NewSecret(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, password.Reveal()))
}

// Knows is whether the address is at gmail.com or googlemail.com.
func (Provider) Knows(email string) bool {
	domain, ok := accounts.Domain(strings.TrimSpace(email))
	return ok && ownDomains[domain]
}

// OwnerKeepsRecords is whether the owner can add a DNS record for the address: not at Google's
// own consumer domains, yes for a Workspace address on any other domain.
func (p Provider) OwnerKeepsRecords(_ model.Account, address string) bool {
	return !p.Knows(address)
}

// Claims is Knows, else whether every most preferred mail exchanger of the domain is Google's
// (Google Workspace). Only the domain is looked up.
func (p Provider) Claims(ctx context.Context, r doh.Resolver, email string) bool {
	if p.Knows(email) {
		return true
	}
	domain, ok := accounts.Domain(strings.TrimSpace(email))
	if !ok || r == nil {
		return false
	}
	records, err := r.MX(ctx, domain)
	if err != nil || len(records) == 0 {
		return false
	}
	best := records[0].Preference
	for _, m := range records {
		best = min(best, m.Preference)
	}
	for _, m := range records {
		if m.Preference != best {
			continue
		}
		host := strings.TrimSuffix(strings.ToLower(m.Host), ".")
		if !isGoogle(host) {
			return false
		}
	}
	return true
}

func isGoogle(host string) bool {
	for _, suffix := range exchangers {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// calendarName is the address as Google's CalDAV names its principal: path-escaped, "@" too.
func calendarName(address string) string {
	return strings.ReplaceAll(url.PathEscape(address), "@", "%40")
}
