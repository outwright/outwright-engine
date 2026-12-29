// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/services/accounts"
)

// AccountsPartName is the accounts part's name in the file.
const AccountsPartName = "accounts"

// AccountStore is where the accounts part keeps accounts: the store.
type AccountStore interface {
	Accounts(ctx context.Context) ([]model.Account, error)
	SaveAccount(ctx context.Context, a model.Account) error
	// ChangeAccount edits the account as it is in the write, never bringing a removed one back.
	ChangeAccount(ctx context.Context, id model.AccountID, change func(model.Account) (model.Account, error)) error
	RemoveAccount(ctx context.Context, id model.AccountID) error
}

// Notifications is the owner's Notifications switch per account on this device.
type Notifications interface {
	Notifies(ctx context.Context, id model.AccountID) (bool, error)
	SetNotifies(ctx context.Context, id model.AccountID, on bool) error
}

// AccountsConfig is what the accounts part works with.
type AccountsConfig struct {
	Store AccountStore
	// Secrets holds the passwords and refresh tokens, under accounts.PasswordKey and RefreshKey.
	Secrets   platform.Secrets
	Providers *accounts.Registry
	// Notifications is the Notifications switches; nil keeps none (an account whose switch was on
	// is reported in NotificationsOff).
	Notifications Notifications
	// LastError is what the account's sync last failed with on this device, nil when it last
	// worked; nil asks nothing (mail.Coordinator.LastError).
	LastError func(model.AccountID) error
	// Signatures tells the default signature from the owner's; the zero rule has no default.
	Signatures SignatureRule
	// Title is the part's name for the owner; "" is "Accounts".
	Title string
}

// AccountsPart carries the accounts, each with its password or OAuth refresh token, except an
// own-server OAuth account's, which is the device's alone, and in a direct move, which carries no
// token at all. A refresh token records the client id
// it was issued to: a build that signs in with another one drops it
// and asks the owner to sign in again. A refresh token rotates on renewal, so another one here
// than the file's tells nothing: an OAuth account differs only when this device's sign-in is
// refused.
type AccountsPart struct{ cfg AccountsConfig }

// NewAccountsPart is the accounts part over c.
func NewAccountsPart(c AccountsConfig) *AccountsPart {
	if c.Title == "" {
		c.Title = "Accounts"
	}
	return &AccountsPart{cfg: c}
}

// Name is AccountsPartName.
func (p *AccountsPart) Name() string { return AccountsPartName }

// Title is the part's name for the owner.
func (p *AccountsPart) Title() string { return p.cfg.Title }

// Version is 1.
func (p *AccountsPart) Version() int { return 1 }

// Export is every account with its secret, as kept for its servers (accounts.ReadSecret), and its
// Notifications switch. An account the phone
// could not read (an id that is not a UUID) is left out. The daemon's default signature, or a
// signature marked as the default (SignatureIsDefault, also an empty one), goes as the phone's
// default, which every receiver keeps as its own.
func (p *AccountsPart) Export(ctx context.Context) ([]byte, error) {
	held, err := p.cfg.Store.Accounts(ctx)
	if err != nil {
		return nil, adapter.ErrUnavailable
	}
	entries := []accountEntry{}
	for _, a := range held {
		id, ok := uuidText(string(a.ID))
		if !ok {
			continue
		}
		if p.isDefaultHere(a) {
			a.Signature = PhoneDefaultSignature
		}
		e := accountEntry{Account: wireOf(a, strings.ToUpper(id))}
		on := false
		if p.cfg.Notifications != nil {
			on, _ = p.cfg.Notifications.Notifies(ctx, a.ID)
		}
		e.Notifies = &on
		secret, ok, err := accounts.ReadSecret(p.cfg.Secrets, secretKey(a), a)
		if err != nil {
			return nil, adapter.ErrUnavailable
		}
		// An own server's refresh token is this device's alone (draft-ietf-mailmaint-oauth-public):
		// the receiving device signs in once.
		// Nor is any sign-in token moved directly: the receiving device signs in itself.
		moved := a.Auth == model.AuthOAuth && ctx.Value(forMoveKey{}) != nil
		if ok && !secret.IsZero() && !accounts.UsesOAuthBearer(a) && !moved {
			value := secret.Reveal()
			if a.Auth == model.AuthOAuth {
				e.RefreshToken = &value
				if client := p.clientID(a.Provider); client != "" {
					e.ClientID = &client
				}
			} else {
				e.Password = &value
			}
		}
		entries = append(entries, e)
	}
	return EncodeJSON(accountsContent{Accounts: &entries})
}

