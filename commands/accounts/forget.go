// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// SecretsRemover is a secret store that removes every secret it keeps
// (platform.SecretsForgetter).
type SecretsRemover interface {
	RemoveAll() error
}

// Forget is accounts.forget (at the command line daemon forget): every secret the daemon keeps
// removed, for an owner removing Outwright with its data. The owner is always asked (an accounts
// command); whoever calls it stops the daemon next.
func Forget(d Deps) []commands.Spec {
	return []commands.Spec{{
		Command: protocol.Command{
			Name: "accounts.forget", CLIPath: "daemon forget", Title: "Remove the passwords", Group: "Daemon",
			Summary: "Remove every password and key Outwright keeps on this computer, as when removing Outwright with its data. Every account will need signing in again.",
			Class:   protocol.ClassAccounts, Destructive: true,
		},
		Run: d.forget,
		Confirm: func(commands.Request) protocol.Ask {
			return protocol.Ask{Text: "Remove every password and key Outwright keeps on this computer? Your accounts will need signing in again."}
		},
	}}
}

func (d Deps) forget(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
	if d.Forget == nil {
		return commands.Result{}, commands.Fail(protocol.CodeRefused, "this Outwright cannot remove its passwords")
	}
	if err := d.Forget.RemoveAll(); err != nil {
		return commands.Result{}, err
	}
	if d.Mail != nil {
		if err := d.Mail.AccountsChanged(ctx); err != nil {
			return commands.Result{}, err
		}
	}
	return commands.Result{Answer: "Removed the passwords and keys."}, nil
}
