// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// Setting the tenant touches the tenant alone: a rename made meanwhile stays.
func TestSetAccountTenantKeepsEveryOtherField(t *testing.T) {
	f := newFixture(t)
	stale := f.account // what a caller read before the rename
	renamed := f.account
	renamed.Label = "Work"
	f.must(f.s.SaveAccount(ctx, renamed))
	f.must(f.s.SetAccountTenant(ctx, stale.ID, "t-1"))
	got, err := f.s.Account(ctx, stale.ID)
	if err != nil || got.Tenant != "t-1" || got.Label != "Work" {
		t.Errorf("account = %+v, %v", got, err)
	}
}

// A removed account is not brought back by a tenant arriving late.
func TestSetAccountTenantDoesNotResurrectARemovedAccount(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.RemoveAccount(ctx, f.account.ID))
	if err := f.s.SetAccountTenant(ctx, f.account.ID, "t-1"); !errors.Is(err, ErrNoSuchAccount) {
		t.Errorf("err = %v", err)
	}
	if _, err := f.s.Account(ctx, f.account.ID); !errors.Is(err, ErrNoSuchAccount) {
		t.Errorf("the account came back: %v", err)
	}
}

// Changing an account edits it as it is now: what was saved meanwhile stays, and a removed account is
// not brought back by a change made late.
func TestChangeAccountEditsTheAccountAsItIsNow(t *testing.T) {
	f := newFixture(t)
	stale := f.account
	renamed := f.account
	renamed.Signature = "-- \nJK"
	f.must(f.s.SaveAccount(ctx, renamed))
	f.must(f.s.ChangeAccount(ctx, stale.ID, func(a model.Account) (model.Account, error) {
		a.Label = "Work"
		return a, nil
	}))
	if got, err := f.s.Account(ctx, stale.ID); err != nil || got.Label != "Work" || got.Signature != "-- \nJK" {
		t.Fatalf("account = %+v, %v", got, err)
	}
	refused := errors.New("no")
	if err := f.s.ChangeAccount(ctx, stale.ID, func(a model.Account) (model.Account, error) { return a, refused }); !errors.Is(err, refused) {
		t.Errorf("err = %v", err)
	}
	f.must(f.s.RemoveAccount(ctx, stale.ID))
	err := f.s.ChangeAccount(ctx, stale.ID, func(a model.Account) (model.Account, error) { return a, nil })
	if !errors.Is(err, ErrNoSuchAccount) {
		t.Errorf("err = %v", err)
	}
	if _, err := f.s.Account(ctx, stale.ID); !errors.Is(err, ErrNoSuchAccount) {
		t.Errorf("the account came back: %v", err)
	}
}

// An account given another user name or IMAP host is another mailbox: the numbers held for its
// folders mean nothing there, so a folder of the same path, under the same UIDVALIDITY, reuses no
// row held and no uid a change was queued with. A change of the port or the security alone is the
// same mailbox, and keeps everything.
func TestChangingTheMailboxForgetsWhatWasHeldOfIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edit   func(*model.Account)
		forget bool
	}{
		{"user", func(a *model.Account) { a.User = "someone-else" }, true},
		{"host", func(a *model.Account) { a.IMAP.Host = "imap.other.example.org" }, true},
		{"host in other case", func(a *model.Account) { a.IMAP.Host = "MAIL.example.org" }, false},
		{"port", func(a *model.Account) { a.IMAP.Port = 1993 }, false},
		{"security", func(a *model.Account) { a.IMAP.Security = "starttls" }, false},
		{"outgoing server", func(a *model.Account) { a.SMTP.Host = "smtp.other.example.org" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			held := f.upsert(f.inbox.ID, msg{uid: 7}, msg{uid: 0, header: "draft@example.org"})
			f.must(f.s.SetFolderState(ctx, f.inbox.ID, 1, 42))
			f.enqueue(model.SetFlagged(held[0], true))
			f.must(f.s.ChangeAccount(ctx, f.account.ID, func(a model.Account) (model.Account, error) {
				tc.edit(&a)
				return a, nil
			}))
			inbox := f.folder(f.inbox.ID)
			_, numbered := f.message(held[0])
			_, unnumbered := f.message(held[1])
			queued := f.pending()
			if len(queued) != 1 || !unnumbered {
				t.Fatalf("queued %+v, the unnumbered row kept: %v", queued, unnumbered)
			}
			if tc.forget {
				if numbered || inbox.UIDValidity != 0 || inbox.HighestModSeq != 0 || queued[0].SourceUID != 0 {
					t.Errorf("kept the row: %v, folder %+v, queued %+v", numbered, inbox, queued[0])
				}
				return
			}
			if !numbered || inbox.UIDValidity != 1 || inbox.HighestModSeq != 42 || queued[0].SourceUID != 7 {
				t.Errorf("forgot the row: %v, folder %+v, queued %+v", !numbered, inbox, queued[0])
			}
		})
	}
}

// An account over JMAP given another user name or IMAP host is another mailbox: what JMAP numbered
// of the old one (its Mailbox ids and states) is forgotten, its mail comes over IMAP until the new
// server is asked, and what the old server offered is no longer known.
func TestChangingTheMailboxForgetsWhatJMAPHeldOfIt(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SetJMAPFolder(ctx, f.inbox.ID, "m-inbox"))
	f.must(f.s.SetJMAPState(ctx, f.inbox.ID, "7"))
	f.must(f.s.SetAccountSetting(ctx, f.account.ID, SettingJMAPOffered, "true"))
	f.must(f.s.ChangeAccount(ctx, f.account.ID, func(a model.Account) (model.Account, error) {
		a.MailVia = model.MailViaJMAP
		return a, nil
	}))
	f.must(f.s.ChangeAccount(ctx, f.account.ID, func(a model.Account) (model.Account, error) {
		a.User = "someone-else"
		return a, nil
	}))
	if _, state, ok, err := f.s.JMAPFolder(ctx, f.inbox.ID); err != nil || ok || state != "" {
		t.Errorf("the old server's Mailbox is still held: state %q, %v, %v", state, ok, err)
	}
	if got, err := f.s.Account(ctx, f.account.ID); err != nil || got.MailVia != model.MailViaIMAP {
		t.Errorf("the account comes over %q (%v)", got.MailVia, err)
	}
	if v, ok, err := f.s.AccountSetting(ctx, f.account.ID, SettingJMAPOffered); err != nil || ok {
		t.Errorf("the old server's offer is still known: %q %v %v", v, ok, err)
	}
}
