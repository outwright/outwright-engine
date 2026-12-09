// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/services/accounts"
)

// A change whose Use JMAP cannot be kept keeps nothing: the account stays as it was.
func TestAChangeWhoseUseJMAPIsRefusedKeepsNothing(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	db, err := sql.Open("sqlite", h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON account_setting BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}
	label, off := "Work", false
	if _, err := h.service.Change(context.Background(), a.ID, accounts.Edit{Label: &label, UseJMAP: &off}); err == nil {
		t.Fatal("the change was kept")
	}
	got, err := h.service.Store.Account(context.Background(), a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Label != a.Label {
		t.Fatalf("the label is %q after a change that failed, was %q", got.Label, a.Label)
	}
}

// An account added with Use JMAP off has it off from the start, in the same write as the account.
func TestAnAccountAddedWithUseJMAPOffHasItOff(t *testing.T) {
	h := newHarness(t)
	r := h.request(imapserver.Password)
	off := false
	r.UseJMAP = &off
	a, err := h.service.Add(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if on, err := h.service.UseJMAP(context.Background(), a.ID); err != nil || on {
		t.Fatalf("Use JMAP is %v (%v) for an account added with it off", on, err)
	}
}
