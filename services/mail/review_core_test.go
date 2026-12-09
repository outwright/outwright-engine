// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/store"
)

// keepDead fills the broker's pool with n kept connections and closes each under it, as a server
// that let them go while they were unused (a restart, an idle timeout) leaves them.
func keepDead(t *testing.T, b *Broker, n int) {
	t.Helper()
	var held []*Lease
	for range n {
		l, err := borrowed(t, b, RoleOwner, "")
		must(t, err)
		held = append(held, l)
	}
	for _, l := range held {
		l.Return(nil)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.idle) < n {
		t.Fatalf("kept %d connections, want %d", len(b.idle), n)
	}
	for _, c := range b.idle {
		_ = c.client.Close()
	}
}

// With several kept connections the server let go of, the owner's open, a search and a queued
// change all go through on a healthy network: a connection found dead is not followed by another
// kept one, and the others kept beside it are let go.
func TestSeveralDeadKeptConnectionsFailNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(3, 6000)
	s := h.budgetSyncer(4)
	rows := h.rows(model.FolderInbox)

	keepDead(t, s.brokerNow(), 3)
	if _, err := s.SearchServer(ctx(), ServerQuery{Subject: []string{"nowhere"}}, 10); err != nil {
		t.Errorf("a search failed on dead kept connections: %v", err)
	}

	keepDead(t, s.brokerNow(), 3)
	if _, err := s.TakeBody(ctx(), rows[0].ID); err != nil {
		t.Errorf("the owner's open failed on dead kept connections: %v", err)
	}

	keepDead(t, s.brokerNow(), 3)
	h.enqueue(model.SetRead(rows[1].ID, true))
	if err := s.RunActions(ctx()); err != nil {
		t.Errorf("a queued change failed on dead kept connections: %v", err)
	}
}

// Watching meets at most one of several dead kept connections: the round that finds one fails, as
// a wait on a connection the server dropped does, and the next opens anew.
func TestWatchingAfterDeadKeptConnections(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(1, 100)
	s := h.budgetSyncer(4)
	keepDead(t, s.brokerNow(), 3)
	h.deliverMany(1, 100)
	inbox := h.folder(model.FolderInbox).ID
	if _, err := s.IdleWith(ctx(), inbox, nil); err == nil {
		return
	}
	w, err := s.IdleWith(ctx(), inbox, nil)
	if err != nil || !w.changed {
		t.Errorf("the round after a dead kept connection: changed %v, %v", w.changed, err)
	}
}

// A connection that watched the watch set by NOTIFY goes back to the pool with NOTIFY NONE, so the
// next work on it is told of nothing; and while no connection can be had to watch, the watch set's
// folders are no longer counted watched (they are polled meanwhile).
func TestNotifyIsNotLeftOnAPooledConnection(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.OfferNotify()
	_, work := alertFolders(h)
	s := h.budgetSyncer(2)
	inbox := h.folder(model.FolderInbox).ID
	h.deliverMany(1, 100)
	if _, err := s.IdleWith(ctx(), inbox, []model.FolderID{work.ID}); err != nil {
		t.Fatal(err)
	}
	if !s.Notifying()[work.ID] {
		t.Fatal("NOTIFY never covered the folder")
	}
	if n := h.imap.NotifyingSessions(); n != 0 {
		t.Errorf("%d pooled connections still have NOTIFY set", n)
	}
	// Background work holds the account's share: watching cannot have a connection.
	held, err := borrowed(t, s.brokerNow(), RoleSync, "")
	must(t, err)
	defer held.Return(nil)
	// Watching waits for a connection; its wait is then called off.
	watching, cancel := context.WithCancel(ctx())
	defer cancel()
	idled := make(chan error, 1)
	go func() {
		_, err := s.IdleWith(watching, inbox, []model.FolderID{work.ID})
		idled <- err
	}()
	wait.Until(t, "watching to wait for a connection", func() bool { return s.brokerNow().waiting() == 1 })
	cancel()
	if err := wait.Recv(t, "the watch called off", idled); err == nil {
		t.Fatal("watching had a connection beyond the share")
	}
	if len(s.Notifying()) != 0 {
		t.Errorf("folders still counted watched while nothing watches: %v", s.Notifying())
	}
}

