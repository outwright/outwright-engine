// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// pause pauses c, failing the test when it can't within the wait's limit.
func pause(t *testing.T, c *Coordinator) {
	t.Helper()
	must(t, c.Pause(wait.Context(t)))
}

// A paused coordinator talks to no server: its connections are closed, and mail that comes is not
// fetched until it resumes.
func TestAPausedCoordinatorTalksToNoServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	pause(t, c)
	wait.Until(t, "every session closed", func() bool { return h.imap.OpenSessions() == 0 })
	// The pause drained the run: nothing of it is left that could fetch.
	wait.Returns(t, "the paused coordinator's work to end", c.Wait)
	h.imap.Deliver(mail("while paused"), "INBOX")
	if n := len(h.storedInbox()); n != 0 {
		t.Fatalf("%d messages fetched while paused", n)
	}
}

// After a pause, Resume watches again and brings in what came meanwhile.
func TestResumeCatchesUp(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	pause(t, c)
	h.imap.Deliver(mail("while paused"), "INBOX")
	must(t, c.Resume(ctx()))
	wait.Until(t, "what came while paused never arrived", func() bool { return len(h.storedInbox()) == 1 })
	h.imap.Deliver(mail("after resuming"), "INBOX")
	wait.Until(t, "the Inbox is not watched after resuming", func() bool { return len(h.storedInbox()) == 2 })
}

// A pause that comes right after the server took a message keeps it recorded as sent: after
// resuming, it is in Sent and the server received it once.
func TestPauseDuringASubmissionRecordsIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.ActionDelay = time.Millisecond })
	h.start(c)
	h.idling()
	held, _ := c.Syncer(h.account.ID)
	s, ok := held.(*Syncer)
	if !ok {
		t.Fatal("no syncer")
	}
	taken := make(chan struct{})
	pctx := wait.Context(t)
	s.afterTaken = func() {
		close(taken)
		go func() { _ = c.Pause(pctx) }()
		// The pause has begun (its run ended) before the taken message is recorded.
		wait.Until(t, "the pause to begin", c.Paused)
	}
	id := h.draft(0)
	h.enqueue(model.Send(id))
	c.Changed(h.account.ID)
	wait.Recv(t, "the server to take the message", taken)
	wait.Until(t, "never paused", func() bool { return c.Paused() })
	must(t, c.Resume(ctx()))
	wait.Until(t, "not recorded as sent", func() bool { return h.inSent(id) && len(h.pending()) == 0 })
	if n := len(h.smtp.Received()); n != 1 {
		t.Fatalf("received %d times", n)
	}
}

// RefreshOnce, while paused, brings in what came, says how much new mail, and leaves no
// connection open.
func TestRefreshOnceBringsNewMailAndStops(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	pause(t, c)
	h.imap.Deliver(mail("one"), "INBOX")
	h.imap.Deliver(mail("two"), "INBOX")
	r, err := c.RefreshOnce(ctx(), time.Now().Add(wait.Limit))
	must(t, err)
	if got := r.Accounts[h.account.ID]; got.NewMail != 2 || got.Failed {
		t.Fatalf("refresh %+v", got)
	}
	if n := len(h.storedInbox()); n != 2 {
		t.Fatalf("%d stored", n)
	}
	wait.Until(t, "every session closed", func() bool { return h.imap.OpenSessions() == 0 })
}

// A refresh that runs out of time returns at its deadline, and the next one finishes with every
// message kept once.
func TestARefreshThatHitsItsDeadlineLeavesItConsistent(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	pause(t, c)
	for i := range 3 {
		h.imap.Deliver(mail("message "+string(rune('a'+i))), "INBOX")
	}
	// The Inbox's SELECT is held: the pass ends there, its deadline come (its ctx ended).
	h.imap.HoldSelects("INBOX")
	defer h.imap.ReleaseSelects()
	h.imap.ForgetServedCommands()
	pass, cut := context.WithCancel(ctx())
	cutShort := make(chan error, 1)
	go func() {
		_, err := c.RefreshOnce(pass, time.Now().Add(wait.Limit))
		cutShort <- err
	}()
	wait.Until(t, "the pass to select the Inbox", func() bool { return countServed(h.imap.ServedCommands(), `SELECT "INBOX"`) > 0 })
	cut()
	// The SELECT is still held: a pass that waited for it would not end.
	must(t, wait.Recv(t, "the pass cut short, which waited for the server", cutShort))
	h.imap.ReleaseSelects()
	r, err := c.RefreshOnce(ctx(), time.Now().Add(wait.Limit))
	must(t, err)
	if got := r.Accounts[h.account.ID]; got.Failed {
		t.Fatalf("second refresh %+v", got)
	}
	subjects := map[string]int{}
	for _, m := range h.storedInbox() {
		subjects[m.Subject]++
	}
	if len(subjects) != 3 {
		t.Fatalf("stored %v", subjects)
	}
	for s, n := range subjects {
		if n != 1 {
			t.Errorf("%q stored %d times", s, n)
		}
	}
}