// Summary is the accounts the content holds.
func (p *AccountsPart) Summary(content []byte) ([]Item, error) {
	entries, _, err := readAccounts(content)
	if err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(entries))
	for _, e := range entries {
		out = append(out, accountItemOf(e.account))
	}
	return out, nil
}

// Items is the accounts here, read without a secret.
func (p *AccountsPart) Items(ctx context.Context) []Item {
	held, _ := p.cfg.Store.Accounts(ctx)
	out := []Item{}
	for _, a := range held {
		out = append(out, accountItemOf(a))
	}
	return out
}

// Differences is, for each account here by its address: its password when it differs from the
// file's, or its sign-in when refused while the file has a refresh token this build can use
// (password:<address>); its servers and user name when they differ (servers:<address>); and its
// signature when both are the owner's and differ (signature:<address>). The address is
// lower-cased.
func (p *AccountsPart) Differences(ctx context.Context, content []byte) []Difference {
	entries, _, err := readAccounts(content)
	if err != nil {
		return nil
	}
	held, err := p.cfg.Store.Accounts(ctx)
	if err != nil {
		return nil
	}
	byAddress := accountsByAddress(held)
	seen := map[string]bool{}
	var out []Difference
	for _, e := range entries {
		address := strings.ToLower(e.account.Email)
		here, ok := byAddress[address]
		if !ok || seen[address] {
			continue
		}
		seen[address] = true
		if secret, ok := p.replacement(here, e); ok {
			if mine, held, err := accounts.ReadSecret(p.cfg.Secrets, secretKey(here), here); err == nil && held {
				state := ""
				// A refresh token rotates on renewal: an answer about one is never remembered.
				if here.Auth == model.AuthPassword {
					state = DifferenceState(mine.Reveal(), secret)
				}
				out = append(out, Difference{Kind: DifferenceAccountSecret, Part: AccountsPartName, Label: e.account.Email,
					ID: passwordID(address), State: state})
			}
		}
		if d, ok := p.serversDifference(here, e.account); ok {
			out = append(out, d)
		}
		if d, ok := p.signatureDifference(here, e.account); ok {
			out = append(out, d)
		}
	}
	return out
}

func passwordID(address string) string { return "password:" + address }

// Import adds what the content holds and this device does not have, except accounts the owner
// leaves off; an account here takes from the file what the owner chose (Differences).
func (p *AccountsPart) Import(ctx context.Context, content []byte, version int, choices Choices) Report {
	if version > p.Version() {
		return NotRead(p.cfg.Title)
	}
	entries, skipped, err := readAccounts(content)
	if err != nil {
		return Unreadable(p.cfg.Title)
	}
	held, err := p.cfg.Store.Accounts(ctx)
	if err != nil {
		return Unreadable(p.cfg.Title)
	}
	addresses := map[string]bool{}
	ids := map[model.AccountID]bool{}
	for _, a := range held {
		addresses[strings.ToLower(a.Email)] = true
		ids[normalID(a.ID)] = true
	}
	here := hereAccounts{byAddress: accountsByAddress(held), byID: accountsByID(held), updated: map[string]bool{}}
	placedAfter := maxSortOrder(held)
	r := Report{Skipped: skipped}
	for _, e := range entries {
		item := accountItemOf(e.account)
		address := strings.ToLower(e.account.Email)
		if p.importHere(ctx, e, &here, choices, &r) {
			continue
		}
		if addresses[address] || ids[normalID(e.account.ID)] {
			r.Skipped = append(r.Skipped, Skip{Item: item, Reason: AlreadyHere})
			continue
		}
		if _, ok := p.cfg.Providers.Provider(e.account.Provider); !ok {
			r.Skipped = append(r.Skipped, Skip{Item: item, Reason: NotInThisBuild})
			continue
		}
		// On a device with accounts of its own, the restored ones go after them, in their order.
		a := e.account
		if a.MailVia == "" {
			a.MailVia = p.cfg.Providers.MailViaFor(a.Provider)
		}
		a.SignatureIsDefault = p.cfg.Signatures.isDefault(a.Signature)
		a.Signature = p.cfg.Signatures.forNew(a.Signature)
		if len(held) > 0 {
			a.SortOrder = placedAfter.next()
		}
		signInAgain, ok := p.add(ctx, a, e)
		if !ok {
			r.Skipped = append(r.Skipped, Skip{Item: item, Reason: Failed})
			continue
		}
		addresses[address] = true
		ids[normalID(a.ID)] = true
		placedAfter.took(a.SortOrder)
		r.Added = append(r.Added, item)
		if a.SavesContactsToPhone {
			r.SavesContactsToPhone = append(r.SavesContactsToPhone, item)
		}
		p.restoreNotifications(ctx, e, a, item, &r)
		if signInAgain {
			r.SignInAgain = append(r.SignInAgain, item)
		}
	}
	return r
}