// slowSend queues a send of a draft and holds the SMTP server once it is asked to take it, until
// release is called: a large message on its way up.
func slowSend(h *harness) (started <-chan struct{}, release func()) {
	h.t.Helper()
	data := draftData(h.t, "")
	serverDraft := h.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`)
	id := h.localDraft(serverDraft, data, "draft1@example.org")
	h.enqueue(model.Send(id))
	begun := make(chan struct{})
	hold := make(chan struct{})
	var once, freed sync.Once
	h.smtp.OnMailFrom(func() {
		once.Do(func() { close(begun) })
		<-hold
	})
	release = func() { freed.Do(func() { close(hold) }) }
	h.t.Cleanup(release)
	return begun, release
}

func seenOnServer(h *harness, uid uint32) bool {
	return slices.ContainsFunc(h.imap.Messages("INBOX"), func(m imapserver.Message) bool {
		return m.UID == uid && slices.Contains(m.Flags, `\Seen`)
	})
}

// A large send holds up none of the owner's other changes: a mark-read queued while SMTP takes the
// message reaches the server before the send ends, whether the queue's next run or a sync sends it;
// and a sync never runs SMTP itself (it never holds the account's turn or a connection for it).
func TestALargeSendHoldsUpNoOtherChange(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"the queue", "a sync"} {
		t.Run(path, func(t *testing.T) {
			h := newHarness(t)
			h.imap.Deliver(mail("to read"), "INBOX")
			s := h.synced()
			inbox := h.rows(model.FolderInbox)[0]
			started, release := slowSend(h)
			sent := make(chan error, 1)
			go func() { sent <- s.RunActions(ctx()) }()
			wait.Recv(t, "the send to begin", started)
			h.enqueue(model.SetRead(inbox.ID, true))
			ran := make(chan error, 1)
			go func() {
				if path == "a sync" {
					ran <- s.SyncFolder(ctx(), inbox.Folder)
				} else {
					ran <- s.RunActions(ctx())
				}
			}()
			// The send is held until release, so a mark-read that waits for it never ends.
			must(t, wait.Recv(t, "the mark-read, which waited for the send", ran))
			if !seenOnServer(h, inbox.UID) {
				t.Error("the mark-read did not reach the server while the send went up")
			}
			release()
			must(t, <-sent)
			if len(h.smtp.Received()) != 1 || len(h.imap.Messages("Sent")) != 1 {
				t.Errorf("sent %d, filed %d", len(h.smtp.Received()), len(h.imap.Messages("Sent")))
			}
		})
	}
}

// A sync that finds a send queued sends it outside its turn and on no connection of its own: the
// change queued after the send reaches the server while SMTP still takes the message.
func TestASyncSendsOutsideItsTurn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("to read"), "INBOX")
	s := h.synced()
	inbox := h.rows(model.FolderInbox)[0]
	started, release := slowSend(h)
	h.enqueue(model.SetRead(inbox.ID, true))
	ran := make(chan error, 1)
	go func() { ran <- s.SyncFolder(ctx(), inbox.Folder) }()
	wait.Recv(t, "the sync to send", started)
	wait.Until(t, "the mark-read waited for SMTP", func() bool { return seenOnServer(h, inbox.UID) })
	b := s.brokerNow()
	b.mu.Lock()
	out := b.ownerOut + b.background
	b.mu.Unlock()
	if out != 0 {
		t.Errorf("%d IMAP connections held while SMTP takes the message", out)
	}
	// Held by the send, the turn would not come before the wait's limit.
	if s.lock.Acquire(wait.Context(t)) != nil {
		t.Error("the account's turn held while SMTP takes the message")
	} else {
		s.lock.Release()
	}
	release()
	must(t, <-ran)
	if len(h.smtp.Received()) != 1 || len(h.imap.Messages("Sent")) != 1 || len(h.pending()) != 0 {
		t.Errorf("sent %d, filed %d, pending %d", len(h.smtp.Received()), len(h.imap.Messages("Sent")), len(h.pending()))
	}
}

// A run of the queue that ends in an error after handing an upload to its lane stops the lane and
// waits for the upload under way: nothing gives the lane's connection back under it.
func TestARunEndingInAnErrorStopsItsUploadLane(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	sent := h.folder(model.FolderSent)
	ids, err := h.store.UpsertMessages(ctx(), sent.ID, []model.MessageRow{{
		Thread: "sent1@example.org", From: model.Address{Email: "jk@example.org"},
		To: []model.Address{{Email: "bo@example.org"}}, Subject: "Plans", Date: fixedNow, IsRead: true,
		InboxClass: model.InboxFocused, ThreadCount: 1, MessageIDHeader: "sent1@example.org",
	}})
	must(t, err)
	h.keepBody(nil, ids[0], draftData(t, "sent1@example.org"))
	h.enqueue(model.FileSent(ids[0]))
	h.imap.HoldAppends()
	defer h.imap.ReleaseAppends() // the upload goes on should a wait run out
	run, cancel := context.WithCancel(ctx())
	defer cancel()
	// The run's next read of the queue, once it has handed the upload to its lane, waits there
	// until the upload is under way, and then fails: the run's context has ended.
	var handed atomic.Bool
	reread, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.store.WatchGate(func(e store.GateEvent) {
		if e.Op != "pending" || e.Leave || !handed.Load() {
			return
		}
		once.Do(func() {
			close(reread)
			<-proceed
		})
	})
	t.Cleanup(func() { h.store.WatchGate(nil) })
	var lane *uploadLane
	ran := make(chan error, 1)
	go func() {
		_, err := runPending(run, h.store, h.account.ID, func() (*runner, error) {
			r, err := s.newRunner(run, nil, func() bool { return true })
			if err != nil {
				return nil, err
			}
			l, err := s.newRunner(ctx(), nil, func() bool { return true })
			if err != nil {
				return nil, err
			}
			r.lane = &uploadLane{r: l}
			lane = r.lane
			handed.Store(true)
			return r, nil
		})
		ran <- err
	}()
	func() {
		defer close(proceed)
		wait.Recv(t, "the run to read the queue again", reread)
		// The upload is under way: its APPEND reached the server, which holds it.
		wait.Until(t, "the APPEND to reach the server", func() bool { return countServed(h.imap.ServedCommands(), " APPEND ") > 0 })
		cancel()
	}()
	// The run, its ctx ended, stops its lane and waits there for the upload, still held.
	wait.Until(t, "the run to stop its upload lane", func() bool {
		lane.mu.Lock()
		defer lane.mu.Unlock()
		return lane.stopped
	})
	select {
	case err := <-ran:
		t.Fatalf("the run ended while its upload was under way: %v", err)
	default:
	}
	h.imap.ReleaseAppends()
	err = wait.Recv(t, "the run to end", ran)
	if err == nil {
		t.Fatal("the run did not end in an error")
	}
	if lane.idle() != nil {
		t.Error("the run ended with its upload lane still going")
	}
}

// Keywords changed on the server are kept as the sync of a new message keeps them: the keywords
// alone, never the system flags beside them (\Answered, \Draft).
func TestResyncKeepsKeywordsWithoutSystemFlags(t *testing.T) {
	t.Parallel()
	for _, o := range []resyncOffer{offerQResync, offerCondstoreOnly, "none"} {
		t.Run(string(o), func(t *testing.T) {
			h := newHarness(t)
			if o == "none" {
				h.imap.WithholdModSeq("INBOX")
			} else {
				h.offer(o)
			}
			uid := h.imap.Deliver(mail("a"), "INBOX")
			s := h.synced()
			side := h.side("INBOX")
			must(t, side.SetFlags(ctx(), []string{`\Answered`, `$Work`}, []uint32{uid}, true))
			side.Logout(ctx())
			must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
			if got := h.rows(model.FolderInbox)[0].Keywords; !slices.Equal(got, []string{"$Work"}) {
				t.Errorf("keywords %v, want [$Work]", got)
			}
		})
	}
}

// An owner's work that waits for the turn finds no room past the budget, but it does not stop an
// owner's action behind it that has room there: every waiter with room is served.
func TestAnOwnerWaiterWithRoomIsServedPastOneWithout(t *testing.T) {
	t.Parallel()
	srv := imapserver.Start(t, imapserver.Options{})
	b := brokerOn(t, srv, 2)
	sync, err := borrowed(t, b, RoleSync, "")
	must(t, err)
	first, err := borrowed(t, b, RoleOwner, "")
	must(t, err)
	second, err := borrowed(t, b, RoleOwner, "")
	must(t, err)
	defer first.Return(nil)
	defer second.Return(nil)
	turnWaiter := make(chan error, 1)
	go func() {
		l, err := b.borrow(ctx(), RoleOwner, "", awaitsTurn)
		if err == nil {
			defer l.Return(nil)
		}
		turnWaiter <- err
	}()
	wait.Until(t, "the work waiting for the turn never waited", func() bool { return b.waiting() == 1 })
	apartWaiter := make(chan error, 1)
	go func() {
		l, err := b.Borrow(ctx(), RoleOwner, "")
		if err == nil {
			defer l.Return(nil)
		}
		apartWaiter <- err
	}()
	wait.Until(t, "the owner's action never waited", func() bool { return b.waiting() == 2 })
	sync.Return(nil)
	// The waiter with no room stays waiting: an action behind it that waited for it would never
	// be served.
	must(t, wait.Recv(t, "the owner's action, which waited behind one with no room", apartWaiter))
}

// A message the server refuses to give, asked for alone after its set was refused, holds back none
// after it: each of the others is still asked for and kept.
func TestOneRefusedMessageHoldsBackNoOtherOfItsSet(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(4, 6000)
	s := h.synced()
	s.measured(4<<20, time.Second)
	rows := h.rows(model.FolderInbox)
	h.imap.RefuseBodyOf("INBOX", rows[1].UID, "NO The message cannot be read")
	var ids []model.MessageID
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	n, err := s.FetchAhead(ctx(), rows[0].Folder, ids, aheadAsk{Limit: 1 << 20})
	if err != nil {
		t.Fatalf("fetching ahead stopped at one refused message: %v", err)
	}
	if n != 3 || h.heldCount(rows[0].Folder) != 3 {
		t.Errorf("kept %d (held %d), want the 3 the server gives", n, h.heldCount(rows[0].Folder))
	}
}

// A sync selects its folder once and brings in every batch of new mail in that one selection.
func TestASyncSelectsItsFolderOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	for i := range 2*batch + 3 {
		h.imap.Deliver(mail("new "+string(rune('a'+i%26))), "INBOX")
	}
	h.imap.ForgetServedCommands()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	if n := len(h.rows(model.FolderInbox)); n != 2*batch+3 {
		t.Fatalf("%d rows", n)
	}
	if n := selectsOf(h.imap.ServedCommands(), "INBOX"); n != 1 {
		t.Errorf("the Inbox selected %d times in one sync", n)
	}
}

// A small message that came whole with its summary is kept at sync as fetching ahead would keep
// it, and so never in Junk or Trash, which fetching ahead does not hold: such mail waits for its
// open, unindexed.
func TestWholeAtSyncLeavesJunkAndTrash(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Junk", `\Junk`)
	h.imap.Deliver(msg{subject: "spam", body: "Buy now.", small: true}.bytes(), "Junk")
	h.imap.Deliver(msg{subject: "thrown", body: "Old news.", small: true}.bytes(), "Trash")
	h.imap.Deliver(msg{subject: "kept", body: "Hello.", small: true}.bytes(), "INBOX")
	s := h.synced()
	for _, kind := range []model.FolderKind{model.FolderJunk, model.FolderTrash} {
		must(t, s.SyncFolder(ctx(), h.folder(kind).ID))
		for _, r := range h.rows(kind) {
			if r.HasBody {
				t.Errorf("%s: %q kept whole at sync", kind, r.Subject)
			}
		}
	}
	if r := h.rows(model.FolderInbox); len(r) != 1 || !r[0].HasBody {
		t.Error("the Inbox's small message was not kept whole at sync")
	}
}

// What fetching ahead took of a Gmail account's daily allowance is kept in the store: an engine
// started again the same day goes on from it, not from nothing.
func TestTheDailyAllowanceOutlivesARestart(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	s := h.synced()
	first, _ := h.coordinator()
	if first.spend(h.account.ID, s, gmailAheadAllowance/2) {
		t.Fatal("half the allowance spent it")
	}
	again, _ := h.coordinator()
	if !again.wouldPass(h.account.ID, s, gmailAheadAllowance/2+1) {
		t.Error("a new engine forgot what was spent today")
	}
	if again.wouldPass(h.account.ID, s, gmailAheadAllowance/4) {
		t.Error("a new engine counts more than was spent")
	}
	if !again.spend(h.account.ID, s, gmailAheadAllowance/2) {
		t.Fatal("the whole allowance did not spend it")
	}
	last, _ := h.coordinator()
	if !last.allowanceSpent(h.account.ID, s) {
		t.Error("a new engine fetches ahead past a spent allowance")
	}
}

// A message admitted to a set and never told of (its folder refused) holds back no allowance: the
// next folder's messages are weighed against what is really spent.
func TestAFolderRefusedLeavesNothingReserved(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	for i := range 2 {
		h.imap.Deliver(beyondSample(msg{subject: "inb " + string(rune('a'+i)), date: daysAgo(float64(i + 1))}.bytes()), "INBOX")
		h.imap.Deliver(beyondSample(msg{subject: "out " + string(rune('a'+i)), date: daysAgo(float64(i + 1))}.bytes()), imapserver.GmailSentMail)
	}
	s := h.synced()
	sent := h.folder(model.FolderSent)
	must(t, s.SyncFolder(ctx(), sent.ID))
	size := h.rows(model.FolderInbox)[0].Size
	if size <= 0 || h.rowsIn(sent.ID)[0].Size != size {
		t.Fatalf("sizes %d, %d", size, h.rowsIn(sent.ID)[0].Size)
	}
	h.imap.Refuse("SELECT", "INBOX", "NO Not now", 0)
	c, _ := h.coordinator()
	today := fixedNow.UTC().Truncate(24 * time.Hour)
	// Room for two messages and a half.
	c.aheadSpent[h.account.ID] = daySpent{day: today, bytes: gmailAheadAllowance - int64(size)*5/2}
	c.prefetch(ctx(), s)
	if n := h.heldCount(sent.ID); n != 2 {
		t.Errorf("Sent holds %d bodies, want 2: the refused Inbox's messages held back the allowance", n)
	}
}

// pgpInvitation is an invitation whose text is inline OpenPGP: held as an invitation by its
// structure, encrypted by its text.
func pgpInvitation() []byte {
	lines := []string{"From: Org <org@example.org>", "To: jk@example.org", "Subject: Invitation: Sealed",
		"Date: Thu, 05 Nov 2026 10:00:00 +0000", "MIME-Version: 1.0", `Content-Type: multipart/alternative; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "",
		"-----BEGIN PGP MESSAGE-----", "", "hQEMA0xxxxxxxxxxAQf/example", "=abcd", "-----END PGP MESSAGE-----", "",
		"--b1", "Content-Type: text/calendar; charset=utf-8; method=REQUEST", "",
		"BEGIN:VCALENDAR", "VERSION:2.0", "METHOD:REQUEST", "BEGIN:VEVENT", "UID:sealed@example.org", "END:VEVENT", "END:VCALENDAR",
		"--b1--", ""}
	return beyondSample([]byte(strings.Join(lines, "\r\n")))
}