// An account that fails is reported failed, and the others are refreshed all the same.
func TestARefreshReportsAFailedAccountAndGoesOn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	other := h.account
	other.ID = model.NewAccountID()
	other.Email = "other@example.org"
	must(t, h.store.SaveAccount(ctx(), other)) // no password kept for it
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	pause(t, c)
	h.imap.Deliver(mail("for the first"), "INBOX")
	r, err := c.RefreshOnce(ctx(), time.Now().Add(wait.Limit))
	must(t, err)
	if got := r.Accounts[other.ID]; !got.Failed || got.Code == "" {
		t.Errorf("the failing account: %+v", got)
	}
	if got := r.Accounts[h.account.ID]; got.Failed || got.NewMail != 1 {
		t.Errorf("the other account: %+v", got)
	}
}

// RefreshOnce is for a paused coordinator: while running it is refused.
func TestRefreshOnceWhileRunningIsRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	h.start(c)
	if _, err := c.RefreshOnce(ctx(), wait.Deadline()); !errors.Is(err, ErrRunning) {
		t.Fatalf("err %v, want ErrRunning", err)
	}
}

// Pausing and resuming twice over is harmless.
func TestPauseAndResumeTwiceAreHarmless(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	pause(t, c)
	pause(t, c)
	must(t, c.Resume(ctx()))
	must(t, c.Resume(ctx()))
	h.imap.Deliver(mail("after"), "INBOX")
	wait.Until(t, "not watching after two resumes", func() bool { return len(h.storedInbox()) == 1 })
}

// A pause that runs out of time leaves the run draining; WaitDrained waits for the rest of it, so
// nothing of the run is left when the store closes.
func TestWaitDrainedWaitsForAPauseThatRanOutOfTime(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Pause(gone); !errors.Is(err, context.Canceled) {
		t.Fatalf("a pause with no time: %v", err)
	}
	ctx := wait.Context(t)
	if err := c.WaitDrained(ctx); err != nil {
		t.Fatalf("waiting for the drain: %v", err)
	}
	if err := c.WaitDrained(ctx); err != nil {
		t.Fatalf("a second wait: %v", err)
	}
}

// A background pass brings the Inbox first: under iOS's short time, new mail arrives even when
// another folder takes the rest of it, and a pass cut by its deadline is no failure.
func TestARefreshBringsTheInboxFirstAndACutPassIsNoFailure(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	pause(t, c)
	h.imap.HoldSelects("Sent")
	t.Cleanup(h.imap.ReleaseSelects)
	h.imap.Deliver(mail("one"), "INBOX")
	h.imap.ForgetServedCommands()
	// The pass is cut where Sent's SELECT is held, after the Inbox: its ctx ends there, as its
	// deadline would.
	pass, cut := context.WithCancel(ctx())
	type refreshed struct {
		r   Refresh
		err error
	}
	done := make(chan refreshed, 1)
	go func() {
		r, err := c.RefreshOnce(pass, time.Now().Add(wait.Limit))
		done <- refreshed{r, err}
	}()
	wait.Until(t, "the pass to select Sent", func() bool { return countServed(h.imap.ServedCommands(), `SELECT "SENT"`) > 0 })
	cut()
	res := wait.Recv(t, "the pass cut short", done)
	r, err := res.r, res.err
	must(t, err)
	got := r.Accounts[h.account.ID]
	if got.NewMail != 1 {
		t.Errorf("new mail %d", got.NewMail)
	}
	if got.Failed || !got.Incomplete {
		t.Errorf("a pass cut by its deadline: %+v", got)
	}
}

