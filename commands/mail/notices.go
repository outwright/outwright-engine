// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// Notices is where the new Inbox mail of the accounts with notifications on is claimed, each
// message once (the store's marks).
type Notices interface {
	ClaimNewInbox(ctx context.Context, account model.AccountID, kind string, now time.Time) ([]model.MessageRow, error)
	MarkedAccounts(ctx context.Context, kind string) ([]model.AccountID, error)
}

// Notice is one new message a notification is made for.
type Notice struct {
	Account   string  `json:"account"`
	Message   string  `json:"message"`
	From      Address `json:"from"`
	Subject   string  `json:"subject"`
	Protected bool    `json:"protected"`
	Focused   bool    `json:"focused"`
}

// NoticesAnswer is mail.new_notices' payload, oldest first.
type NoticesAnswer struct {
	Notices []Notice `json:"notices"`
}

// noticeKinds are the marks mail.new_notices claims from.
var noticeKinds = []string{"notices", "pushes"}

// Notifications is the command an app asks for the new mail to notify about.
func Notifications(d Deps) []commands.Spec {
	return []commands.Spec{{
		Command: protocol.Command{
			Name: "mail.new_notices", Title: "New mail to notify about", Group: group,
			Summary: "The new Inbox mail of the accounts with notifications on, each message answered once.",
			Class:   protocol.ClassChange, NotForAgents: true,
			Params: []protocol.Param{{Name: "account", Kind: protocol.KindID},
				{Name: "kind", Kind: protocol.KindString, Choices: noticeKinds, Default: "notices"}},
		},
		Run: d.newNotices,
	}}
}

func (d Deps) newNotices(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if d.Notices == nil {
		return commands.Result{Payload: NoticesAnswer{Notices: []Notice{}}, Answer: "No new mail."}, nil
	}
	kind := req.Params["kind"]
	if kind == "" {
		kind = "notices"
	}
	accounts := []model.AccountID{model.AccountID(req.Params["account"])}
	if req.Params["account"] == "" {
		var err error
		if accounts, err = d.Notices.MarkedAccounts(ctx, kind); err != nil {
			return commands.Result{}, err
		}
	}
	out := NoticesAnswer{Notices: []Notice{}}
	now := time.Now()
	for _, a := range accounts {
		rows, err := d.Notices.ClaimNewInbox(ctx, a, kind, now)
		if err != nil {
			return commands.Result{}, err
		}
		out.Notices = append(out.Notices, NoticesOf(rows)...)
	}
	return commands.Result{Payload: out, Answer: count(len(out.Notices), "new message")}, nil
}

// NoticesOf is the notices of new messages: a protected message's subject only once decrypted.
func NoticesOf(rows []model.MessageRow) []Notice {
	out := make([]Notice, 0, len(rows))
	for _, r := range rows {
		n := Notice{Account: string(r.Account), Message: r.ID.Wire(), From: address(r.From),
			Protected: r.IsProtected, Focused: r.InboxClass != model.InboxOther}
		if !r.IsProtected || r.IsDecrypted {
			n.Subject = r.Subject
		}
		out = append(out, n)
	}
	return out
}