// The Inbox's new invitations fetched after its sync are background work: borrowed as a sync's,
// not the owner's, and kept closed as fetching ahead keeps a body (nothing decrypted for a message
// the owner has not opened).
func TestNewInvitationsAreFetchedAsBackgroundWork(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(pgpInvitation(), "INBOX")
	p := newFake(t)
	p.handlesAny = true
	s := h.syncerWith(protections(p))
	t.Cleanup(s.Retire)
	must(t, s.SyncFolders(ctx()))
	inbox := h.folder(model.FolderInbox).ID
	must(t, s.SyncFolder(ctx(), inbox))
	h.imap.ForgetServedCommands()
	h.imap.HoldBodies()
	done := make(chan error, 1)
	go func() { done <- s.FetchNewInvitations(ctx(), inbox) }()
	wait.Until(t, "the invitation's body was never asked for", func() bool { return countServed(h.imap.ServedCommands(), "BODY.PEEK[]") > 0 })
	_, background, owner, _ := s.brokerNow().counts()
	h.imap.ReleaseBodies()
	must(t, <-done)
	if owner != 0 || background != 1 {
		t.Errorf("fetched on %d of the owner's connections and %d background ones", owner, background)
	}
	if told := p.toldAccounts(); len(told) != 0 {
		t.Errorf("a protection was asked to open an invitation not opened: %v", told)
	}
	r := h.rows(model.FolderInbox)[0]
	if !r.HasBody || r.IsDecrypted {
		t.Errorf("the invitation held %+v, want its body closed", r)
	}
}

