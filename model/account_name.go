// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// MaxInitials is how many characters an account's own initials may have.
const MaxInitials = 3

// Name is what the account is called where it is shown: the owner's name for it, else its
// domain's (DefaultAccountName). The name its mail goes out under is DisplayName.
func (a Account) Name() string {
	if label := strings.TrimSpace(a.Label); label != "" {
		return label
	}
	return DefaultAccountName(a.Email)
}

// mailboxSites are the domains whose addresses are many people's mailboxes at one provider, and
// what such an account is called: the domain would only name the provider anyway.
var mailboxSites = map[string]string{
	"outlook": "Outlook.com", "hotmail": "Outlook.com", "live": "Outlook.com", "msn.com": "Outlook.com",
	"gmail.com": "Gmail", "googlemail.com": "Gmail",
	"icloud.com": "iCloud", "me.com": "iCloud", "mac.com": "iCloud",
	"yahoo": "Yahoo", "ymail.com": "Yahoo", "aol.com": "AOL",
	"proton.me": "Proton", "protonmail.com": "Proton", "pm.me": "Proton",
	"gmx": "GMX", "web.de": "WEB.DE", "fastmail.com": "Fastmail", "fastmail.fm": "Fastmail",
	"zoho.com": "Zoho", "yandex": "Yandex", "mail.ru": "Mail.ru",
}

// mailboxFamilies are the mailboxSites keyed by their first label: the provider has one domain
// per country (hotmail.co.uk, yahoo.se, gmx.de).
var mailboxFamilies = map[string]bool{"outlook": true, "hotmail": true, "live": true, "yahoo": true, "gmx": true, "yandex": true}

// DefaultAccountName is what an account at the address is called until the owner names it: its
// domain's registered name, capitalised ("Brightpost" for brightpost.eu), or the provider's for a
// provider's shared mailboxes ("Gmail"). An address without a domain is its own name.
func DefaultAccountName(email string) string {
	at := strings.LastIndexByte(email, '@')
	if at < 0 || at == len(email)-1 {
		return email
	}
	domain := strings.TrimSuffix(strings.ToLower(email[at+1:]), ".")
	if unicoded, err := idna.ToUnicode(domain); err == nil {
		domain = unicoded
	}
	registered, err := publicsuffix.EffectiveTLDPlusOne(domain)
	if err != nil {
		registered = domain
	}
	first, _, _ := strings.Cut(registered, ".")
	if name, ok := mailboxSites[registered]; ok {
		return name
	}
	if mailboxFamilies[first] {
		return mailboxSites[first]
	}
	if first == "" {
		return email
	}
	r, size := utf8.DecodeRuneInString(first)
	return string(unicode.ToUpper(r)) + first[size:]
}

// CleanInitials is initials the owner typed for an account, trimmed: at most MaxInitials
// characters, none of them a space or a control character. Empty means the account's badge
// takes them from its name.
func CleanInitials(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > MaxInitials {
		return "", fmt.Errorf("%w: initials are at most %d characters", ErrInvalidAccount, MaxInitials)
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", fmt.Errorf("%w: initials without spaces", ErrInvalidAccount)
		}
	}
	return s, nil
}
