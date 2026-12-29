// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// A block's outcome codes.
const (
	// CodeNoSender: the message names no sender that can be blocked (none, or one that is not a
	// single plain address).
	CodeNoSender = "no_sender"
	// CodeBlockListFull: the account blocks as many senders as it can keep already.
	CodeBlockListFull = "block_list_full"
)

// BlockedAnswer is mail.blocked's answer: every account's blocked senders.
type BlockedAnswer struct {
	Senders []BlockedSenderRow `json:"senders"`
}

// BlockedSenderRow is one blocked sender: the account's id, the address (the sender's text,
// lowercased) and when it was blocked.
type BlockedSenderRow struct {
	Account   string    `json:"account"`
	Address   string    `json:"address"`
	BlockedAt time.Time `json:"blockedAt"`
}

// Blocks is the commands of the blocked senders: blocking the sender of messages, whose mail
// then goes to Junk, the list, and taking a sender off it.
func Blocks(d Deps) []commands.Spec {
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "mail.block", CLIPath: "mail block", Title: "Block senders", Group: group,
				Summary: "Block the sender of each message: the message goes to Junk, and so does their mail from now on.",
				Class:   protocol.ClassChange,
				Params:  []protocol.Param{idsParam()},
				Trusted: outcomeTrusted,
			},
			Run:      d.block,
			Accounts: d.idAccounts,
		},
		{
			Command: protocol.Command{
				Name: "mail.unblock", CLIPath: "mail unblock", Title: "Unblock a sender", Group: group,
				Summary: "Take a sender off an account's blocked senders: their mail comes to the Inbox again.",
				Class:   protocol.ClassChange, NotForAgents: true,
				Params: []protocol.Param{
					{Name: "account", Kind: protocol.KindID, Required: true, Of: protocol.OfAccount,
						Help: "The account the sender is blocked on: you@example.org"},
					{Name: "address", Kind: protocol.KindString, Required: true, Positional: 1,
						Help: "The sender's address, as the list shows it"},
				},
				Trusted: []string{},
			},
			Run: d.unblock,
		},
		{
			Command: protocol.Command{
				Name: "mail.blocked", CLIPath: "mail blocked", Title: "List blocked senders", Group: group,
				Summary: "List every account's blocked senders, whose mail goes to Junk.",
				Class:   protocol.ClassRead, Read: true, Trusted: []string{},
			},
			Run: d.blocked,
		},
	}
}

func (d Deps) block(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	blocks := d.Mail.Blocks()
	return d.eachOutcome(ctx, req, "Blocked", CodeNoFolder, func(id model.MessageID) ([]model.Action, string) {
		move := []model.Action{model.MoveReported(id, model.FolderJunk, model.ReportJunk)}
		row, err := d.Mail.Message(ctx, id)
		if err != nil {
			// The queue answers for a message that is not there.
			return move, ""
		}
		address, ok := model.BlockAddress(row.From.Email)
		if !ok {
			return nil, CodeNoSender
		}
		if err := blocks.Block(ctx, string(row.Account), address); err != nil {
			if errors.Is(err, mailservice.ErrBlockedSendersFull) {
				return nil, CodeBlockListFull
			}
			return nil, changeCode(err, CodeNoFolder)
		}
		return move, ""
	})
}

func (d Deps) unblock(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	address, ok := model.BlockAddress(req.Params["address"])
	if !ok {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed,
			Msg: "that is not an address a sender can be blocked by", Param: "address"}
	}
	if err := d.Mail.Blocks().Unblock(ctx, req.Params["account"], address); err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: struct{}{}, Answer: "Unblocked."}, nil
}

func (d Deps) blocked(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
	list, err := d.Mail.Blocks().List(ctx)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	rows := make([]BlockedSenderRow, 0, len(list))
	for _, b := range list {
		rows = append(rows, BlockedSenderRow{Account: b.Account, Address: b.Address, BlockedAt: b.BlockedAt.UTC()})
	}
	return commands.Result{Payload: BlockedAnswer{Senders: rows}, Answer: count(len(list), "blocked sender")}, nil
}