// The owner's work that takes the account's turn (loading older mail, counting a folder's messages
// before its delete) does not wait for fetching ahead's set to come down: fetching ahead holds the
// turn only around what it writes, never while it waits on the network.
func TestOwnersTurnDoesNotWaitForASlowSet(t *testing.T) {
	t.Parallel()
	for _, work := range []string{"load older", "a folder's messages"} {
		t.Run(work, func(t *testing.T) {
			h := newHarness(t)
			h.deliverMany(3, 6000)
			s := h.budgetSyncer(4)
			rows := h.rows(model.FolderInbox)
			h.imap.ForgetServedCommands()
			h.imap.HoldBodies()
			ahead := make(chan error, 1)
			go func() {
				_, err := s.FetchAhead(ctx(), rows[0].Folder, []model.MessageID{rows[0].ID, rows[1].ID}, aheadAsk{Limit: 1 << 20})
				ahead <- err
			}()
			wait.Until(t, "the set never reached the server", func() bool { return countServed(h.imap.ServedCommands(), "BODY.PEEK[]") > 0 })
			defer h.imap.ReleaseBodies()
			// The set is held: work that waited for it would never end.
			var err error
			wait.Returns(t, work+", which waited for fetching ahead's set", func() {
				if work == "load older" {
					_, err = s.Older(ctx(), rows[0].Folder, 1)
				} else {
					_, err = s.MessagesUnder(ctx(), "INBOX", "/")
				}
			})
			h.imap.ReleaseBodies()
			if err != nil {
				t.Errorf("%s waited for fetching ahead's set: %v", work, err)
			}
			must(t, <-ahead)
		})
	}
}

