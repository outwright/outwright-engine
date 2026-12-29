// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/model"
)

// The accounts part's JSON, version 1, as the setup file's format has it and the phone writes it: the
// account as the phone's model encodes it (its id as {"raw": UUID}), plus its secret. Each account
// is read on its own: one with a field the phone requires missing or of the wrong type, or with a
// value out of range, is skipped as failed; one naming a server security, sign-in or protocol this
// version does not know is skipped as not in this version; every other account comes in. A server's
// security is named as the phone names it (tls, startTLS, plainLoopbackOnly). Numbers are read as
// the phone's JSONDecoder reads them (phoneInt). An account without a mailVia (a file written
// before it was carried) is given its provider's on import.

type accountsContent struct {
	Accounts *[]accountEntry `json:"accounts"`
}

// accountsRead is the accounts part as read: each entry apart, so one that cannot be read is
// skipped alone.
type accountsRead struct {
	Accounts *[]json.RawMessage `json:"accounts"`
}

type accountEntry struct {
	Account      wireAccount `json:"account"`
	ClientID     *string     `json:"clientID,omitempty"`
	Notifies     *bool       `json:"notifies,omitempty"`
	Password     *string     `json:"password,omitempty"`
	RefreshToken *string     `json:"refreshToken,omitempty"`
}

type wireID struct {
	Raw *string `json:"raw"`
}

type wireEndpoint struct {
	Host     *string   `json:"host"`
	Port     *phoneInt `json:"port"`
	Security *string   `json:"security"`
}

// wireAccount is the phone's Account, its fields in sorted order. The pointers are the fields
// the phone requires; the others it reads as absent when missing.
type wireAccount struct {
	// Addresses are the account's extra sender addresses, read leniently: any that cannot be kept
	// are left out, never the account.
	Addresses          json.RawMessage `json:"addresses,omitempty"`
	Auth               *string         `json:"auth,omitempty"`
	CalDAV             *string         `json:"calDAV,omitempty"`
	CalDAVOff          bool            `json:"calDAVOff"`
	CalDAVUnconfirmed  *string         `json:"calDAVUnconfirmed,omitempty"`
	CalendarVia        *string         `json:"calendarVia,omitempty"`
	CardDAV            *string         `json:"cardDAV,omitempty"`
	CardDAVOff         bool            `json:"cardDAVOff"`
	CardDAVUnconfirmed *string         `json:"cardDAVUnconfirmed,omitempty"`
	ColorIndex         *phoneInt       `json:"colorIndex"`
	ContactsVia        *string         `json:"contactsVia,omitempty"`
	DisplayName        *string         `json:"displayName"`
	Email              *string         `json:"email"`
	ID                 *wireID         `json:"id"`
	IMAP               *wireEndpoint   `json:"imap"`
	Initials           *string         `json:"initials,omitempty"`
	Label              *string         `json:"label,omitempty"`
	MailVia            *string         `json:"mailVia,omitempty"`
	// OAuth is an own-server OAuth account's authorization server, without the client id this
	// device was registered under, which is no other device's.
	OAuth                *wireOAuth    `json:"oauth,omitempty"`
	Provider             *string       `json:"provider,omitempty"`
	SavesContactsToPhone bool          `json:"savesContactsToPhone"`
	Signature            *string       `json:"signature"`
	SMTP                 *wireEndpoint `json:"smtp"`
	SortOrder            *phoneInt     `json:"sortOrder"`
	User                 *string       `json:"user"`
}

// wireOAuth is an own-server OAuth account's authorization server: its issuer, and the resources
// and scopes it was signed in for.
type wireOAuth struct {
	Issuer    string   `json:"issuer"`
	Resources []string `json:"resources,omitempty"`
	Scopes    []string `json:"scopes,omitempty"`
}

// The bounds of an authorization server read from a file: more is left out.
const (
	maxOAuthValues = 16
	maxOAuthValue  = 2048
)

