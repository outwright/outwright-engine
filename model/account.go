// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// AccountID is an account's id, a UUID's text.
type AccountID string

// FolderID is a folder's id in the store.
type FolderID int64

// MessageID is a message's id in the store.
type MessageID int64

// ThreadID names a conversation.
type ThreadID string

// ProviderID is who an account is with: the provider that brought its sign-in, servers and
// quirks. A string, so an account whose provider this build does not carry is kept as it is.
type ProviderID string

// Standard is an account that goes by the standards alone, with no provider's own sign-in: mail
// over IMAP or JMAP and SMTP, calendars and contacts over CalDAV and CardDAV, a password.
const Standard ProviderID = "standard"

// ProviderOf is the provider an id stored or written by any version names: none, or the id
// "own-server" that 0.2.3 and earlier kept, is Standard.
func ProviderOf(id string) ProviderID {
	if id == "" || id == "own-server" {
		return Standard
	}
	return ProviderID(id)
}

// NewAccountID is a new random (version 4) UUID's text.
func NewAccountID() AccountID {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return AccountID(fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]))
}

// Endpoint is where a protocol is spoken. Security is one of lineconn.Security's values.
type Endpoint struct {
	Host     string `json:"host"`
	Port     uint16 `json:"port"`
	Security string `json:"security"`
}

// Auth is how an account proves who it is to its servers.
type Auth string

// The ways of signing in: a password, or an OAuth access token its provider renews.
const (
	AuthPassword Auth = "password"
	AuthOAuth    Auth = "oauth"
)

// CalendarVia is which protocol an account's calendars come over.
type CalendarVia string

// The calendar protocols.
const (
	CalendarViaCalDAV CalendarVia = "calDAV"
	CalendarViaGraph  CalendarVia = "graph"
)

// ContactsVia is which protocol an account's contacts come over.
type ContactsVia string

// The contacts protocols.
const (
	ContactsViaCardDAV ContactsVia = "cardDAV"
	ContactsViaGraph   ContactsVia = "graph"
)

// MailVia is which protocol an account's mail comes over, decided once and kept.
type MailVia string

// The mail protocols.
const (
	// MailViaIMAP is IMAP, with SMTP to send.
	MailViaIMAP MailVia = "imap"
	// MailViaGraph is Graph's mail.
	MailViaGraph MailVia = "graph"
	// MailViaJMAP is JMAP's mail (RFC 8621), with SMTP to send.
	MailViaJMAP MailVia = "jmap"
)

// Colors is how many account colors there are; ColorIndex is below it.
const Colors = 8

// Account is a mail account. Its password or token is not here: it lives in the system's secret
// store.
type Account struct {
	ID AccountID `json:"id"`
	// DisplayName is the name the account's mail goes out under; Name is what it is called.
	DisplayName string `json:"displayName"`
	// Label is the owner's name for the account, "" for its default (Name).
	Label string `json:"label,omitempty"`
	// Initials are the owner's for the account's badge (CleanInitials), "" for its name's.
	Initials   string   `json:"initials,omitempty"`
	Email      string   `json:"email"`
	ColorIndex int      `json:"colorIndex"`
	IMAP       Endpoint `json:"imap"`
	SMTP       Endpoint `json:"smtp"`
	User       string   `json:"user"`
	Signature  string   `json:"signature"`
	// SignatureIsDefault is the signature being the default rather than one the owner wrote, also
	// when the default is empty: a setup writes the phone's default for it.
	SignatureIsDefault bool `json:"signatureIsDefault,omitempty"`
	SortOrder          int  `json:"sortOrder"`
	// CardDAV is the confirmed CardDAV context URL, "" when there is none.
	CardDAV string `json:"cardDAV,omitempty"`
	// CardDAVUnconfirmed is a CardDAV address found off the account's domain, awaiting the owner.
	CardDAVUnconfirmed   string `json:"cardDAVUnconfirmed,omitempty"`
	SavesContactsToPhone bool   `json:"savesContactsToPhone"`
	// CardDAVOff: the owner chose no CardDAV address, and none is looked for.
	CardDAVOff bool `json:"cardDAVOff"`
	// CalDAV is the confirmed CalDAV context URL, "" when there is none.
	CalDAV string `json:"calDAV,omitempty"`
	// CalDAVUnconfirmed is a CalDAV address found off the account's domain, awaiting the owner.
	CalDAVUnconfirmed string `json:"calDAVUnconfirmed,omitempty"`
	// CalDAVOff: the owner chose no CalDAV address, and none is looked for.
	CalDAVOff   bool        `json:"calDAVOff"`
	Auth        Auth        `json:"auth"`
	Provider    ProviderID  `json:"provider"`
	CalendarVia CalendarVia `json:"calendarVia"`
	ContactsVia ContactsVia `json:"contactsVia"`
	// MailVia is how the account's mail comes; "" only on an account kept before it was decided,
	// which is decided once (accounts.Service.DecideMailVia).
	MailVia MailVia `json:"mailVia,omitempty"`
	// Tenant is the tenant id of the account's OAuth sign-in (Microsoft's), "" when unknown.
	Tenant string `json:"tenant,omitempty"`
	// OAuth is where an own-server account that signs in by OAuth gets its tokens: set exactly when
	// Provider is Standard and Auth is AuthOAuth.
	OAuth *OAuthServer `json:"oauth,omitempty"`
	// Addresses are the extra addresses the account sends from, beside Email.
	Addresses []SenderAddress `json:"addresses,omitempty"`
	// ViewedFrom is, on a view of the account as one of its extra addresses (As), the account's
	// own address; "" on the account itself. Never kept.
	ViewedFrom string `json:"-"`
}