// Fetching ahead is one piece of work a folder across its batches: its total the folder's bodies to
// fetch, its done counted on, and its rate over the trailing minute shown once it has run that long.
func TestFetchingAheadIsOnePieceAFolderAcrossBatches(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	const n = 25
	var held []heldRow
	for i := range n {
		held = append(held, heldRow{kind: model.FolderInbox, uid: uint32(i + 1), days: float64(i+1) / 10})
	}
	ids := h.hold(held...)
	var mu sync.Mutex
	clock := fixedNow
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}
	board := activity.New(now, nil, nil)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Board = board })
	var seen []activity.Work
	s.answer = func(id model.MessageID) (int, error) {
		mu.Lock()
		clock = clock.Add(5 * time.Second)
		mu.Unlock()
		if id == ids[n-1] {
			// The oldest, last: every other was fetched before it.
			seen = board.Work(h.account.ID)
		}
		return 0, nil
	}
	c.prefetch(ctx(), s)
	i := slices.IndexFunc(seen, func(w activity.Work) bool { return w.Kind == activity.KindFetchAhead })
	if i < 0 {
		t.Fatalf("fetching ahead not on the board: %+v", seen)
	}
	if w := seen[i]; w.Done != n-1 || w.Total != n || w.PerMinute == 0 {
		t.Errorf("fetching ahead at %d of %d, %d a minute; want %d of %d and a rate", w.Done, w.Total, w.PerMinute, n-1, n)
	}
}

