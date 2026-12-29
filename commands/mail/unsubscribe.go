// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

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
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// unsubscribeOf is what reading an opened message in a folder of kind offers for leaving its list;
// nil for nothing.
func (d Deps) unsubscribeOf(ctx context.Context, o mailservice.Opened, kind model.FolderKind) (*Unsubscribe, error) {
	offer, err := d.Mail.UnsubscribeOffer(ctx, o, kind)
	if err != nil || offer.Kind == model.UnsubscribeNone {
		return nil, err
	}
	return &Unsubscribe{Kind: string(offer.Kind), List: offer.List, Key: offer.Key, Link: offer.Link, Done: offer.Done}, nil
}

// UnsubscribeReport is what mail.unsubscribe's question tells a client beside its words: the
// list, the way, and for the mail kind who it goes to and from.
type UnsubscribeReport struct {
	List string `json:"list"`
	Kind string `json:"kind"`
	To   string `json:"to,omitempty"`
	From string `json:"from,omitempty"`
}

// unsubscribeSpec is mail.unsubscribe: leave a message's list, the owner asked first.
func unsubscribeSpec(d Deps) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{
			Name: "mail.unsubscribe", CLIPath: "mail unsubscribe", Title: "Unsubscribe from a list", Group: group,
			Summary: "Leave the mailing list a message came from, the way the message offers: on the list's server, or by a message to the list.",
			Class:   protocol.ClassSend,
			Params: []protocol.Param{{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1,
				Help: "The message from the list, such as m123"}},
		},
		Run:      d.unsubscribe,
		Confirm:  d.confirmUnsubscribe,
		Accounts: d.unsubscribeAccounts,
	}
}

func (d Deps) unsubscribe(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	id, err := messageID(req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	offer, err := d.Mail.Unsubscribe(ctx, id)
	if err != nil {
		return commands.Result{}, unsubscribeFailure(err)
	}
	answer := Unsubscribe{Kind: string(offer.Kind), List: offer.List, Key: offer.Key, Done: offer.Done}
	// The list's name is the sender's text: it goes in the payload, which an agent reads framed.
	return commands.Result{Payload: answer, Answer: "Unsubscribed."}, nil
}

// unsubscribeFailure is a refused or failed unsubscribe as a client reads it.
func unsubscribeFailure(err error) error {
	switch {
	case errors.Is(err, mailservice.ErrNoUnsubscribe):
		return commands.Fail(protocol.CodeResolveFailed, "this message offers no way to unsubscribe, or you unsubscribed from its list already")
	case errors.Is(err, mailservice.ErrUnsubscribeIsLink):
		return commands.Fail(protocol.CodeResolveFailed, "this list is left on its own page; open it from the message")
	case errors.Is(err, mailservice.ErrUnsubscribeRefusedHost):
		return commands.Fail(protocol.CodeRefused, "the list's address is on this computer or a private network, so Outwright does not go there")
	case errors.Is(err, mailservice.ErrUnsubscribeFailed):
		return commands.Fail(protocol.CodeServerFailed, "%s", strings.TrimPrefix(err.Error(), "oneclick: failed: "))
	}
	return failure(err)
}

// confirmUnsubscribe is the question leaving a list asks the owner: the list, and the way.
func (d Deps) confirmUnsubscribe(req commands.Request) protocol.Ask {
	id, err := messageID(req.Params["id"])
	if err != nil {
		return protocol.Ask{Text: "Unsubscribe from this list?"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
	defer cancel()
	ask, err := d.Mail.AskUnsubscribe(ctx, id)
	if err != nil {
		return protocol.Ask{Text: "Unsubscribe from this list?"}
	}
	report, _ := json.Marshal(UnsubscribeReport{List: ask.Offer.List, Kind: string(ask.Offer.Kind), To: ask.To, From: ask.From})
	text := fmt.Sprintf("Unsubscribe from %s? Outwright tells the list's server you want no more mail.", strconv.Quote(ask.Offer.List))
	if ask.Offer.Kind == model.UnsubscribeMail {
		text = fmt.Sprintf("Unsubscribe from %s? Outwright sends an unsubscribe message to %s from %s.",
			strconv.Quote(ask.Offer.List), ask.To, ask.From)
	}
	return protocol.Ask{Text: text, Report: report}
}

// unsubscribeAccounts is the account of the message whose list is left.
func (d Deps) unsubscribeAccounts(ctx context.Context, req commands.Request) ([]model.AccountID, error) {
	id, err := messageID(req.Params["id"])
	if err != nil {
		return nil, err
	}
	row, err := d.Mail.Message(ctx, id)
	if err != nil {
		return nil, err
	}
	return []model.AccountID{row.Account}, nil
}
