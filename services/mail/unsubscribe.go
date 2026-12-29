// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"strings"

	"github.com/outwright/outwright-engine/adapters/oneclick"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail/writing"
)

// UnsubscribeOffer is what reading a message offers for leaving its list.
type UnsubscribeOffer struct {
	Kind model.UnsubscribeKind
	// List is the list as shown (model.Unsubscribe's ListName); Key the list's key (its List).
	List, Key string
	// Link is the page to open, for the link kind alone: the other kinds are the engine's to do.
	Link string
	// Done: the owner unsubscribed from this list on this account already.
	Done bool
}

// unsubscribeFor is the way a message offers to leave its list, by its header fields: one-click
// only where the account's own server vouches (as vouchedBy), so never over Graph.
func unsubscribeFor(fields []model.HeaderField, from model.Address, account model.Account) model.Unsubscribe {
	var trusted func(string) bool
	if account.MailVia == model.MailViaIMAP || account.MailVia == model.MailViaJMAP {
		trusted = model.OwnAuthServ(account.IMAP.Host)
	}
	return model.UnsubscribeOf(fields, from, trusted)
}

// UnsubscribeOffer is what an opened message offers for leaving its list: nothing in Junk (leaving
// confirms the address to a spammer), Sent or Drafts (the owner's own mail), else its way and
// whether the owner left the list already.
func (c *Coordinator) UnsubscribeOffer(ctx context.Context, o Opened, kind model.FolderKind) (UnsubscribeOffer, error) {
	if !o.Unsubscribe.Offered() || kind == model.FolderJunk || kind == model.FolderSent || kind == model.FolderDrafts {
		return UnsubscribeOffer{}, nil
	}
	done, err := c.cfg.Store.Unsubscribed(ctx, string(o.Row.Account), o.Unsubscribe.List)
	if err != nil {
		return UnsubscribeOffer{}, storeErr(err)
	}
	return offerOf(o.Unsubscribe, done), nil
}

// offerOf is what reading offers for u, done or not.
func offerOf(u model.Unsubscribe, done bool) UnsubscribeOffer {
	offer := UnsubscribeOffer{Kind: u.Kind, List: u.ListName, Key: u.List, Done: done}
	if u.Kind == model.UnsubscribeLink {
		offer.Link = u.URI
	}
	return offer
}

// The refusals of Unsubscribe.
var (
	// ErrNoUnsubscribe: the message offers no way to leave its list here, or the owner left it.
	ErrNoUnsubscribe = errors.New("mail: the message offers no way to leave its list")
	// ErrUnsubscribeIsLink: the list is left on its page, which the owner opens.
	ErrUnsubscribeIsLink = errors.New("mail: this list is left on its own page")
	// ErrUnsubscribeRefusedHost: the list's address is on this computer or a private network.
	ErrUnsubscribeRefusedHost = oneclick.ErrRefusedHost
	// ErrUnsubscribeFailed: the list's server could not be reached or did not take it; its words
	// name no address.
	ErrUnsubscribeFailed = oneclick.ErrFailed
)

// Unsubscribe leaves the list of message id the way it offers: a one-click POST, or a mail from
// the address the message came to, sent through the outbox; then the list is kept as left, for
// the account. The offer after.
func (c *Coordinator) Unsubscribe(ctx context.Context, id model.MessageID) (UnsubscribeOffer, error) {
	c.unsubscribing.Lock()
	defer c.unsubscribing.Unlock()
	o, err := c.Open(ctx, id)
	if err != nil {
		return UnsubscribeOffer{}, err
	}
	folder, err := c.Folder(ctx, o.Row.Folder)
	if err != nil {
		return UnsubscribeOffer{}, err
	}
	offer, err := c.UnsubscribeOffer(ctx, o, folder.Kind)
	switch {
	case err != nil:
		return UnsubscribeOffer{}, err
	case offer.Kind == model.UnsubscribeNone || offer.Done:
		return UnsubscribeOffer{}, ErrNoUnsubscribe
	case offer.Kind == model.UnsubscribeLink:
		return UnsubscribeOffer{}, ErrUnsubscribeIsLink
	case offer.Kind == model.UnsubscribeOneClick:
		client := c.cfg.OneClick
		if client == nil {
			client = oneclick.Client()
		}
		err = oneclick.Post(ctx, client, o.Unsubscribe.URI)
	default:
		err = c.sendUnsubscribe(ctx, o)
	}
	if err != nil {
		return UnsubscribeOffer{}, err
	}
	if err := c.cfg.Store.MarkUnsubscribed(ctx, string(o.Row.Account), o.Unsubscribe.List, c.cfg.Now()); err != nil {
		return UnsubscribeOffer{}, storeErr(err)
	}
	offer.Done = true
	return offer, nil
}

// sendUnsubscribe sends the mail kind's message through the outbox: from the account's address
// the list mail came to (else its own), to the list's address alone, as the URI wrote it, with no
// signature, quote or protection.
func (c *Coordinator) sendUnsubscribe(ctx context.Context, o Opened) error {
	account, err := c.cfg.Store.Account(ctx, o.Row.Account)
	if err != nil {
		return accountErr(err)
	}
	subject := o.Unsubscribe.MailSubject
	if subject == "" {
		subject = "unsubscribe"
	}
	d, err := c.Compose(ctx, writing.Request{Kind: writing.KindNew, Account: o.Row.Account, Sender: UnsubscribeSender(o.Row, account),
		To: []string{o.Unsubscribe.MailTo}, Subject: subject, Text: o.Unsubscribe.MailBody, Whole: true,
		Protect: writing.ProtectNone}, 0)
	if err != nil {
		return err
	}
	_, err = c.KeepDraft(ctx, d, true)
	return err
}

// UnsubscribeSender is the address the mail kind's message goes from: the account's own address
// the list mail was sent to; "" (the account's own) when none of its To and Cc is.
func UnsubscribeSender(row model.MessageRow, account model.Account) string {
	own := account.OwnEmails()
	for _, a := range append(append([]model.Address{}, row.To...), row.Cc...) {
		for _, e := range own {
			if strings.EqualFold(a.Email, e) {
				return e
			}
		}
	}
	return ""
}

// UnsubscribeAsk is what the owner is asked before leaving: the offer, and for the mail kind the
// list's address and the address it goes from.
type UnsubscribeAsk struct {
	Offer    UnsubscribeOffer
	To, From string
}

// AskUnsubscribe is what leaving the list of message id would do, as the owner is asked it.
func (c *Coordinator) AskUnsubscribe(ctx context.Context, id model.MessageID) (UnsubscribeAsk, error) {
	o, err := c.Open(ctx, id)
	if err != nil {
		return UnsubscribeAsk{}, err
	}
	folder, err := c.Folder(ctx, o.Row.Folder)
	if err != nil {
		return UnsubscribeAsk{}, err
	}
	offer, err := c.UnsubscribeOffer(ctx, o, folder.Kind)
	if err != nil || offer.Kind != model.UnsubscribeMail {
		return UnsubscribeAsk{Offer: offer}, err
	}
	account, err := c.cfg.Store.Account(ctx, o.Row.Account)
	if err != nil {
		return UnsubscribeAsk{}, accountErr(err)
	}
	from := UnsubscribeSender(o.Row, account)
	if from == "" {
		from = account.Email
	}
	return UnsubscribeAsk{Offer: offer, To: o.Unsubscribe.MailTo, From: from}, nil
}
