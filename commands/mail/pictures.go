// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"strings"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// PictureSendersAnswer is mail.picture_senders' answer: the senders whose pictures are downloaded
// without asking, addresses and domains, in order (the senders' text).
type PictureSendersAnswer struct {
	Senders []PictureSenderRow `json:"senders"`
}

// PictureSenderRow is one sender on the list: Sender the key it is kept and matched by (its
// domain in IDNA's ASCII form), what mail.forget_pictures takes; Shown what the owner reads, the
// domain in Unicode (model.PictureSenderShown), omitted when it is the key. Both the senders' text.
type PictureSenderRow struct {
	Sender string `json:"sender"`
	Shown  string `json:"shown,omitempty"`
}

// PictureSenderAnswer is mail.allow_pictures' and mail.forget_pictures' answer: the sender as the
// list keeps it.
type PictureSenderAnswer struct {
	Sender string `json:"sender"`
}

// Pictures is the commands of the senders whose pictures are downloaded without asking: the
// list, and putting a sender on it or taking one off. Changing it is the owner's alone, as asking
// for a message's pictures is.
func Pictures(d Deps) []commands.Spec {
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "mail.picture_senders", Title: "List senders whose pictures are downloaded", Group: group,
				Summary: "List the senders and domains whose pictures are always downloaded.",
				Class:   protocol.ClassRead, Read: true, Trusted: []string{},
			},
			Run: d.pictureSenders,
		},
		{
			Command: protocol.Command{
				Name: "mail.allow_pictures", Title: "Always download pictures from a sender", Group: group,
				Summary: "Always download the pictures of a sender's mail, or of a domain's, named by one of their messages or as text.",
				Class:   protocol.ClassChange, NotForAgents: true,
				Params: []protocol.Param{
					{Name: "message", Kind: protocol.KindID, Help: "One of the sender's messages, such as m123"},
					{Name: "sender", Kind: protocol.KindString, Help: "An address or a domain, such as bo@example.org or example.org"},
					{Name: "domain", Kind: protocol.KindBool, Help: "With message: the sender's whole domain"},
				},
				Trusted: []string{},
			},
			Run: d.allowPictures,
		},
		{
			Command: protocol.Command{
				Name: "mail.forget_pictures", Title: "Stop always downloading pictures from a sender", Group: group,
				Summary: "Take a sender or a domain off the list of those whose pictures are always downloaded.",
				Class:   protocol.ClassChange, NotForAgents: true,
				Params: []protocol.Param{{Name: "sender", Kind: protocol.KindString, Required: true,
					Help: "The address or domain, as the list shows it"}},
				Trusted: []string{},
			},
			Run: d.forgetPictures,
		},
	}
}

func (d Deps) pictureSenders(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
	list, err := d.Mail.PictureSenders(ctx)
	if err != nil {
		return commands.Result{}, failure(err)
	}
	rows := make([]PictureSenderRow, 0, len(list))
	for _, sender := range list {
		rows = append(rows, PictureSenderRow{Sender: sender, Shown: shownUnlessKey(sender)})
	}
	return commands.Result{Payload: PictureSendersAnswer{Senders: rows}, Answer: count(len(list), "sender")}, nil
}

func (d Deps) allowPictures(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	message, text := req.Params["message"], strings.TrimSpace(req.Params["sender"])
	domain := req.Params["domain"] == protocol.BoolYes
	if (message == "") == (text == "") {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "say whose pictures to download: one of their messages or their address, not both", Param: "message"}
	}
	if domain && message == "" {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "a domain is given as the sender itself, such as example.org", Param: "domain"}
	}
	if message != "" {
		id, err := messageID(message)
		if err != nil {
			return commands.Result{}, err
		}
		row, err := d.Mail.Message(ctx, id)
		if err != nil {
			return commands.Result{}, failure(err)
		}
		names := model.PictureSendersOf(row.From.Email)
		if len(names) != 2 {
			return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "the message names no sender")
		}
		text = names[0]
		if domain {
			text = names[1]
			if err := d.vouchedDomain(ctx, id, text); err != nil {
				return commands.Result{}, err
			}
		}
	}
	sender, ok := model.PictureSender(text)
	if !ok && model.IsSharedPictureDomain(text) {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "a mail provider many people share, or a public suffix such as co.uk, can't be allowed as a domain; allow the sender's address instead", Param: "sender"}
	}
	if !ok {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "that is no address or domain, such as bo@example.org or example.org", Param: "sender"}
	}
	if err := d.Mail.AllowPictures(ctx, sender); err != nil {
		if errors.Is(err, mailservice.ErrPictureSendersFull) {
			return commands.Result{}, commands.Fail(protocol.CodeTooLarge, "the list holds %d senders already; take some off first", mailservice.MaxPictureSenders)
		}
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: PictureSenderAnswer{Sender: sender}, Answer: "Pictures are downloaded from now on."}, nil
}

func (d Deps) forgetPictures(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	// Text the list would not keep now still goes: an entry a later rule refuses is taken off too.
	sender, ok := model.PictureSender(req.Params["sender"])
	if !ok {
		sender = strings.ToLower(strings.TrimSpace(req.Params["sender"]))
	}
	if sender == "" {
		return commands.Result{}, &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "say which sender to take off the list", Param: "sender"}
	}
	if !ok {
		if err := d.Mail.ForgetPictures(ctx, req.Params["sender"]); err != nil {
			return commands.Result{}, failure(err)
		}
		return commands.Result{Payload: PictureSenderAnswer{Sender: sender}, Answer: "Pictures are asked for again."}, nil
	}
	if err := d.Mail.ForgetPictures(ctx, sender); err != nil {
		return commands.Result{}, failure(err)
	}
	return commands.Result{Payload: PictureSenderAnswer{Sender: sender}, Answer: "Pictures are asked for again."}, nil
}

// shownUnlessKey is what is shown of a sender, "" when it is the key itself.
func shownUnlessKey(key string) string {
	if shown := model.PictureSenderShown(key); shown != key {
		return shown
	}
	return ""
}

// vouchedDomain is nil when a domain entry for the message's From domain would allow it
// (mailservice.VouchedDomain), so the owner never keeps one that does not work; otherwise the
// reason it would not.
func (d Deps) vouchedDomain(ctx context.Context, id model.MessageID, domain string) error {
	if model.IsSharedPictureDomain(domain) {
		return nil
	}
	_, err := d.Mail.VouchedDomain(ctx, id)
	refuse := func(msg string) error {
		return &commands.Failure{Code: protocol.CodeResolveFailed, Param: "domain", Msg: msg}
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, mailservice.ErrPicturesNeverThere):
		return refuse("pictures are never downloaded unasked for mail in Junk, Trash, Sent or Drafts")
	case errors.Is(err, mailservice.ErrBodyNotHeld):
		return refuse("the message is not here yet; open it first")
	case errors.Is(err, mailservice.ErrNotVouched):
		return refuse("your mail server does not vouch (by DMARC) that this message comes from its domain; allow the sender's address instead")
	}
	return failure(err)
}
