// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	accountservice "github.com/outwright/outwright-engine/services/accounts"
)

// ProviderAnswer is accounts.provider's answer: whose the address is, and whether its accounts
// sign in in the browser (else with a password).
type ProviderAnswer struct {
	Provider string `json:"provider"`
	OAuth    bool   `json:"oauth"`
}

// SignIn is accounts.signin (accounts) and accounts.provider (read).
func SignIn(d Deps) []commands.Spec {
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "accounts.signin", CLIPath: "accounts signin", Title: "Sign in to an account", Group: group,
				Summary: "Sign in to an account in the browser. A new account, such as Outlook.com or one on your own server that offers it, or one that asks you to sign in again.",
				Class:   protocol.ClassAccounts,
				Params: []protocol.Param{
					{Name: "email", Kind: protocol.KindString, Required: true, Positional: 1,
						Help: "The account's address, such as me@outlook.com"},
					{Name: "provider", Kind: protocol.KindString, CLIHidden: true},
					// A new account on the owner's own server: what the owner changed on Add account's
					// form, as accounts.add takes it.
					{Name: "imap", Kind: protocol.KindString, CLIHidden: true,
						Help: "A new account on your own server: the incoming mail server, as accounts.add takes it"},
					{Name: "smtp", Kind: protocol.KindString, CLIHidden: true,
						Help: "A new account on your own server: the outgoing mail server, as accounts.add takes it"},
					{Name: "caldav", Kind: protocol.KindString, CLIHidden: true,
						Help: "A new account on your own server: where your calendars are, such as https://dav.example.org/"},
					{Name: "carddav", Kind: protocol.KindString, CLIHidden: true,
						Help: "A new account on your own server: where your contacts are, such as https://dav.example.org/"},
					{Name: "calendars", Kind: protocol.KindBool, CLIHidden: true,
						Help: "A new account on your own server: bring in its calendars too (yes, the default)"},
					{Name: "contacts", Kind: protocol.KindBool, CLIHidden: true,
						Help: "A new account on your own server: bring in its contacts too (yes, the default)"},
					{Name: paramUseJMAP, Kind: protocol.KindBool, CLIHidden: true,
						Help: "A new account on your own server: sync its mail over JMAP where its server offers it (yes, the default), or over IMAP (no)"},
				},
				Trusted: accountTrusted,
			},
			Run:     d.signIn,
			Confirm: confirmSignIn,
		},
		{
			Command: protocol.Command{
				Name: "accounts.provider", Title: "Find an address's provider", Group: group,
				Summary: "Say whose an address is by its domain, without looking the domain up, and whether it signs in in the browser or with a password.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{{Name: "email", Kind: protocol.KindString, Required: true,
					Help: "The address, such as me@example.org"}},
				Trusted: []string{"provider", "oauth"},
			},
			Run: d.provider,
		},
		signInOffer(d),
	}
}

func (d Deps) provider(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	// A read: the providers' own domains say, and no domain an agent chose is looked up.
	id := d.Accounts.KnownProviderFor(strings.TrimSpace(req.Params["email"]))
	answer := ProviderAnswer{Provider: string(id), OAuth: d.oauthProvider(id)}
	text := "It signs in with a password."
	if answer.OAuth {
		text = "It signs in in the browser."
	}
	return commands.Result{Payload: answer, Answer: text}, nil
}

// oauthProvider is whether the registered provider's accounts sign in in the browser.
func (d Deps) oauthProvider(id model.ProviderID) bool {
	p, ok := d.Accounts.Providers.Provider(id)
	_, oauth := p.(accountservice.OAuthProvider)
	return ok && oauth
}

// confirmSignIn is what the owner is asked before an account is signed in to: the address, and
// the provider and servers given.
func confirmSignIn(req commands.Request) protocol.Ask {
	email := strings.TrimSpace(req.Params["email"])
	report := map[string]string{"email": email}
	for _, key := range []string{"provider", "imap", "smtp", "caldav", "carddav"} {
		if v := req.Params[key]; v != "" {
			report[key] = v
		}
	}
	b, _ := json.Marshal(report)
	return protocol.Ask{Text: fmt.Sprintf("Sign in to %s in the browser?", strconv.Quote(email)), Report: b}
}

func (d Deps) signIn(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
	email := strings.TrimSpace(req.Params["email"])
	provider := model.ProviderID(strings.TrimSpace(req.Params["provider"]))
	if provider == "" {
		provider = d.Accounts.ProviderFor(ctx, email)
	}
	if provider == model.Standard {
		return d.signInOwn(ctx, sink, email, req.Params)
	}
	if !d.oauthProvider(provider) {
		return commands.Result{}, errNoSignIn
	}
	return d.signInTo(ctx, sink, func(ctx context.Context) (model.Account, error) {
		return d.Accounts.SignIn(ctx, provider, email)
	})
}