// OAuthServer is an own-server account's authorization server: its issuer, the client id it signs
// in as (registered for the account by dynamic registration, or the build's client document), the
// resources its token is for (the JMAP and DAV URLs, the bare IMAP and SMTP host names) and the
// scopes it was signed in with, which a renewal asks for again. None of it is secret.
type OAuthServer struct {
	Issuer   string `json:"issuer"`
	ClientID string `json:"clientID"`
	// Registered: the client id was registered for this account (RFC 7591), not a client document.
	Registered bool     `json:"registered"`
	Resources  []string `json:"resources"`
	Scopes     []string `json:"scopes,omitempty"`
}

// NewAccount is an account on the owner's own server, signed in with a password, its user name
// its address.
func NewAccount(id AccountID, email string, imap, smtp Endpoint) Account {
	a := Account{ID: id, Email: email, User: email, IMAP: imap, SMTP: smtp, MailVia: MailViaIMAP}
	a.fillDefaults()
	return a
}

// fillDefaults gives what is missing or unknown its default, as an account written before the
// field was.
func (a *Account) fillDefaults() {
	if a.Auth != AuthPassword && a.Auth != AuthOAuth {
		a.Auth = AuthPassword
	}
	a.Provider = ProviderOf(string(a.Provider))
	if a.CalendarVia != CalendarViaCalDAV && a.CalendarVia != CalendarViaGraph {
		a.CalendarVia = CalendarViaCalDAV
	}
	if a.ContactsVia != ContactsViaCardDAV && a.ContactsVia != ContactsViaGraph {
		a.ContactsVia = ContactsViaCardDAV
	}
	// A mail type this engine does not know is decided again, as one never decided.
	if a.MailVia != MailViaIMAP && a.MailVia != MailViaGraph && a.MailVia != MailViaJMAP {
		a.MailVia = ""
	}
}

// UnmarshalJSON reads an account, the fields it lacks or does not know as their defaults.
func (a *Account) UnmarshalJSON(b []byte) error {
	type plain Account
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*a = Account(p)
	a.fillDefaults()
	return nil
}

// ErrInvalidAccount is an account that cannot be kept as it is.
var ErrInvalidAccount = errors.New("model: invalid account")

// Validate is whether the account can be kept: an id, an address, both servers, a color, its
// authorization server exactly when it is an own-server OAuth account, its initials (CleanInitials), and its extra addresses (validateSenders).
func (a Account) Validate() error {
	switch {
	case a.ID == "":
		return fmt.Errorf("%w: no id", ErrInvalidAccount)
	case a.Email == "":
		return fmt.Errorf("%w: no address", ErrInvalidAccount)
	case a.IMAP.Host == "" || a.IMAP.Port == 0:
		return fmt.Errorf("%w: no IMAP server", ErrInvalidAccount)
	case a.SMTP.Host == "" || a.SMTP.Port == 0:
		return fmt.Errorf("%w: no SMTP server", ErrInvalidAccount)
	case !IsServerHost(a.IMAP.Host) || !IsServerHost(a.SMTP.Host):
		return fmt.Errorf("%w: a server that is no host name or address", ErrInvalidAccount)
	case a.ColorIndex < 0 || a.ColorIndex >= Colors:
		return fmt.Errorf("%w: color %d", ErrInvalidAccount, a.ColorIndex)
	case (a.OAuth != nil) != (a.Provider == Standard && a.Auth == AuthOAuth):
		return fmt.Errorf("%w: an authorization server only for an own-server OAuth account", ErrInvalidAccount)
	}
	if clean, err := CleanInitials(a.Initials); err != nil || clean != a.Initials {
		return fmt.Errorf("%w: initials %q", ErrInvalidAccount, a.Initials)
	}
	return a.validateSenders()
}

// SameMailbox is whether two versions of an account sign in to the same mailbox: the same user name
// on the same IMAP host. Another port or security, or another outgoing server, is the same mailbox.
func SameMailbox(a, b Account) bool {
	return a.User == b.User && strings.EqualFold(a.IMAP.Host, b.IMAP.Host)
}
