// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
)

func (h harness) keep(t *testing.T, email, signature string) model.Account {
	t.Helper()
	a := model.NewAccount(model.NewAccountID(), email, model.Endpoint{Host: "imap.example.org", Port: 993},
		model.Endpoint{Host: "smtp.example.org", Port: 465})
	a.Signature = signature
	if err := h.service.Store.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	return a
}

func (h harness) signatureOf(t *testing.T, id model.AccountID) string {
	t.Helper()
	a, err := h.service.Store.Account(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return a.Signature
}

// DefaultSignatureTests.anAccountWithoutASignatureGetsTheDefaultOnce: the first default the owner
// sets goes to the accounts without a signature, once; one the owner clears afterwards stays
// cleared, and one the owner wrote is never touched.
func TestAnAccountWithoutASignatureGetsTheDefaultOnce(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	bare, own := h.keep(t, "a@example.org", ""), h.keep(t, "b@example.org", "Anna")
	if err := h.service.SetDefaultSignature(ctx, "Pat at home"); err != nil {
		t.Fatal(err)
	}
	if got := h.signatureOf(t, bare.ID); got != "Pat at home" {
		t.Errorf("the bare account has %q", got)
	}
	if got := h.signatureOf(t, own.ID); got != "Anna" {
		t.Errorf("the owner's own signature became %q", got)
	}
	if err := h.service.SetSignature(ctx, bare.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := h.service.SetDefaultSignature(ctx, "Pat, from the Mac"); err != nil {
		t.Fatal(err)
	}
	if got := h.signatureOf(t, bare.ID); got != "" {
		t.Errorf("a cleared signature was filled again: %q", got)
	}
}

// DefaultSignatureTests.theOldDefaultIsReplacedButAnOwnSignatureIsNot: the accounts still carrying
// the earlier default, in any white space, get the new one; one the owner wrote stays.
func TestTheOldDefaultIsReplacedButAnOwnSignatureIsNot(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	if err := h.service.SetDefaultSignature(ctx, "Pat at home"); err != nil {
		t.Fatal(err)
	}
	old := h.keep(t, "a@example.org", "Pat at home\n")
	own := h.keep(t, "b@example.org", "Pat at home, really")
	if err := h.service.SetDefaultSignature(ctx, "Pat, from the Mac"); err != nil {
		t.Fatal(err)
	}
	if got := h.signatureOf(t, old.ID); got != "Pat, from the Mac" {
		t.Errorf("the earlier default stayed: %q", got)
	}
	if got := h.signatureOf(t, own.ID); got != own.Signature {
		t.Errorf("the owner's own became %q", got)
	}
	if got, err := h.service.DefaultSignature(ctx); err != nil || got != "Pat, from the Mac" {
		t.Errorf("the default reads %q %v", got, err)
	}
}

// An account added here gets the daemon's default signature.
func TestAnAddedAccountGetsTheDefaultSignature(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	if err := h.service.SetDefaultSignature(ctx, "Pat at home"); err != nil {
		t.Fatal(err)
	}
	a, err := h.service.Add(ctx, h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	if got := h.signatureOf(t, a.ID); got != "Pat at home" {
		t.Errorf("the added account has %q", got)
	}
}

func (h harness) stored(t *testing.T, id model.AccountID) model.Account {
	t.Helper()
	a, err := h.service.Store.Account(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// An account carrying the default is marked so, an empty default too: it follows every new default
// and stays marked, an account added here is marked, and a signature the owner writes clears it.
func TestTheDefaultMarkFollowsTheDefaultUntilTheOwnerWrites(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	added, err := h.service.Add(ctx, h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	if !h.stored(t, added.ID).SignatureIsDefault {
		t.Error("an added account is not marked as carrying the default")
	}
	brought := model.NewAccount(model.NewAccountID(), "c@example.org", model.Endpoint{Host: "imap.example.org", Port: 993},
		model.Endpoint{Host: "smtp.example.org", Port: 465})
	brought.SignatureIsDefault = true
	if err := h.service.Store.SaveAccount(ctx, brought); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"Pat at home", "Pat, from the Mac"} {
		if err := h.service.SetDefaultSignature(ctx, text); err != nil {
			t.Fatal(err)
		}
		if a := h.stored(t, brought.ID); a.Signature != text || !a.SignatureIsDefault {
			t.Errorf("after %q: %q, marked %v", text, a.Signature, a.SignatureIsDefault)
		}
	}
	if err := h.service.SetSignature(ctx, brought.ID, "Pat at home"); err != nil {
		t.Fatal(err)
	}
	if h.stored(t, brought.ID).SignatureIsDefault {
		t.Error("a signature the owner wrote is still marked as the default")
	}
}

// An account the first default filled had no signature before: clearing the default gives it none
// again, not the daemon's own wording, which an account carrying the default from its start gets.
func TestClearingTheDefaultLeavesAFilledAccountWithout(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	bare := h.keep(t, "a@example.org", "")
	carrying := h.keep(t, "b@example.org", "")
	carrying.SignatureIsDefault = true
	if err := h.service.Store.SaveAccount(ctx, carrying); err != nil {
		t.Fatal(err)
	}
	if err := h.service.SetDefaultSignature(ctx, "Pat at home"); err != nil {
		t.Fatal(err)
	}
	if err := h.service.SetDefaultSignature(ctx, ""); err != nil {
		t.Fatal(err)
	}
	a, err := h.service.Store.Account(ctx, bare.ID)
	if err != nil {
		t.Fatal(err)
	}
	if a.Signature != "" || a.SignatureIsDefault {
		t.Errorf("the filled account: %q, default %v", a.Signature, a.SignatureIsDefault)
	}
	b, err := h.service.Store.Account(ctx, carrying.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b.Signature != "" || !b.SignatureIsDefault {
		t.Errorf("the account carrying the default: %q, default %v", b.Signature, b.SignatureIsDefault)
	}
}
