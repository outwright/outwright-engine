// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// holdLogins keeps every LOGIN the server takes unanswered until the returned release is called
// (a slow server's sign-in), and tells held of the first one held.
func holdLogins(h *harness) (held <-chan struct{}, release func()) {
	gate := make(chan struct{})
	first := make(chan struct{})
	var once, opened sync.Once
	h.imap.OnLogin(func() {
		once.Do(func() { close(first) })
		<-gate
	})
	release = func() { opened.Do(func() { close(gate) }) }
	h.t.Cleanup(release)
	return first, release
}

// #300: Resume answers while the server is still signing the owner in: the app's commands are not
// held behind a slow server. The wake and the queue's replay go on behind it.
func TestResumeAnswersWhileTheServerSignsIn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("to read"), "INBOX")
	c, _ := h.coordinator(slowReplay)
	h.start(c)
	h.idling()
	pause(t, c)
	h.enqueue(model.SetRead(h.rows(model.FolderInbox)[0].ID, true))
	held, release := holdLogins(h)
	wait.Returns(t, "Resume, while the server holds the sign-in", func() { must(t, c.Resume(ctx())) })
	wait.Recv(t, "the wake's sign-in", held)
	release()
	replayedBeforeTheWatch(t, c, h, `\Seen`)
	h.idling()
}

// #300: Start answers while the server is still signing the owner in, and the queue it replays
// reaches the server behind it.
func TestStartAnswersWhileTheServerSignsIn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("to read"), "INBOX")
	// An engine before: what it synced is in the store, and its connections are closed.
	before, _ := h.coordinator()
	before.RefreshAll(ctx())
	before.Stop()
	h.enqueue(model.SetRead(h.rows(model.FolderInbox)[0].ID, true))
	c, _ := h.coordinator(slowReplay)
	held, release := holdLogins(h)
	wait.Returns(t, "Start, while the server holds the sign-in", func() { h.start(c) })
	wait.Recv(t, "the wake's sign-in", held)
	release()
	replayedBeforeTheWatch(t, c, h, `\Seen`)
	h.idling()
}

// #300: a pause while a run is still starting (its wake done, its queue's send held by the
// server) ends that run: once the pause has drained it, no connection of it is left open.
func TestAPauseWhileARunStartsEndsIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced().Disconnect()
	c, _ := h.coordinator(slowReplay)
	h.start(c)
	h.idling()
	pause(t, c)
	h.enqueue(model.Send(h.draft(0)))
	gate, sending := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.smtp.OnMailFrom(func() {
		once.Do(func() { close(sending) })
		<-gate
	})
	var opened sync.Once
	release := func() { opened.Do(func() { close(gate) }) }
	t.Cleanup(release)
	must(t, c.Resume(ctx()))
	wait.Recv(t, "the replay's send", sending)
	paused := make(chan error, 1)
	go func() { paused <- c.Pause(context.WithoutCancel(wait.Context(t))) }()
	wait.Until(t, "the pause to begin", c.Paused)
	release()
	must(t, wait.Recv(t, "the pause", paused))
	wait.Until(t, "a connection of the ended run left open", func() bool { return h.imap.OpenSessions() == 0 })
}

// replayedBeforeTheWatch fails the test unless the Inbox's message carries flag on the server by
// the time the run's watch begins: the queue's replay sent it, not the watch's first sync.
func replayedBeforeTheWatch(t *testing.T, c *Coordinator, h *harness, flag string) {
	t.Helper()
	wait.Until(t, "the watch to begin", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.watching
	})
	ms := h.imap.Messages("INBOX")
	if len(ms) != 1 {
		t.Fatalf("%d messages in the Inbox, want 1", len(ms))
	}
	if !slices.Contains(ms[0].Flags, flag) {
		t.Fatalf("the watch began before the queue's change reached the server: flags %v", ms[0].Flags)
	}
}

// slowReplay lets the queue's replay take as long as the server does: what is measured is whether
// the start waits for the server, not for the replay's deadline.
func slowReplay(cfg *CoordinatorConfig) { cfg.ReplayDeadline = time.Hour }

// #307: Resume answers at once while the paused run is still draining (work that outlived the
// pause's time: here an open's calendar intake, held by the calendar's turn), and the next run
// begins once the old one has drained, behind the answer.
func TestResumeAnswersWhileThePausedRunDrains(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("Plain"), "INBOX")
	comp := &companion{intakeHold: make(chan struct{})}
	var once sync.Once
	releaseIntake := func() { once.Do(func() { close(comp.intakeHold) }) }
	t.Cleanup(releaseIntake)
	c, _ := h.coordinator(withCompanion(comp))
	c.RefreshAll(ctx())
	row := h.rows(model.FolderInbox)[0]
	_, err := c.Open(ctx(), row.ID)
	must(t, err)
	wait.Until(t, "the open's intake to begin", func() bool { return comp.count("fetched") > 0 })
	h.start(c)
	h.idling()
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Pause(gone); err == nil {
		t.Fatal("the pause drained though the intake is held")
	}
	wait.Until(t, "every session closed", func() bool { return h.imap.OpenSessions() == 0 })
	wait.Returns(t, "Resume, while the paused run drains", func() { must(t, c.Resume(ctx())) })
	releaseIntake()
	h.idling()
}

// #308: a network change while a run starts (the wake held by the server, nothing watched yet)
// is kept and acted on once the watch begins: the connections start again and the calendars and
// contacts are synced beside, as a change while watching does.
func TestANetworkChangeDuringTheWakeIsAppliedOnceTheWatchBegins(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	// An engine before: what it synced is in the store, so the start wakes the account.
	before, _ := h.coordinator()
	before.RefreshAll(ctx())
	before.Stop()
	comp := &companion{}
	c, _ := h.coordinator(slowReplay, withCompanion(comp))
	held, release := holdLogins(h)
	h.start(c)
	wait.Recv(t, "the wake's sign-in", held)
	c.NetworkChanged()
	release()
	h.idling()
	// The first poll syncs them once; the change, once more.
	wait.Until(t, "the network change was dropped", func() bool { return comp.count("refresh") >= 2 })
}