// A server that asks to wait (NO [UNAVAILABLE]) is told to the broker once: for a while sync and
// fetching ahead borrow nothing (ErrThrottled, the server not asked again), while the owner's opens
// go on.
func TestAServerAskingToWaitThrottlesTheBackground(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(2, 6000)
	s := h.budgetSyncer(4)
	rows := h.rows(model.FolderInbox)
	h.imap.Refuse("SELECT", "INBOX", "NO [UNAVAILABLE] Try again later", 1)
	if err := s.SyncFolder(ctx(), rows[0].Folder); !asksToWait(err) {
		t.Fatalf("the sync the server refused: %v", err)
	}
	h.imap.ForgetServedCommands()
	if err := s.SyncFolder(ctx(), rows[0].Folder); !errors.Is(err, ErrThrottled) {
		t.Errorf("a sync while the server asked to wait: %v", err)
	}
	if _, err := s.FetchAhead(ctx(), rows[0].Folder, []model.MessageID{rows[0].ID}, aheadAsk{Limit: 1 << 20}); !errors.Is(err, ErrThrottled) {
		t.Errorf("fetching ahead while the server asked to wait: %v", err)
	}
	if n := selectsOf(h.imap.ServedCommands(), "INBOX"); n != 0 {
		t.Errorf("the server was asked %d times while it asked to wait", n)
	}
	if _, err := s.TakeBody(ctx(), rows[1].ID); err != nil {
		t.Errorf("the owner's open while the server asked to wait: %v", err)
	}
}