// oauthServer is the account's authorization server as the file has it, with no client id: the
// receiving device registers its own when the owner signs in there. A value too long, or past
// the first maxOAuthValues, is left out; an issuer too long is none.
func (w *wireOAuth) oauthServer() *model.OAuthServer {
	o := &model.OAuthServer{}
	if w == nil {
		return o
	}
	if len(w.Issuer) <= maxOAuthValue {
		o.Issuer = w.Issuer
	}
	o.Resources, o.Scopes = boundedValues(w.Resources), boundedValues(w.Scopes)
	return o
}

func boundedValues(values []string) []string {
	var out []string
	for _, v := range values {
		if len(out) == maxOAuthValues {
			break
		}
		if v != "" && len(v) <= maxOAuthValue {
			out = append(out, v)
		}
	}
	return out
}

func wireOAuthOf(a model.Account) *wireOAuth {
	if a.OAuth == nil {
		return nil
	}
	return &wireOAuth{Issuer: a.OAuth.Issuer, Resources: a.OAuth.Resources, Scopes: a.OAuth.Scopes}
}

// phoneInt is a whole number as the phone's JSONDecoder reads one: written as an integer, or with
// a fraction or an exponent that leaves a whole number (993.0, 9.93e2), within int64. A fraction,
// text or anything else is an error. Each field checks its own range.
type phoneInt int64

