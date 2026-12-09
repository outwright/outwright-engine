// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// A check signs in to both servers with the stored password: nil when both take it; a refusal is
// a sign-in the owner must mend, by the server that refused it.
func TestACheckSaysWhichServerRefusedTheSignIn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	if err := c.Check(ctx(), h.account.ID); err != nil {
		t.Fatalf("the right password: %v", err)
	}

	must(t, h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("wrong")))
	err := c.Check(ctx(), h.account.ID)
	var se *SyncError
	if !errors.As(err, &se) || se.Kind != KindIMAP || !SignInRefused(err) {
		t.Fatalf("IMAP refusing: %v", err)
	}

	h.imap.AcceptPassword("wrong")
	err = c.Check(ctx(), h.account.ID)
	if !errors.As(err, &se) || se.Kind != KindSMTP || !SignInRefused(err) {
		t.Fatalf("SMTP refusing: %v", err)
	}

	must(t, h.secrets.Remove(accounts.PasswordKey(h.account.ID)))
	if err := c.Check(ctx(), h.account.ID); !errors.Is(err, ErrNoPassword) || SignInRefused(errors.New("other")) {
		t.Fatalf("no password: %v", err)
	}
	if SignInError(nil) != nil {
		t.Error("nil is a sign-in error")
	}
}

// A Graph account's check asks Graph for its mailbox, never its IMAP or SMTP server: nil when Graph
// answers; Graph refusing a sign-in that lacks the mail consent is a sign-in the owner must mend,
// refusing one that has it is not.
func TestACheckOfAGraphAccountAsksGraph(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.SetMe(g.account.Email)
	if err := g.c.Check(ctx(), g.account.ID); err != nil {
		t.Fatalf("Graph answering: %v", err)
	}
	g.graph.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
	if err := g.c.Check(ctx(), g.account.ID); err == nil || SignInRefused(err) {
		t.Fatalf("mail refused with the consent: %v", err)
	}

	older := newGraphMail(t, "https://graph.microsoft.com/Calendars.ReadWrite", "offline_access")
	older.graph.SetMe(older.account.Email)
	older.graph.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
	if err := older.c.Check(ctx(), older.account.ID); !SignInRefused(err) {
		t.Fatalf("mail refused without the consent: %v", err)
	}
}

// RefreshAccounts brings only the accounts named, with what is beside the mail after it; beside
// alone it leaves the mail and records only a failure.
func TestRefreshAccountsBringsOnlyThoseNamedAndWhatIsBeside(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("a"), "INBOX")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	h.imap.Deliver(mail("b"), "INBOX")

	var besides atomic.Int32
	beside := func(_ context.Context, a model.Account) error {
		if a.ID != h.account.ID {
			t.Errorf("beside for %s", a.ID)
		}
		besides.Add(1)
		return nil
	}
	c.RefreshAccounts(ctx(), []model.AccountID{"nobody"}, true, beside)
	if besides.Load() != 0 || len(h.rows(model.FolderInbox)) != 1 {
		t.Fatal("an account not synced was refreshed")
	}
	c.RefreshAccounts(ctx(), []model.AccountID{h.account.ID}, false, beside)
	if besides.Load() != 1 || len(h.rows(model.FolderInbox)) != 1 {
		t.Fatalf("beside alone: %d, %v", besides.Load(), subjects(h.rows(model.FolderInbox)))
	}
	c.RefreshAccounts(ctx(), []model.AccountID{h.account.ID}, true, beside)
	if besides.Load() != 2 || !slices.Equal(sortedSubjects(h.rows(model.FolderInbox)), []string{"a", "b"}) {
		t.Fatalf("with mail: %d, %v", besides.Load(), subjects(h.rows(model.FolderInbox)))
	}

	// A failure beside the mail is the account's state; the mail's own failure comes first.
	failing := func(context.Context, model.Account) error { return ErrNeedsSignIn }
	c.RefreshAccounts(ctx(), []model.AccountID{h.account.ID}, false, failing)
	if state, _, _ := c.SyncState(ctx(), h.account.ID); state != StateSignInNeeded {
		t.Fatalf("beside failing: %q", state)
	}
}

// A network change starts every account's watch again on new connections; before Start it does
// nothing.
func TestANetworkChangeWatchesAgainOnNewConnections(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	comp := &companion{}
	c, _ := h.coordinator(withCompanion(comp))
	c.NetworkChanged()
	if n := h.imap.LoginAttempts(); n != 0 {
		t.Fatalf("before Start: %d sign-ins", n)
	}
	h.start(c)
	h.idling()
	before := h.imap.LoginAttempts()
	refreshes := comp.count("refresh")
	c.NetworkChanged()
	wait.Until(t, "not watching again on a new connection", func() bool { return h.imap.LoginAttempts() > before && h.imap.IdlingSessions() > 0 })
	wait.Until(t, "the calendars not synced beside", func() bool { return comp.count("refresh") > refreshes && comp.count("replan") > 0 })
	h.imap.Deliver(mail("after the move"), "INBOX")
	wait.Until(t, "mail after the network change never came", func() bool { return len(h.rows(model.FolderInbox)) == 1 })
}