// errNoSignIn is an address that does not sign in in the browser.
var errNoSignIn = &commands.Failure{Code: protocol.CodeResolveFailed,
	Msg: "this address does not sign in in the browser; add it with its password", Use: "accounts.add"}

// signInOwn signs in to an address on the owner's own server by OAuth, where its servers offer it:
// an account of the address signed in to again with its own servers' offer (a password account
// switched to OAuth, all or nothing), else a new one with what the owner changed on Add account's
// form (params, as accounts.add takes them) and the offer Add account's lookup found
// (accounts.discover) when it was for the same servers, else one looked up now.
func (d Deps) signInOwn(ctx context.Context, sink commands.Sink, email string, params map[string]string) (commands.Result, error) {
	all, err := d.Accounts.List(ctx)
	if err != nil {
		return commands.Result{}, err
	}
	var existing *model.Account
	for i := range all {
		if all[i].Provider == model.Standard && strings.EqualFold(all[i].Email, email) {
			existing = &all[i]
			break
		}
	}
	if existing != nil {
		offer, ok := d.Accounts.OwnOAuthFor(ctx, *existing)
		if !ok {
			return commands.Result{}, errNoSignIn
		}
		return d.signInTo(ctx, sink, func(ctx context.Context) (model.Account, error) {
			return d.Accounts.SignInOwn(ctx, email, offer, existing)
		})
	}
	r, err := addRequest(params)
	if err != nil {
		return commands.Result{}, err
	}
	choices := accountservice.OwnChoices{NoCalendars: r.NoCalendars, NoContacts: r.NoContacts, UseJMAP: r.UseJMAP}
	if choices.CalDAV, err = accountservice.GivenDAV(r.CalDAV); err != nil {
		return commands.Result{}, addErr(err)
	}
	if choices.CardDAV, err = accountservice.GivenDAV(r.CardDAV); err != nil {
		return commands.Result{}, addErr(err)
	}
	offer, ok := d.ownOffer(ctx, email, r, choices)
	if !ok {
		return commands.Result{}, errNoSignIn
	}
	return d.signInTo(ctx, sink, func(ctx context.Context) (model.Account, error) {
		return d.Accounts.SignInOwnWith(ctx, email, offer, nil, choices)
	})
}

// ownOffer is the offer for a new own-server account's servers: those the owner gave, the rest as
// Add account's lookup found them (held for the address) or as found now. The held offer is used
// only when it was found for the very same servers; else they are asked now.
func (d Deps) ownOffer(ctx context.Context, email string, r accountservice.AddRequest, choices accountservice.OwnChoices) (accountservice.OAuthOffer, bool) {
	held, isHeld := d.Accounts.HeldOAuth(email)
	found, calDAV, cardDAV := held.Discovery, held.CalDAV, held.CardDAV
	if !isHeld && (r.IMAP == nil || r.SMTP == nil || (choices.CalDAV == "" && !r.NoCalendars) || (choices.CardDAV == "" && !r.NoContacts)) {
		if d.Accounts.DoH == nil {
			return accountservice.OAuthOffer{}, false
		}
		var err error
		if found, _, err = d.Accounts.DiscoverFor(ctx, email); err != nil {
			return accountservice.OAuthOffer{}, false
		}
		if r.IMAP != nil {
			found.IMAP = *r.IMAP
		}
		if r.SMTP != nil {
			found.SMTP = *r.SMTP
		}
		cal, card := d.Accounts.FoundDAV(ctx, email, found.IMAP, found.SMTP)
		calDAV, cardDAV = cal.URL, card.URL
	}
	servers := accountservice.Discovery{IMAP: found.IMAP, SMTP: found.SMTP}
	if r.IMAP != nil {
		servers.IMAP = *r.IMAP
	}
	if r.SMTP != nil {
		servers.SMTP = *r.SMTP
	}
	calDAV, cardDAV = cmp.Or(choices.CalDAV, calDAV), cmp.Or(choices.CardDAV, cardDAV)
	if isHeld && servers.IMAP == held.Discovery.IMAP && servers.SMTP == held.Discovery.SMTP && calDAV == held.CalDAV && cardDAV == held.CardDAV {
		return held, true
	}
	if servers.IMAP.Host == "" || servers.SMTP.Host == "" {
		return accountservice.OAuthOffer{}, false
	}
	return d.Accounts.OwnOAuth(ctx, email, servers, calDAV, cardDAV)
}

