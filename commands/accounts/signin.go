// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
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
				Summary: "Sign in to an account in the browser. A new account, such as Outlook.com, or one that asks you to sign in again.",
				Class:   protocol.ClassAccounts,
				Params: []protocol.Param{
					{Name: "email", Kind: protocol.KindString, Required: true, Positional: 1,
						Help: "The account's address, such as me@outlook.com"},
					{Name: "provider", Kind: protocol.KindString, CLIHidden: true},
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

// confirmSignIn is what the owner is asked before an account is signed in to.
func confirmSignIn(req commands.Request) protocol.Ask {
	email := strings.TrimSpace(req.Params["email"])
	report := map[string]string{"email": email}
	if p := req.Params["provider"]; p != "" {
		report["provider"] = p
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
	if !d.oauthProvider(provider) {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed,
			Msg: "this address does not sign in in the browser; add it with its password", Use: "accounts.add"}
	}
	return d.signInTo(ctx, sink, provider, email)
}

// signInTo signs the address in with the provider, in the browser, and syncs the account kept.
func (d Deps) signInTo(ctx context.Context, sink commands.Sink, provider model.ProviderID, email string) (commands.Result, error) {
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
	a, err := d.Accounts.SignIn(opened, provider, email)
	if err != nil {
		return commands.Result{}, signInErr(err)
	}
	// A new account is synced from now on; one signed in again goes on where it stopped.
	if err := d.Mail.AccountsChanged(ctx); err != nil {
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
// no_address, already_added, other_account, not_offered or failed.
func signInErr(err error) error {
	switch {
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
	case accountservice.NeedsApproval(err):
		return failWhy(protocol.CodeServerFailed, "needs_approval", "your organisation must approve Outwright before you can sign in")
	case accountservice.Unreachable(err):
		return failWhy(protocol.CodeServerFailed, "unreachable", "the sign-in page could not be reached")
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
