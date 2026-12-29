// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// CodeUnsentWork is accounts.set_off refused: the account has changes not on its server yet.
const CodeUnsentWork = "unsent_work"

// setOff turns the account off on this device, or on again (accounts.set_off).
func (d Deps) setOff(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	a, err := d.account(ctx, req.Params["account"])
	if err != nil {
		return commands.Result{}, err
	}
	off := req.Params["off"] == protocol.BoolYes
	if err := d.Mail.SetAccountOff(ctx, a.ID, off); errors.Is(err, mailservice.ErrUnsentWork) {
		return commands.Result{}, commands.Fail(CodeUnsentWork,
			"This account has changes that haven't reached the server yet. Turn it off once they're sent.")
	} else if err != nil {
		return commands.Result{}, err
	}
	// The switch is kept: push following it is the engine's own work, and its failure is logged.
	var log []any
	if d.Push != nil {
		var perr error
		if off {
			perr = d.Push.Disable(ctx, a.ID)
		} else if on, err := d.Mail.Notifies(ctx, a.ID); err == nil && on {
			perr = d.Push.Enable(ctx, a)
		}
		if perr != nil {
			log = append(log, "push", perr.Error())
		}
	}
	text := "Turned " + a.Email + " off on this device."
	if !off {
		text = "Turned " + a.Email + " on again on this device."
	}
	return commands.Result{Payload: DetailsAnswer{Account: d.details(ctx, a)}, Answer: text, Log: log}, nil
}