// signInTo signs in in the browser (signIn), and syncs the account kept.
func (d Deps) signInTo(ctx context.Context, sink commands.Sink, signIn func(context.Context) (model.Account, error)) (commands.Result, error) {
	// The client is told when the browser shows the page, by its host alone.
	opened := accountservice.WithBrowserOpened(ctx, func(host string) {
		sink.Progress("The browser is open at " + host + ": sign in there.")
	})
	// Waiting on the owner in the browser, the sign-in outlives a suspension of the engine.
	if waiter, ok := sink.(commands.OwnerWaiter); ok {
		opened = accountservice.WithOwnerWaiting(opened, func() func() {
			return waiter.WaitOnOwner(ctx, "Waiting for you to sign in in the browser")
		})
	}
	a, err := signIn(opened)
	if err != nil {
		return commands.Result{}, signInErr(err)
	}
	// A new account is synced from now on; one signed in again goes on where it stopped. Told
	// even when the sign-in was cancelled after the server answered: the account has changed.
	if err := d.Mail.AccountsChanged(accountservice.Answered(ctx)); err != nil {
		return commands.Result{}, err
	}
	return commands.Result{
		Payload: AddAnswer{Account: accountOf(a, Sync{})},
		Answer:  "Signed in to " + a.Email + ".",
	}, nil
}

// signInErr is a failed sign-in in our own words: never the browser's, the server's, a URL, a
// state or a code. Its payload's reason says why, for an app to tell the owner: declined (on the
// provider's page), needs_approval (the organisation must approve the app first), unreachable,
// no_address, already_added, other_account, not_offered, registration (the provider refused Outwright's own
// registration: a fault of ours, reported), server_error (the own server's sign-in
// answered with an HTTP error, or its registration with a malformed answer), not_granted (a password account's switch
// to OAuth kept nothing: the payload's not_granted names the sides) or failed.
func signInErr(err error) error {
	var ng *accountservice.NotGrantedError
	switch {
	case errors.As(err, &ng):
		payload, _ := json.Marshal(map[string]any{"reason": "not_granted", "not_granted": ng.Sides})
		return &commands.Failure{Code: protocol.CodeRefused, Payload: payload,
			Msg: "the sign-in did not give Outwright your " + strings.Join(ng.Sides, ", ") + "; the account still signs in with its password"}
	case errors.Is(err, accountservice.ErrServerUnreachable):
		return failWhy(protocol.CodeServerFailed, "unreachable", "a server of the account could not be reached; the account still signs in with its password")
	case errors.Is(err, accountservice.ErrChangedMeanwhile):
		return commands.Fail(CodeChangedMeanwhile, "the account's servers changed meanwhile; nothing was kept, so sign in again")
	case errors.Is(err, accountservice.ErrNoSuchAccount):
		return commands.Fail(protocol.CodeNotFound, "you have no such account")
	case errors.Is(err, accountservice.ErrProviderUnavailable):
		return failWhy(protocol.CodeResolveFailed, "not_offered", "the address does not sign in in the browser")
	case errors.Is(err, accountservice.ErrNoBrowser):
		return errors.New("Outwright can't open a browser here to sign in")
	case errors.Is(err, accountservice.ErrAlreadyAdded):
		return failWhy(protocol.CodeResolveFailed, "already_added", "the address is already an account that signs in with a password")
	case errors.Is(err, accountservice.ErrOtherAccount):
		return failWhy(protocol.CodeRefused, "other_account", "you signed in as another address than the account's; the account is left as it was")
	case errors.Is(err, accountservice.ErrNoAddress):
		return failWhy(protocol.CodeServerFailed, "no_address", "the sign-in did not say which address it was for")
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, accountservice.ErrRegistration):
		return failWhy(protocol.CodeServerFailed, "registration", "the sign-in was refused because of a fault in Outwright's registration with the provider; nothing was changed")
	case accountservice.NeedsApproval(err):
		return failWhy(protocol.CodeServerFailed, "needs_approval", "your organisation must approve Outwright before you can sign in")
	case accountservice.Unreachable(err):
		return failWhy(protocol.CodeServerFailed, "unreachable", "the sign-in page could not be reached")
	case errors.Is(err, accountservice.ErrServerSignIn):
		return failWhy(protocol.CodeServerFailed, "server_error", "the server's sign-in answered with an error; nothing was changed")
	}
	if text, declined := accountservice.SignInProblem(err); declined {
		return failWhy(protocol.CodeDeclined, "declined", text)
	} else if text != "" {
		return failWhy(protocol.CodeServerFailed, "failed", text)
	}
	return errors.New("the sign-in failed")
}

// failWhy is a Failure whose payload's reason says why.
func failWhy(code, reason, text string) error {
	payload, _ := json.Marshal(map[string]string{"reason": reason})
	return &commands.Failure{Code: code, Msg: text, Payload: payload}
}
