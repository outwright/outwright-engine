// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// signInOffer is accounts.signin_offer.dismiss (accounts, the owner's alone), kept for older clients
// (within a protocol major a daemon only gains commands): the engine no longer offers a switch to
// the server's sign-in, so it answers the account and changes nothing.
func signInOffer(d Deps) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{
			Name: "accounts.signin_offer.dismiss", Title: "Dismiss the offer to sign in in the browser (kept for older apps)", Group: group,
			Summary: "Kept for older apps: the offer to sign in in the browser instead of with a password is no longer made, so this changes nothing.",
			Class:   protocol.ClassAccounts, NotForAgents: true,
			Params: []protocol.Param{{Name: "account", Kind: protocol.KindID, Required: true, Positional: 1, Of: protocol.OfAccount,
				Help: "The account: its address or name, such as me@example.org"}},
			Trusted: accountTrusted,
		},
		Run: d.dismissSignInOffer,
	}
}

func (d Deps) dismissSignInOffer(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	a, err := d.account(ctx, req.Params["account"])
	if err != nil {
		return commands.Result{}, err
	}
	return commands.Result{Payload: AddAnswer{Account: accountOf(a, Sync{})}, Answer: "Nothing changed: the offer is no longer made."}, nil
}