// firstSelect is the folder the first SELECT (or EXAMINE) among served names, "" for none.
func firstSelect(served []string) string {
	for _, line := range served {
		upper := strings.ToUpper(line)
		if i := strings.Index(upper, " SELECT "); i >= 0 {
			return strings.Trim(strings.Fields(line[i+len(" SELECT "):])[0], `"`)
		}
	}
	return ""
}

// Waking up opens the owner's connection first, with the folder on screen selected, before the
// queue's replay and the watch open theirs: the first open after a wake pays one connection's setup
// and no queue.
func TestWakingOpensTheOwnersConnectionFirst(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	h.imap.Deliver(mail("to read"), "INBOX")
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	work := h.folderAt("Work")
	must(t, h.store.SetFolderSyncMode(ctx(), work.ID, ModeKept))
	c.Show(ctx(), work.ID)
	pause(t, c)
	h.enqueue(model.SetRead(h.rows(model.FolderInbox)[0].ID, true))
	h.imap.ForgetServedCommands()
	must(t, c.Resume(ctx()))
	wait.Until(t, "nothing selected after the wake", func() bool { return firstSelect(h.imap.ServedCommands()) != "" })
	if got := firstSelect(h.imap.ServedCommands()); !strings.EqualFold(got, "Work") {
		t.Errorf("the first folder selected after the wake is %q, want the one on screen: %q", got, h.imap.ServedCommands())
	}
}

// workOf is the account's work of kind on the board, false when none.
func workOf(b *activity.Board, a model.AccountID, k activity.Kind) (activity.Work, bool) {
	for _, w := range b.Work(a) {
		if w.Kind == k {
			return w, true
		}
	}
	return activity.Work{}, false
}

// A piece of work that waits for a connection says so: connection.
func TestWorkWaitingForAConnectionSaysSo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("one"), "INBOX")
	board := activity.New(time.Now, nil, nil)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Board = board; cfg.Budget = Budget{Total: 2} })
	c.RefreshAll(ctx())
	s, ok := c.current(ctx())[h.account.ID].(*Syncer)
	if !ok {
		t.Fatal("no IMAP syncer")
	}
	// Background work holds its whole share: the next sync waits for a connection.
	held, err := borrowed(t, s.brokerNow(), RoleWatch, "")
	must(t, err)
	done := make(chan error, 1)
	go func() { done <- c.syncFolder(ctx(), h.account.ID, s, h.folder(model.FolderInbox)) }()
	wait.Until(t, "the sync waiting for a connection said", func() bool {
		w, ok := workOf(board, h.account.ID, activity.KindSync)
		return ok && w.Waiting == activity.WaitConnection
	})
	held.Return(nil)
	must(t, <-done)
}

// Fetching ahead held off by the owner's settings says so while there is mail to fetch: setting.
func TestFetchingAheadHeldOffBySettingsSaysSo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	board := activity.New(time.Now, nil, nil)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Board = board })
	must(t, h.store.SetFetchAheadOn(ctx(), false))
	c.prefetch(ctx(), s)
	if w, ok := workOf(board, h.account.ID, activity.KindFetchAhead); !ok || w.Waiting != activity.WaitSetting {
		t.Errorf("fetching ahead turned off said %+v", board.Work(h.account.ID))
	}
	must(t, h.store.SetFetchAheadOn(ctx(), true))
	c.prefetch(ctx(), s)
	if w, ok := workOf(board, h.account.ID, activity.KindFetchAhead); ok {
		t.Errorf("fetching ahead turned on again still waits: %+v", w)
	}
}