// add saves the account with the secret that came along. False when it could not be added
// (nothing of it is kept); otherwise whether the owner signs in again.
func (p *AccountsPart) add(ctx context.Context, a model.Account, e entry) (signInAgain, ok bool) {
	secret, err := p.usableSecret(e)
	if err != nil {
		return false, false
	}
	if err := p.cfg.Store.SaveAccount(ctx, a); err != nil {
		return false, false
	}
	if secret == "" {
		return true, true
	}
	if p.keep(secret, a) {
		return false, true
	}
	// The secret store refused it: the account goes again, or stays without one.
	_ = p.cfg.Secrets.Remove(secretKey(a))
	if err := p.cfg.Store.RemoveAccount(ctx, a.ID); err != nil {
		return true, true
	}
	return false, false
}

// restoreNotifications sets the switch of an account added whose switch was on; one that could
// not be set is reported, still added.
func (p *AccountsPart) restoreNotifications(ctx context.Context, e entry, a model.Account, item Item, r *Report) {
	if !e.notifies {
		return
	}
	if p.cfg.Notifications == nil || p.cfg.Notifications.SetNotifies(ctx, a.ID, true) != nil {
		r.NotificationsOff = append(r.NotificationsOff, item)
	}
}

// fillSecret fills in the secret of an account here (its id matches, as after a backup restored
// without its secret store) when it has none, and changes nothing else. filled is whether it
// was; failed is the secret store refusing.
func (p *AccountsPart) fillSecret(here model.Account, e entry) (filled, failed bool) {
	if here.Auth != e.account.Auth || here.Provider != e.account.Provider {
		return false, false
	}
	_, held, err := accounts.ReadSecret(p.cfg.Secrets, secretKey(here), here)
	if err != nil || held {
		// It has one, or whether it has one is not known: it is left as it is.
		return false, false
	}
	secret, err := p.usableSecret(e)
	if err != nil || secret == "" {
		return false, false
	}
	if !p.keep(secret, here) {
		return false, true
	}
	return true, false
}

// replacement is the file's secret for an account here, when the owner may take it instead of the
// device's: the same kind of account with a provider in this build, a secret this build can use,
// and the device's own secret there and not working (a password that differs, or a refresh token
// whose sign-in is refused). A device without one has it filled in, never asked.
func (p *AccountsPart) replacement(here model.Account, e entry) (string, bool) {
	if here.Auth != e.account.Auth || here.Provider != e.account.Provider {
		return "", false
	}
	if _, ok := p.cfg.Providers.Provider(here.Provider); !ok {
		return "", false
	}
	secret, err := p.usableSecret(e)
	if err != nil || secret == "" {
		return "", false
	}
	mine, held, err := accounts.ReadSecret(p.cfg.Secrets, secretKey(here), here)
	if err != nil || !held || mine.Reveal() == secret {
		return "", false
	}
	if here.Auth == model.AuthOAuth && (p.cfg.LastError == nil || !refusesSignIn(p.cfg.LastError(here.ID))) {
		return "", false
	}
	return secret, true
}

