// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// added is the harness's account, kept with its password.
func (h harness) added(t *testing.T) model.Account {
	t.Helper()
	a, err := h.service.Add(context.Background(), h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (h harness) addresses(t *testing.T, id model.AccountID) []model.SenderAddress {
	t.Helper()
	a, err := h.service.Store.Account(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return a.Addresses
}

func TestAddAddressAcceptedByTheServer(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	if err := h.service.AddAddress(context.Background(), a.ID, model.SenderAddress{Email: "info@example.org", Name: "Info"}, false); err != nil {
		t.Fatal(err)
	}
	got := h.addresses(t, a.ID)
	if len(got) != 1 || got[0].Email != "info@example.org" || got[0].Name != "Info" || got[0].OwnSignature {
		t.Fatalf("got %+v", got)
	}
	if len(h.smtp.Received()) != 0 {
		t.Fatal("the check sent a message")
	}
}

func TestAddAddressRefusedByTheServer(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	h.smtp.RefuseSender("info@example.org", 553)
	err := h.service.AddAddress(context.Background(), a.ID, model.SenderAddress{Email: "info@example.org"}, false)
	var refused *accounts.SenderRefusedError
	if !errors.Is(err, accounts.ErrSenderRefused) || !errors.As(err, &refused) || refused.Code != 553 {
		t.Fatalf("got %v", err)
	}
	if got := h.addresses(t, a.ID); len(got) != 0 {
		t.Fatalf("kept %+v", got)
	}
}

// A server that answers "not now" (4yz, RFC 5321 §4.2.1) has not refused the address: the check
// could not be made, and trying again may do.
func TestAddAddressTransientAnswerIsUnchecked(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	h.smtp.RefuseSender("info@example.org", 451)
	err := h.service.AddAddress(context.Background(), a.ID, model.SenderAddress{Email: "info@example.org"}, false)
	if !errors.Is(err, accounts.ErrSenderUnchecked) || errors.Is(err, accounts.ErrSenderRefused) {
		t.Fatalf("got %v", err)
	}
	if got := h.addresses(t, a.ID); len(got) != 0 {
		t.Fatalf("kept %+v", got)
	}
}

// What changes on the account while the server is asked is kept beside the address added.
func TestAddAddressKeepsWhatChangedWhileChecking(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	ctx := context.Background()
	if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: "sales@example.org"}, true); err != nil {
		t.Fatal(err)
	}
	h.smtp.OnMailFrom(func() {
		h.smtp.OnMailFrom(nil)
		if err := h.service.UpdateAddress(ctx, a.ID, model.SenderAddress{Email: "sales@example.org", Name: "Sales"}); err != nil {
			t.Error(err)
		}
	})
	if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: "info@example.org"}, false); err != nil {
		t.Fatal(err)
	}
	got := h.addresses(t, a.ID)
	if len(got) != 2 || got[0].Name != "Sales" || got[1].Email != "info@example.org" {
		t.Fatalf("got %+v", got)
	}
}

func TestAddAddressUncheckable(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	a.SMTP.Port = 1 // nothing listens there
	if err := h.service.Store.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	err := h.service.AddAddress(context.Background(), a.ID, model.SenderAddress{Email: "info@example.org"}, false)
	if !errors.Is(err, accounts.ErrSenderUnchecked) || errors.Is(err, accounts.ErrSenderRefused) {
		t.Fatalf("got %v", err)
	}
	if got := h.addresses(t, a.ID); len(got) != 0 {
		t.Fatalf("kept %+v", got)
	}
}

func TestAddAddressAcceptedBySourceIsNotChecked(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	h.smtp.RefuseSender("info@example.org", 553)
	before := h.smtp.AuthAttempts()
	if err := h.service.AddAddress(context.Background(), a.ID, model.SenderAddress{Email: "info@example.org"}, true); err != nil {
		t.Fatal(err)
	}
	if h.smtp.AuthAttempts() != before || len(h.addresses(t, a.ID)) != 1 {
		t.Fatal("an accepted address was checked, or not kept")
	}
}

func TestAddAddressTwice(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	ctx := context.Background()
	if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: "info@example.org"}, false); err != nil {
		t.Fatal(err)
	}
	if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: "INFO@example.org"}, false); !errors.Is(err, accounts.ErrSenderExists) {
		t.Fatalf("got %v", err)
	}
	if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: a.Email}, false); !errors.Is(err, accounts.ErrSenderExists) {
		t.Fatalf("the main address: got %v", err)
	}
	if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: "x\r\n@example.org"}, false); !errors.Is(err, model.ErrInvalidAccount) {
		t.Fatalf("a broken address: got %v", err)
	}
}

func TestUpdateRemoveAddress(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	ctx := context.Background()
	if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: "info@example.org"}, false); err != nil {
		t.Fatal(err)
	}
	change := model.SenderAddress{Email: "Info@example.org", Name: "Info", Signature: "-- Info", OwnSignature: true}
	if err := h.service.UpdateAddress(ctx, a.ID, change); err != nil {
		t.Fatal(err)
	}
	got := h.addresses(t, a.ID)
	if len(got) != 1 || got[0].Email != "info@example.org" || got[0].Name != "Info" || got[0].Signature != "-- Info" || !got[0].OwnSignature {
		t.Fatalf("got %+v", got)
	}
	if err := h.service.UpdateAddress(ctx, a.ID, model.SenderAddress{Email: "other@example.org"}); !errors.Is(err, accounts.ErrNoSuchSender) {
		t.Fatalf("got %v", err)
	}
	if err := h.service.RemoveAddress(ctx, a.ID, "other@example.org"); !errors.Is(err, accounts.ErrNoSuchSender) {
		t.Fatalf("got %v", err)
	}
	if err := h.service.RemoveAddress(ctx, a.ID, "INFO@example.org"); err != nil {
		t.Fatal(err)
	}
	if got := h.addresses(t, a.ID); len(got) != 0 {
		t.Fatalf("kept %+v", got)
	}
}

// An account whose mail goes over Graph sends through no SMTP server, so an address added to it is
// not asked of one.
func TestAnAddressOnAGraphMailAccountIsNotCheckedOverSMTP(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	a.MailVia = model.MailViaGraph
	ctx := context.Background()
	if err := h.service.Store.SaveAccount(ctx, a); err != nil {
		t.Fatal(err)
	}
	h.smtp.RefuseSender("info@example.org", 553)
	before := h.smtp.AuthAttempts()
	if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: "info@example.org"}, false); err != nil {
		t.Fatal(err)
	}
	if got := h.addresses(t, a.ID); len(got) != 1 || got[0].Email != "info@example.org" {
		t.Errorf("kept %+v", got)
	}
	if n := h.smtp.AuthAttempts(); n != before {
		t.Errorf("%d SMTP sign-ins for the check", n-before)
	}
}
