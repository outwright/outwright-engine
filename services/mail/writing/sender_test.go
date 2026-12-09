// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// withAlias gives the box's account at i the extra addresses list.
func (b *box) withAlias(i int, list ...model.SenderAddress) model.Account {
	b.accounts[i].Addresses = list
	return b.accounts[i]
}

func TestReplyFromAddressItCameTo(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	anna := b.withAlias(0, model.SenderAddress{Email: "info@example.org", Name: "Info"}, model.SenderAddress{Email: "sales@example.org"})
	toAlias := b.add(anna, mailWith(t, "bo@example.org", []string{"carl@example.org", "INFO@example.org"}, nil, nil), true)
	d := compose(t, b, Request{Kind: KindReply, From: toAlias})
	if d.From != (model.Address{Name: "Info", Email: "info@example.org"}) {
		t.Fatalf("from %+v", d.From)
	}
	if m := parsed(t, d); len(m.From) != 1 || m.From[0].Email != "info@example.org" || m.From[0].Name != "Info" {
		t.Fatalf("header from %+v", m.From)
	}
	ccAlias := b.add(anna, mailWith(t, "bo@example.org", []string{"list@example.org"}, []string{"sales@example.org"}, nil), true)
	if d := compose(t, b, Request{Kind: KindForward, From: ccAlias}); d.From.Email != "sales@example.org" {
		t.Fatalf("forward from %+v", d.From)
	}
	toMain := b.add(anna, mailWith(t, "bo@example.org", []string{anna.Email}, nil, nil), true)
	if d := compose(t, b, Request{Kind: KindReply, From: toMain}); d.From.Email != anna.Email {
		t.Fatalf("from %+v", d.From)
	}
	if d := compose(t, b, Request{Kind: KindNew}); d.From.Email != anna.Email {
		t.Fatalf("a new message from %+v", d.From)
	}
	if d := compose(t, b, Request{Kind: KindReply, From: toMain, Sender: "Sales@example.org"}); d.From.Email != "sales@example.org" {
		t.Fatalf("the sender asked for: %+v", d.From)
	}
}

func TestAnAliasWithoutANameSendsUnderTheAccounts(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	b.accounts[0].DisplayName = "Anna"
	b.withAlias(0, model.SenderAddress{Email: "info@example.org"})
	if d := compose(t, b, Request{Kind: KindNew, Sender: "info@example.org"}); d.From != (model.Address{Name: "Anna", Email: "info@example.org"}) {
		t.Fatalf("from %+v", d.From)
	}
}

func TestReplyAllLeavesOutEveryExtraAddress(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	anna := b.withAlias(0, model.SenderAddress{Email: "info@example.org"}, model.SenderAddress{Email: "sales@example.org"})
	id := b.add(anna, mailWith(t, "bo@example.org", []string{"info@example.org", "carl@example.org"}, []string{"SALES@example.org"}, nil), true)
	d := compose(t, b, Request{Kind: KindReplyAll, From: id})
	if !slices.Equal(modelEmails(d.To), []string{"bo@example.org", "carl@example.org"}) || len(d.Cc) != 0 {
		t.Fatalf("to %v cc %v", modelEmails(d.To), modelEmails(d.Cc))
	}
}

func TestReplyToOwnExtraSent(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	anna := b.withAlias(0, model.SenderAddress{Email: "info@example.org"})
	sent := b.add(anna, mailWith(t, "info@example.org", []string{"carl@example.org"}, nil, nil), true)
	d := compose(t, b, Request{Kind: KindReply, From: sent})
	if !slices.Equal(modelEmails(d.To), []string{"carl@example.org"}) || d.From.Email != "info@example.org" {
		t.Fatalf("to %v from %+v", modelEmails(d.To), d.From)
	}
}

func TestSenderSignature(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "-- Anna")
	b.withAlias(0, model.SenderAddress{Email: "info@example.org"}, model.SenderAddress{Email: "sales@example.org", Signature: "-- Sales", OwnSignature: true})
	if d := compose(t, b, Request{Kind: KindNew, Sender: "info@example.org"}); d.Start.Signature != "-- Anna" {
		t.Fatalf("an alias without its own: %q", d.Start.Signature)
	}
	if d := compose(t, b, Request{Kind: KindNew, Sender: "sales@example.org"}); d.Start.Signature != "-- Sales" || !strings.Contains(parsed(t, d).TextBody, "-- Sales") {
		t.Fatalf("an alias with its own: %q", d.Start.Signature)
	}
}

func TestDraftKeepsFrom(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	anna := b.withAlias(0, model.SenderAddress{Email: "info@example.org"})
	kept := b.add(anna, []byte("From: info@example.org\r\nTo: bo@example.org\r\nSubject: Utkast\r\nMessage-ID: <d1@example.org>\r\n"+
		"MIME-Version: 1.0\r\nContent-Type: text/plain\r\n\r\nHej\r\n"), true)
	if d := compose(t, b, Request{Kind: KindDraft, From: kept}); d.From.Email != "info@example.org" {
		t.Fatalf("from %+v", d.From)
	}
	gone := b.add(anna, []byte("From: old@example.org\r\nTo: bo@example.org\r\nSubject: Utkast\r\nMessage-ID: <d2@example.org>\r\n"+
		"MIME-Version: 1.0\r\nContent-Type: text/plain\r\n\r\nHej\r\n"), true)
	d := compose(t, b, Request{Kind: KindDraft, From: gone})
	if d.From.Email != anna.Email {
		t.Fatalf("a draft from an address no longer the account's: %+v", d.From)
	}
	// The owner is told which address it was kept from, so the change is never silent.
	if d.Start.FromGone != "old@example.org" {
		t.Fatalf("the address gone: %q", d.Start.FromGone)
	}
	if d := compose(t, b, Request{Kind: KindDraft, From: kept}); d.Start.FromGone != "" {
		t.Fatalf("a draft from one of the account's addresses: %q", d.Start.FromGone)
	}
}

// A reply goes from the extra address the original came to even when the account's own address
// came before it: the extra one is why the mail reached the owner as that address.
func TestReplyPrefersTheExtraAddress(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	anna := b.withAlias(0, model.SenderAddress{Email: "info@example.org"})
	both := b.add(anna, mailWith(t, "bo@example.org", []string{"anna@example.org"}, []string{"info@example.org"}, nil), true)
	if d := compose(t, b, Request{Kind: KindReply, From: both}); d.From.Email != "info@example.org" {
		t.Fatalf("from %+v", d.From)
	}
}

func TestUnknownSender(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	if _, err := Compose(context.Background(), b.deps(), Request{Kind: KindNew, Sender: "other@example.org"}); !errors.Is(err, ErrNoSuchSender) {
		t.Fatalf("got %v", err)
	}
}

func TestMessageIDFollowsTheSender(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	b.withAlias(0, model.SenderAddress{Email: "info@other.example"})
	if d := compose(t, b, Request{Kind: KindNew, Sender: "info@other.example"}); !strings.HasSuffix(d.MessageID, "@other.example") {
		t.Fatalf("message id %q", d.MessageID)
	}
}