// A search on the server in progress is work, not waiting: the ring shows it running.
func TestASearchInProgressIsRunning(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("Findable"), "INBOX")
	board := activity.New(time.Now, nil, nil)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Board = board })
	c.RefreshAll(ctx())
	h.imap.HoldSearches()
	defer h.imap.ReleaseSearches()
	done := make(chan struct{})
	go func() {
		_ = c.SearchServer(ctx(), query(t, "Findable"), 10, SearchWatch{})
		close(done)
	}()
	wait.Until(t, "the search never on the board", func() bool { _, ok := workOf(board, h.account.ID, activity.KindSearch); return ok })
	// The SEARCH is at the server, held: the search is in progress.
	wait.Until(t, "the search to reach the server", func() bool { return countServed(h.imap.ServedCommands(), " SEARCH ") > 0 })
	if w, ok := workOf(board, h.account.ID, activity.KindSearch); ok && w.Waiting != "" {
		t.Errorf("a search in progress said it waits: %+v", w)
	}
	h.imap.ReleaseSearches()
	wait.Recv(t, "the search", done)
}

// moreTextThenFile is a message whose structure and MIME read list its attachments differently: a
// second text part sent inline (an attachment to the MIME read, text to the structure's list)
// before a large file.
func moreTextThenFile() []byte {
	pdf := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("%PDF-1.4 synthetic "), 300_000/19+1)[:300_000])
	var lines []string
	for len(pdf) > 76 {
		lines, pdf = append(lines, pdf[:76]), pdf[76:]
	}
	return []byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: Report\r\nDate: " +
		daysAgo(1).Format("Mon, 02 Jan 2006 15:04:05 -0700") + "\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"b1\"\r\n\r\n" +
		"--b1\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nThe report.\r\n" +
		"--b1\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Disposition: inline\r\n\r\nMore text.\r\n" +
		"--b1\r\nContent-Type: application/pdf; name=\"report.pdf\"\r\nContent-Disposition: attachment; filename=\"report.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + strings.Join(append(lines, pdf), "\r\n") + "\r\n--b1--\r\n")
}

// An attachment's index is one thing however the message was shown: the file a message shown from
// its parts lists at an index is the file mail.attachment gives for it, and the message read whole
// lists it at the same index.
func TestAnAttachmentsIndexIsTheSameFromPartsAndWhole(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(moreTextThenFile(), "INBOX")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	id := h.rows(model.FolderInbox)[0].ID
	h.imap.HoldBodies()
	o := openedSoon(t, c, id)
	h.imap.ReleaseBodies()
	if !o.FromParts {
		t.Fatal("the message was not shown from its parts")
	}
	i := slices.IndexFunc(o.Parts, func(p Part) bool { return p.Name == "report.pdf" })
	if i < 0 {
		t.Fatalf("the parts list %+v", o.Parts)
	}
	part, data, err := c.Attachment(ctx(), id, i)
	must(t, err)
	if part.Name != "report.pdf" || !bytes.HasPrefix(data, []byte("%PDF")) {
		t.Errorf("index %d from the parts gave %q", i, part.Name)
	}
	whole, err := c.Open(ctx(), id)
	must(t, err)
	if whole.FromParts || i >= len(whole.Parts) || whole.Parts[i].Name != "report.pdf" {
		t.Errorf("read whole, index %d is %+v", i, whole.Parts)
	}
}

// A row that exists only here (a draft never saved to the server, moved out of Drafts before the
// account moved to JMAP) is never taken for gone by the move's match: only rows that were on the
// server and are no longer.
func TestAMoveMatchKeepsARowThatWasNeverOnTheServer(t *testing.T) {
	t.Parallel()
	m := newMoving(t)
	m.both("INBOX", "Inbox", msg{subject: "hello", id: "a@example.org"}.bytes(), daysAgo(1), "")
	m.both("Drafts", "Drafts", msg{subject: "kept draft", id: "d@example.org"}.bytes(), daysAgo(1), "")
	c, _ := m.coordinator()
	m.imapSynced(c)
	must(t, m.store.SetFolderSyncMode(ctx(), m.folder(model.FolderDrafts).ID, ModeKept))
	m.imapSynced(c)
	local := m.draft(0)
	m.enqueue(model.Move(local, model.FolderInbox))
	m.imap.Stop()
	m.decide(c)
	if m.via() != model.MailViaJMAP {
		t.Fatal("never moved to JMAP")
	}
	c.RefreshAll(ctx())
	if _, ok := m.message(local); !ok {
		t.Fatal("the match dropped a draft that was never on the server")
	}
}
