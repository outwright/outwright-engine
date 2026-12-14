// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/activity"
)

// refusedSignIn has the harness's account sign in with a password the server refuses.
func (h *harness) refusedSignIn() {
	h.t.Helper()
	must(h.t, h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("wrong")))
}

// noBackoff makes a watch that backs off a fault of the test: the wait is told on the returned
// channel and ends at once, so a watch trying again would show.
func noBackoff(c *Coordinator) <-chan time.Duration {
	asked := make(chan time.Duration, 64)
	c.backoff = func(d time.Duration) <-chan time.Time {
		select {
		case asked <- d:
		default:
		}
		done := make(chan time.Time, 1)
		done <- time.Time{}
		return done
	}
	return asked
}

func signInRefused(c *Coordinator, id model.AccountID) bool {
	err := c.LastError(id)
	return err != nil && asSync(err).Code() == "imap.authentication_failed"
}

// #291: a refused sign-in is not tried again by the watch, which waits for the owner; the password
// put right, the account signs in once and is watched again.
func TestARefusedSignInWaitsForTheOwnerBeforeTheWatchSignsInAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.refusedSignIn()
	c, _ := h.coordinator()
	asked := noBackoff(c)
	h.start(c)
	wait.Until(t, "the sign-in refused", func() bool { return signInRefused(c, h.account.ID) })
	must(t, h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("secret")))
	must(t, c.AccountsChanged(ctx()))
	h.idling()
	wait.Until(t, "the account synced", func() bool { return c.LastError(h.account.ID) == nil })
	if n := len(asked); n > 0 {
		t.Fatalf("the watch backed off %d times to sign in again with the refused password", n)
	}
}

// #291: the owner's own sync of a held account signs in once, and once it goes through the watch
// is back.
func TestTheOwnersSyncOfAHeldAccountSignsInAndWakesTheWatch(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	asked := noBackoff(c)
	// Synced once, so the owner has an Inbox to pull; then the password stops working.
	must(t, c.AccountsChanged(ctx()))
	c.RefreshAll(ctx())
	if s, ok := c.Syncer(h.account.ID); ok {
		s.Disconnect()
	}
	h.imap.AcceptPassword("changed")
	h.start(c)
	wait.Until(t, "the sign-in refused", func() bool { return signInRefused(c, h.account.ID) })
	h.imap.AcceptPassword("secret")
	c.RefreshShown(ctx(), InFolder(h.folderOf(h.account.ID, model.FolderInbox).ID))
	wait.Until(t, "the account synced", func() bool { return c.LastError(h.account.ID) == nil })
	h.idling()
	if n := len(asked); n > 0 {
		t.Fatalf("the watch backed off %d times to sign in again with the refused password", n)
	}
}

// #291: the poll's pass leaves an account whose sign-in was refused alone.
func TestThePollLeavesAHeldAccountAlone(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.refusedSignIn()
	c, _ := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	c.RefreshAll(ctx())
	if !signInRefused(c, h.account.ID) {
		t.Fatalf("recorded %v", c.LastError(h.account.ID))
	}
	refusals := len(h.imap.LoginRefusals())
	c.refreshAll(ctx(), true)
	if n := len(h.imap.LoginRefusals()); n != refusals {
		t.Fatalf("the poll signed in %d more times with the refused password", n-refusals)
	}
}

// #291: a background pass leaves an account whose sign-in was refused alone, and says it failed.
func TestABackgroundPassLeavesAHeldAccountAlone(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.refusedSignIn()
	c, _ := h.coordinator()
	must(t, c.StartPaused(ctx()))
	if _, err := c.RefreshOnce(ctx(), time.Now().Add(wait.Limit)); err != nil {
		t.Fatal(err)
	}
	refusals := len(h.imap.LoginRefusals())
	if refusals == 0 {
		t.Fatal("the first pass did not sign in")
	}
	r, err := c.RefreshOnce(ctx(), time.Now().Add(wait.Limit))
	must(t, err)
	if n := len(h.imap.LoginRefusals()); n != refusals {
		t.Fatalf("the pass signed in %d more times with the refused password", n-refusals)
	}
	if got := r.Accounts[h.account.ID]; !got.Failed || got.Code != "imap.authentication_failed" {
		t.Fatalf("refresh %+v", got)
	}
}

// #291: a watch started anew for an account held (a network change, a wake restarts every watch)
// waits for the owner before it signs in.
func TestAWatchStartedForAHeldAccountWaitsBeforeSigningIn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.refusedSignIn()
	c, _ := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	c.RefreshAll(ctx())
	if !signInRefused(c, h.account.ID) {
		t.Fatalf("recorded %v", c.LastError(h.account.ID))
	}
	refusals := len(h.imap.LoginRefusals())
	s, ok := c.Syncer(h.account.ID)
	if !ok {
		t.Fatal("no syncer")
	}
	run, stop := context.WithCancel(ctx())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.watch(run, h.account.ID, s)
	}()
	var waits activity.Wait
	wait.Until(t, "the new watch waiting", func() bool {
		for _, w := range c.Board().Work(h.account.ID) {
			if w.Kind == activity.KindWatch && w.Waiting != "" {
				waits = w.Waiting
				return true
			}
		}
		return false
	})
	stop()
	wait.Recv(t, "the watch to end", done)
	if n := len(h.imap.LoginRefusals()); n != refusals || waits != activity.WaitSignIn {
		t.Fatalf("the new watch signed in %d more times and waits on %q", n-refusals, waits)
	}
}

// #291: a calendar or contacts server refusing its sign-in leaves the account's mail alone.
func TestACalendarRefusalDoesNotHoldTheMail(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	c.record(ctx(), h.account.ID, &SyncError{Kind: KindDAV, Area: AreaCalendar, Err: dav.ErrUnauthorized})
	logins := h.imap.LoginAttempts()
	c.refreshAll(ctx(), true)
	if h.imap.LoginAttempts() == logins {
		t.Fatal("the poll left the mail alone for the calendar server's refusal")
	}
	if c.LastError(h.account.ID) != nil {
		t.Fatalf("recorded %v", c.LastError(h.account.ID))
	}
}