func (n *phoneInt) UnmarshalJSON(b []byte) error {
	text := string(b)
	if text == "" || (text[0] != '-' && (text[0] < '0' || text[0] > '9')) {
		return strconv.ErrSyntax
	}
	if v, err := strconv.ParseInt(text, 10, 64); err == nil {
		*n = phoneInt(v)
		return nil
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || f != math.Trunc(f) || f < math.MinInt64 || f >= math.MaxInt64 {
		return strconv.ErrRange
	}
	*n = phoneInt(f)
	return nil
}

func intOf(v int) *phoneInt { return Ptr(phoneInt(v)) }

// asInt is n as an int; false out of range.
func (n phoneInt) asInt() (int, bool) {
	return int(n), int64(int(n)) == int64(n)
}

// entry is an accounts part's entry as read: the account, and its secret.
type entry struct {
	account      model.Account
	password     string
	refreshToken string
	clientID     string
	notifies     bool
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// phoneSecurity is the engine's security names (lineconn's) as the phone's TransportSecurity
// names them in a setup; engineSecurity is the way back. They are the only ones either reads.
var (
	phoneSecurity  = map[string]string{"tls": "tls", "starttls": "startTLS", "plain-loopback": "plainLoopbackOnly"}
	engineSecurity = map[string]string{"tls": "tls", "startTLS": "starttls", "plainLoopbackOnly": "plain-loopback"}
)

func wireEndpointOf(e model.Endpoint) *wireEndpoint {
	security, ok := phoneSecurity[e.Security]
	if !ok {
		// Not one the engine connects with either: written as it is, which the phone cannot use.
		security = e.Security
	}
	return &wireEndpoint{Host: Ptr(e.Host), Port: Ptr(phoneInt(e.Port)), Security: Ptr(security)}
}

// wireOf is a as the phone encodes it, under id.
func wireOf(a model.Account, id string) wireAccount {
	return wireAccount{
		Auth: Ptr(string(a.Auth)), CalDAV: optional(a.CalDAV), CalDAVOff: a.CalDAVOff,
		CalDAVUnconfirmed: optional(a.CalDAVUnconfirmed), CalendarVia: Ptr(string(a.CalendarVia)),
		CardDAV: optional(a.CardDAV), CardDAVOff: a.CardDAVOff, CardDAVUnconfirmed: optional(a.CardDAVUnconfirmed),
		ColorIndex: intOf(a.ColorIndex), ContactsVia: Ptr(string(a.ContactsVia)), DisplayName: Ptr(a.DisplayName),
		Email: Ptr(a.Email), ID: &wireID{Raw: &id}, IMAP: wireEndpointOf(a.IMAP), MailVia: optional(string(a.MailVia)),
		Label: optional(a.Label), Initials: optional(a.Initials), OAuth: wireOAuthOf(a),
		Provider:             Ptr(string(a.Provider)),
		SavesContactsToPhone: a.SavesContactsToPhone, Signature: Ptr(a.Signature), SMTP: wireEndpointOf(a.SMTP),
		SortOrder: intOf(a.SortOrder), User: Ptr(a.User), Addresses: wireAddresses(a.Addresses),
	}
}

// wireAddresses is the extra sender addresses as the file carries them, nil for none.
func wireAddresses(list []model.SenderAddress) json.RawMessage {
	if len(list) == 0 {
		return nil
	}
	b, err := json.Marshal(list)
	if err != nil {
		return nil
	}
	return b
}

// senders is a's extra sender addresses from the file: none when they cannot be read or kept.
func (w wireAccount) senders(a model.Account) []model.SenderAddress {
	if len(w.Addresses) == 0 {
		return nil
	}
	var list []model.SenderAddress
	if json.Unmarshal(w.Addresses, &list) != nil {
		return nil
	}
	with := a
	with.Addresses = list
	if with.Validate() != nil && a.Validate() == nil {
		return nil
	}
	return list
}

// oldMicrosoftAuth is what auth was called for a Microsoft account before providers.
const oldMicrosoftAuth = "microsoft"

// endpoint is the endpoint in the engine's names, or why it cannot be had: Failed for one missing
// a field, with a port out of range or a host that is no host name or address, NotInThisBuild
// for a security the phone does not name (its TransportSecurity, case and all).
func (w wireEndpoint) endpoint() (model.Endpoint, SkipReason) {
	if w.Host == nil || w.Port == nil || w.Security == nil || *w.Port < 0 || *w.Port > math.MaxUint16 ||
		!model.IsServerHost(*w.Host) {
		return model.Endpoint{}, Failed
	}
	security, ok := engineSecurity[*w.Security]
	if !ok {
		return model.Endpoint{}, NotInThisBuild
	}
	return model.Endpoint{Host: *w.Host, Port: uint16(*w.Port), Security: security}, ""
}

// account is the account the phone's model would read, its id lower-cased, or why it cannot be
// had: Failed for a field missing or out of range, NotInThisBuild for a security, sign-in or
// protocol this version does not know. A sign-in or protocol left out, or empty, is the phone's
// default, as a file written before it was carried has it.
func (w wireAccount) account() (model.Account, SkipReason) {
	if w.ID == nil || w.ID.Raw == nil || w.DisplayName == nil || w.Email == nil || w.ColorIndex == nil ||
		w.IMAP == nil || w.SMTP == nil || w.User == nil || w.Signature == nil || w.SortOrder == nil {
		return model.Account{}, Failed
	}
	id, ok := uuidText(*w.ID.Raw)
	color, ok1 := w.ColorIndex.asInt()
	order, ok2 := w.SortOrder.asInt()
	if !ok || !ok1 || !ok2 {
		return model.Account{}, Failed
	}
	imapAt, why := w.IMAP.endpoint()
	smtpAt, why2 := w.SMTP.endpoint()
	switch {
	case why == Failed || why2 == Failed:
		return model.Account{}, Failed
	case why != "" || why2 != "":
		return model.Account{}, NotInThisBuild
	}
	a := model.Account{
		ID: model.AccountID(strings.ToLower(id)), DisplayName: *w.DisplayName, Email: *w.Email,
		ColorIndex: color, IMAP: imapAt, SMTP: smtpAt, User: *w.User, Signature: *w.Signature,
		SortOrder: order, CalDAVOff: w.CalDAVOff, CardDAVOff: w.CardDAVOff,
		SavesContactsToPhone: w.SavesContactsToPhone,
	}
	a.Addresses = w.senders(a)
	a.CalDAV, a.CalDAVUnconfirmed = deref(w.CalDAV), deref(w.CalDAVUnconfirmed)
	a.CardDAV, a.CardDAVUnconfirmed = deref(w.CardDAV), deref(w.CardDAVUnconfirmed)
	auth := deref(w.Auth)
	oldMicrosoft := auth == oldMicrosoftAuth
	switch {
	case auth == "" || auth == string(model.AuthPassword):
		a.Auth = model.AuthPassword
	case oldMicrosoft || auth == string(model.AuthOAuth):
		a.Auth = model.AuthOAuth
	default:
		return model.Account{}, NotInThisBuild
	}
	a.Provider = model.Standard
	switch {
	case deref(w.Provider) != "":
		a.Provider = model.ProviderOf(*w.Provider)
	case oldMicrosoft:
		a.Provider = oldMicrosoftAuth
	}
	a.CalendarVia, a.ContactsVia = model.CalendarViaCalDAV, model.ContactsViaCardDAV
	if oldMicrosoft {
		a.CalendarVia, a.ContactsVia = model.CalendarViaGraph, model.ContactsViaGraph
	}
	switch v := model.CalendarVia(deref(w.CalendarVia)); v {
	case "":
	case model.CalendarViaCalDAV, model.CalendarViaGraph:
		a.CalendarVia = v
	default:
		return model.Account{}, NotInThisBuild
	}
	switch v := model.ContactsVia(deref(w.ContactsVia)); v {
	case "":
	case model.ContactsViaCardDAV, model.ContactsViaGraph:
		a.ContactsVia = v
	default:
		return model.Account{}, NotInThisBuild
	}
	switch v := model.MailVia(deref(w.MailVia)); v {
	case "":
	case model.MailViaIMAP, model.MailViaGraph, model.MailViaJMAP:
		a.MailVia = v
	default:
		return model.Account{}, NotInThisBuild
	}
	if a.Provider == model.Standard && a.Auth == model.AuthOAuth {
		a.OAuth = w.OAuth.oauthServer()
	}
	a.Label = strings.TrimSpace(deref(w.Label))
	// Initials no account may have are the badge's own.
	if initials, err := model.CleanInitials(deref(w.Initials)); err == nil {
		a.Initials = initials
	}
	return a, ""
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// readAccounts is the entries of an accounts part, and the accounts in it that cannot be had,
// each by its address where it has one as text and why (account); adapter.ErrMalformed for a part
// that is no list of accounts, adapter.ErrTooLarge over the limits.
func readAccounts(content []byte) ([]entry, []Skip, error) {
	var doc accountsRead
	if err := DecodeJSON(content, &doc); err != nil {
		return nil, nil, err
	}
	if doc.Accounts == nil {
		return nil, nil, adapter.ErrMalformed
	}
	if len(*doc.Accounts) > MaxItems {
		return nil, nil, adapter.ErrTooLarge
	}
	out := make([]entry, 0, len(*doc.Accounts))
	var skipped []Skip
	for i, raw := range *doc.Accounts {
		var w accountEntry
		why := Failed
		var a model.Account
		if json.Unmarshal(raw, &w) == nil {
			a, why = w.Account.account()
		}
		if why != "" {
			skipped = append(skipped, Skip{Item: Item{Kind: ItemAccount, Label: skipLabel(addressOf(raw), i+1)}, Reason: why})
			continue
		}
		e := entry{account: a, password: deref(w.Password), refreshToken: deref(w.RefreshToken), clientID: deref(w.ClientID)}
		e.notifies = w.Notifies != nil && *w.Notifies
		out = append(out, e)
	}
	return out, skipped, nil
}

// addressOf is the address an account entry names, as text, or "" when it names none.
func addressOf(raw json.RawMessage) string {
	var named struct {
		Account struct {
			Email json.RawMessage `json:"email"`
		} `json:"account"`
	}
	var address string
	if json.Unmarshal(raw, &named) != nil || json.Unmarshal(named.Account.Email, &address) != nil {
		return ""
	}
	return address
}

// uuidText is text as a UUID's, 8-4-4-4-12 hex digits in either case, as the phone reads one;
// false for anything else.
func uuidText(text string) (string, bool) {
	if len(text) != 36 {
		return "", false
	}
	for i := range len(text) {
		c := text[i]
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if c != '-' {
				return "", false
			}
		case !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'):
			return "", false
		}
	}
	return text, true
}