// A coordinator started paused, as the one-shot mode opens it, refreshes one account and leaves
// the others alone: an account with no password, which would fail, is never tried.
func TestRefreshAccountOnlyThatAccount(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	other := h.account
	other.ID = model.NewAccountID()
	other.Email = "other@example.org"
	must(t, h.store.SaveAccount(ctx(), other))
	c, _ := h.coordinator()
	must(t, c.StartPaused(ctx()))
	h.imap.Deliver(mail("one"), "INBOX")
	h.imap.Deliver(mail("two"), "INBOX")
	r, err := c.RefreshAccount(ctx(), h.account.ID, time.Now().Add(wait.Limit))
	must(t, err)
	if r.NewMail != 2 || r.Failed {
		t.Fatalf("refresh %+v", r)
	}
	if _, err := c.RefreshAccount(ctx(), other.ID, time.Now().Add(wait.Limit)); err != nil {
		t.Fatal(err)
	}
	wait.Until(t, "every session closed", func() bool { return h.imap.OpenSessions() == 0 })
}

// A coordinator started paused talks to no server until asked to refresh.
func TestStartPausedTalksToNoServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	must(t, c.StartPaused(ctx()))
	// Started paused, no work of it runs that could talk to the server.
	wait.Returns(t, "the coordinator's work to end", c.Wait)
	h.imap.Deliver(mail("waiting"), "INBOX")
	if n := len(h.storedInbox()); n != 0 || h.imap.OpenSessions() != 0 {
		t.Fatalf("%d stored, %d sessions", n, h.imap.OpenSessions())
	}
}

func TestRefreshAccountWhileRunning(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	h.start(c)
	if _, err := c.RefreshAccount(ctx(), h.account.ID, wait.Deadline()); !errors.Is(err, ErrRunning) {
		t.Fatalf("err %v, want ErrRunning", err)
	}
}

// A push's refresh, on the one-shot engine, brings in the account's Inbox and nothing else: no
// other folder and no calendars or contacts, so the notification extension keeps to its time and
// memory. A first one, with no Inbox known yet, finds the folders first.
func TestRefreshInboxBringsOnlyTheInbox(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Archive", `\Archive`)
	comp := &companion{}
	c, _ := h.coordinator(withCompanion(comp))
	must(t, c.StartPaused(ctx()))
	h.imap.Deliver(mail("first"), "INBOX")
	r, err := c.RefreshInbox(ctx(), h.account.ID, time.Now().Add(wait.Limit))
	must(t, err)
	if r.NewMail != 1 || r.Failed || len(h.rows(model.FolderInbox)) != 1 {
		t.Fatalf("the first refresh %+v", r)
	}
	h.imap.Deliver(mail("pushed"), "INBOX")
	h.imap.Deliver(mail("archived"), "Archive")
	r, err = c.RefreshInbox(ctx(), h.account.ID, time.Now().Add(wait.Limit))
	must(t, err)
	if r.NewMail != 1 || r.Failed || len(h.rows(model.FolderInbox)) != 2 {
		t.Fatalf("the push's refresh %+v", r)
	}
	if n := len(h.rows(model.FolderArchive)); n != 0 {
		t.Errorf("%d archived messages brought in", n)
	}
	if n := comp.count("refresh"); n != 0 {
		t.Errorf("the calendars refreshed %d times", n)
	}
	wait.Until(t, "every session closed", func() bool { return h.imap.OpenSessions() == 0 })
}

// Work handed to Later while paused (a refresh a client asked for as iOS suspended the app) is
// not begun: nothing runs outside a run, and nothing is added to what a pause waits for, whether
// the pause is still draining or done.
func TestLaterWhilePausedDoesNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	release := make(chan struct{})
	c.Later(ctx(), func(context.Context) { <-release })
	// A pause given no time: the work is held, so it has not drained.
	gone, cancel := context.WithCancel(ctx())
	cancel()
	if err := c.Pause(gone); err == nil {
		t.Fatal("the pause drained with a work still held")
	}
	ran := make(chan struct{}, 2)
	if c.Later(ctx(), func(context.Context) { ran <- struct{}{} }) {
		t.Error("work handed to Later while the pause drains was begun")
	}
	close(release)
	must(t, c.WaitDrained(wait.Context(t)))
	if c.Later(ctx(), func(context.Context) { ran <- struct{}{} }) {
		t.Error("work handed to Later once paused was begun")
	}
	// Nothing of the run is left: work begun would have run by now.
	wait.Returns(t, "the coordinator's work to end", c.Wait)
	select {
	case <-ran:
		t.Fatal("work handed to Later ran while paused")
	default:
	}
}

// Paused is whether a Pause ended the run and no Resume has begun one since.
func (c *Coordinator) Paused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paused
}