// refusesSignIn is a failure that says the account's sign-in does not work here.
func refusesSignIn(err error) bool {
	if errors.Is(err, accounts.ErrNeedsSignIn) || errors.Is(err, imap.ErrAuthenticationFailed) ||
		errors.Is(err, graph.ErrUnauthorized) {
		return true
	}
	var se *smtp.Error
	return errors.As(err, &se) && se.Kind == smtp.KindAuthenticationFailed
}

// usableSecret is the secret this build keeps for the entry's account, "" when none it can use
// came along (the owner signs in again); an error for an entry not to be added.
func (p *AccountsPart) usableSecret(e entry) (string, error) {
	var secret string
	switch {
	case accounts.UsesOAuthBearer(e.account):
		// An own server's refresh token never comes from another device.
	case e.account.Auth == model.AuthOAuth:
		if ours := p.clientID(e.account.Provider); ours != "" && e.clientID == ours {
			secret = e.refreshToken
		}
	default:
		secret = e.password
	}
	if strings.TrimSpace(e.account.Email) == "" || len(secret) > MaxSecretLength {
		return "", adapter.ErrMalformed
	}
	return secret, nil
}

// clientID is the OAuth client id the provider signs in with in this build; "" for none.
func (p *AccountsPart) clientID(id model.ProviderID) string {
	provider, ok := p.cfg.Providers.Provider(id)
	if !ok {
		return ""
	}
	if o, ok := provider.(accounts.OAuthProvider); ok {
		return o.OAuth().ClientID
	}
	return ""
}

// keep keeps the account's secret in the secret store, bound to its servers; false when the store
// refused it.
func (p *AccountsPart) keep(secret string, a model.Account) bool {
	return accounts.KeepSecret(p.cfg.Secrets, secretKey(a), a, model.NewSecret(secret)) == nil
}

// rebind keeps the secret the account had on its servers before (from) bound to the servers it
// has now (to); true when there was none to carry. False when the secret store refused.
func (p *AccountsPart) rebind(from, to model.Account) bool {
	secret, ok, err := accounts.ReadSecret(p.cfg.Secrets, secretKey(from), from)
	if err != nil {
		return false
	}
	return !ok || accounts.KeepSecret(p.cfg.Secrets, secretKey(to), to, secret) == nil
}

func secretKey(a model.Account) string {
	if a.Auth == model.AuthOAuth {
		return accounts.RefreshKey(a.ID)
	}
	return accounts.PasswordKey(a.ID)
}

func accountItemOf(a model.Account) Item { return Item{Kind: ItemAccount, Label: a.Email} }

// accountsByAddress is the accounts by their address, lower-cased; the first of two with one.
func accountsByAddress(all []model.Account) map[string]model.Account {
	out := map[string]model.Account{}
	for _, a := range all {
		address := strings.ToLower(a.Email)
		if _, ok := out[address]; !ok {
			out[address] = a
		}
	}
	return out
}

func accountsByID(all []model.Account) map[model.AccountID]model.Account {
	out := map[model.AccountID]model.Account{}
	for _, a := range all {
		if _, ok := out[normalID(a.ID)]; !ok {
			out[normalID(a.ID)] = a
		}
	}
	return out
}

// normalID is an id as compared: a UUID's text in any case is one id.
func normalID(id model.AccountID) model.AccountID {
	return model.AccountID(strings.ToLower(string(id)))
}

// sortPlace hands out the sort orders after the device's own.
type sortPlace struct{ last int }

func maxSortOrder(all []model.Account) *sortPlace {
	place := &sortPlace{last: -1}
	for _, a := range all {
		place.took(a.SortOrder)
	}
	return place
}

func (s *sortPlace) took(order int) { s.last = max(s.last, order) }

func (s *sortPlace) next() int {
	if s.last == math.MaxInt {
		return math.MaxInt
	}
	return s.last + 1
}

// Merge is local with the accounts of remote that keepRemote names (by address, lower-cased) and
// local lacks, each entry as remote has it. Both contents are hostile; an entry of remote without
// an address is left out.
func (p *AccountsPart) Merge(local, remote []byte, keepRemote func(item string) bool) ([]byte, error) {
	return mergeList(local, remote, "accounts", func(raw json.RawMessage) (string, bool) {
		address := addressOf(raw)
		return strings.ToLower(address), IsPartAddress(address)
	}, keepRemote)
}
