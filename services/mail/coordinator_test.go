// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/mail/writing"
)

// recorder takes the coordinator's events and its journal's sync notes.
type recorder struct {
	mu      sync.Mutex
	mail    []mailEvent
	folders []foldersEvent
	states  []string
	synced  []time.Time
	ahead   []model.MessageID
	gone    []model.AccountID
	notes   []string
}

// mailEvent is one Mail told.
type mailEvent struct {
	account                 model.AccountID
	folder                  model.FolderID
	added, changed, removed []model.MessageID
	threads                 []model.MessageID
	unread                  int
}

func (r *recorder) Mail(account model.AccountID, folder model.FolderID, added, changed, removed, threads []model.MessageID, unread int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mail = append(r.mail, mailEvent{account: account, folder: folder, added: added, changed: changed, removed: removed,
		threads: threads, unread: unread})
}

func (r *recorder) Sync(_ model.AccountID, state string, pending int, syncedAt time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.states = append(r.states, fmt.Sprintf("%s:%d", state, pending))
	r.synced = append(r.synced, syncedAt)
}

func (r *recorder) MailAhead(_ model.AccountID, _ model.FolderID, changed, _ []model.MessageID, _ int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ahead = append(r.ahead, changed...)
}

func (r *recorder) aheadTold() []model.MessageID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.ahead)
}

func (r *recorder) syncedTimes() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.synced)
}

func (r *recorder) Gone(account model.AccountID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gone = append(r.gone, account)
}

func (r *recorder) mailEvents() []mailEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.mail)
}

// added, changed and removed are every id told so in the folder, in order.
func (r *recorder) added(folder model.FolderID) []model.MessageID {
	return r.collect(folder, func(e mailEvent) []model.MessageID { return e.added })
}

func (r *recorder) changed(folder model.FolderID) []model.MessageID {
	return r.collect(folder, func(e mailEvent) []model.MessageID { return e.changed })
}

func (r *recorder) removed(folder model.FolderID) []model.MessageID {
	return r.collect(folder, func(e mailEvent) []model.MessageID { return e.removed })
}

func (r *recorder) collect(folder model.FolderID, part func(mailEvent) []model.MessageID) []model.MessageID {
	var out []model.MessageID
	for _, e := range r.mailEvents() {
		if e.folder == folder {
			out = append(out, part(e)...)
		}
	}
	return out
}

// unread is the folder's unread count as last told; -1 when nothing was.
func (r *recorder) unread(folder model.FolderID) int {
	n := -1
	for _, e := range r.mailEvents() {
		if e.folder == folder {
			n = e.unread
		}
	}
	return n
}

func (r *recorder) NoteSync(_ model.AccountID, kind, code string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notes = append(r.notes, kind+":"+code)
}

func (r *recorder) stateList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.states)
}

func (r *recorder) syncNotes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.notes)
}

// mailNotes counts the notes of the mail sync, leaving out the other areas' (fetching ahead notes
// a pass that goes through once a run).
func (r *recorder) mailNotes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, note := range r.notes {
		if strings.HasPrefix(note, AreaMail+":") {
			n++
		}
	}
	return n
}

// coordinator is a coordinator of the harness's store, not yet started; its long waits (the
// queue's delay, the polling) are an hour unless a test shortens them.
func (h *harness) coordinator(shape ...func(*CoordinatorConfig)) (*Coordinator, *recorder) {
	r := &recorder{}
	cfg := CoordinatorConfig{
		Store: h.store, Accounts: h.accounts, Events: r, Journal: h.journal, SyncJournal: r,
		Now: func() time.Time { return fixedNow }, ActionDelay: time.Hour, PollInterval: time.Hour,
	}
	for _, f := range shape {
		f(&cfg)
	}
	c := NewCoordinator(cfg)
	h.t.Cleanup(func() { c.Stop() })
	return c, r
}

// start starts c until the test ends, and fails the test when a goroutine of it outlives it.
func (h *harness) start(c *Coordinator) {
	h.t.Helper()
	run, cancel := context.WithCancel(context.Background())
	must(h.t, c.Start(run))
	h.t.Cleanup(func() {
		cancel()
		wait.Returns(h.t, "the coordinator's goroutines to end", c.Wait)
	})
}

func (h *harness) idling() {
	h.t.Helper()
	wait.Until(h.t, "an idling session", func() bool { return h.imap.IdlingSessions() > 0 })
}

// The plan's Step 1: mail delivered while the Inbox is watched reaches the store, and is told
// added to the Inbox, without a refresh (SyncTests.foregroundBringsNewMailWithoutARefresh).
func TestADeliveredMessageReachesTheStoreAndIsToldAddedWithinTheIdle(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, r := h.coordinator()
	h.start(c)
	h.idling()
	h.imap.Deliver(mail("pushed"), "INBOX")
	wait.Until(t, "the delivered message never reached the store", func() bool { return len(h.storedInbox()) == 1 })
	inbox := h.folder(model.FolderInbox).ID
	want := []model.MessageID{h.storedInbox()[0].ID}
	wait.Until(t, "added", func() bool { return slices.Equal(r.added(inbox), want) })
	if n := r.unread(inbox); n != 1 {
		t.Errorf("unread %d", n)
	}
}

// The plan's Step 1: a change queued before the daemon stopped reaches the server before Start
// returns, before any connection is accepted.
func TestAQueuedChangeFromBeforeARestartIsReplayedBeforeStartReturns(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("flag me"), "INBOX")
	h.synced().Disconnect()
	h.enqueue(model.SetFlagged(h.rows(model.FolderInbox)[0].ID, true))
	c, _ := h.coordinator()
	h.start(c)
	if flags := h.imap.Messages("INBOX")[0].Flags; !slices.Contains(flags, `\Flagged`) {
		t.Errorf("flags on the server when Start returned: %v", flags)
	}
	if n := len(h.pending()); n != 0 {
		t.Errorf("%d changes still queued", n)
	}
}

// The queue's replay before Start returns is bounded: accounts whose servers take the connection
// and never answer are replayed at once, and Start returns at the deadline, the rest left to the
// watches.
func TestTheReplayBeforeStartIsBounded(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("flag me"), "INBOX")
	second := h.account
	second.ID = model.NewAccountID()
	second.SortOrder = 1
	must(t, h.store.SaveAccount(ctx(), second))
	must(t, h.secrets.Set(accounts.PasswordKey(second.ID), model.NewSecret(imapserver.Password)))
	hole := blackhole(t)
	for _, a := range []model.Account{h.account, second} {
		s := NewSyncer(Config{Account: a, Store: h.store, Accounts: h.accounts, Now: func() time.Time { return fixedNow }})
		must(t, s.SyncFolders(ctx()))
		must(t, s.FetchInbox(ctx()))
		s.Retire()
		inbox := h.folderOf(a.ID, model.FolderInbox)
		index, err := h.store.FolderIndexRange(ctx(), inbox.ID, 1, math.MaxUint32, math.MaxInt)
		must(t, err)
		for _, id := range index {
			h.enqueue(model.SetFlagged(id, true))
		}
		at, _ := hole.Addr().(*net.TCPAddr)
		a.IMAP = model.Endpoint{Host: at.IP.String(), Port: uint16(at.Port), Security: a.IMAP.Security}
		must(t, h.store.SaveAccount(ctx(), a))
	}
	// A deadline already past: the servers never answer, so a replay that waited for them would
	// never let Start return.
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.ReplayDeadline = time.Nanosecond })
	wait.Returns(t, "Start, which waited for servers that never answer", func() { h.start(c) })
}

// blackhole is a listener that takes every connection and never says a word.
func blackhole(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	var mu sync.Mutex
	var held []net.Conn
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range held {
			_ = conn.Close()
		}
	})
	return l
}

// The plan's Step 1: an account removed stops its sync, its connections go, and none is opened
// for it afterwards.
func TestRemovingAnAccountStopsItsSyncWithNoConnectionAfterwards(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.PollInterval = 100 * time.Millisecond })
	h.start(c)
	h.idling()
	must(t, h.accounts.Remove(ctx(), h.account.ID))
	must(t, c.AccountsChanged(ctx()))
	wait.Until(t, "every session closed", func() bool { return h.imap.OpenSessions() == 0 })
	logins := h.imap.LoginAttempts()
	// What the poll does, run here: a refresh after the removal reaches the account no more.
	c.RefreshAll(ctx())
	if h.imap.LoginAttempts() != logins || h.imap.OpenSessions() != 0 {
		t.Errorf("a connection after the removal: %d logins, %d open", h.imap.LoginAttempts()-logins, h.imap.OpenSessions())
	}
	if _, ok := c.Syncer(h.account.ID); ok {
		t.Error("the removed account still has a syncer")
	}
}

// An account added while the daemon runs is synced and watched once the coordinator hears of it.
func TestANewAccountIsPickedUp(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	must(t, h.store.RemoveAccount(ctx(), h.account.ID))
	c, _ := h.coordinator()
	h.start(c)
	must(t, h.store.SaveAccount(ctx(), h.account))
	must(t, c.AccountsChanged(ctx()))
	h.idling()
	h.imap.Deliver(mail("for the new account"), "INBOX")
	wait.Until(t, "the new account's mail never came", func() bool { return len(h.storedInbox()) == 1 })
}

// The other folders are polled while the Inbox is watched.
func TestTheOtherFoldersArePolled(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.PollInterval = 200 * time.Millisecond })
	h.start(c)
	h.idling()
	h.imap.Deliver(msg{subject: "sent elsewhere", from: "jk@example.org"}.bytes(), "Sent")
	wait.Until(t, "Sent was never polled", func() bool { return len(h.storedIn(model.FolderSent)) == 1 })
}

// Mail there before the first look at a folder is not told as added; what comes after is, once.
func TestMailAlreadyThereIsNotToldAsNew(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("old news"), "INBOX")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	c.RefreshAll(ctx())
	inbox := h.folder(model.FolderInbox).ID
	if got := r.added(inbox); len(got) != 0 {
		t.Fatalf("added %v for mail that was there", got)
	}
	old := h.rows(model.FolderInbox)[0].ID
	h.imap.Deliver(mail("one"), "INBOX")
	h.imap.Deliver(mail("two"), "INBOX", `\Seen`)
	h.imap.Deliver(mail("three"), "INBOX")
	c.RefreshAll(ctx())
	c.RefreshShown(ctx(), AllInboxes())
	var want []model.MessageID
	for _, row := range h.rows(model.FolderInbox) {
		if row.ID != old {
			want = append(want, row.ID)
		}
	}
	got := r.added(inbox)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("added %v, want the three new once: %v", got, want)
	}
	if n := r.unread(inbox); n != 3 {
		t.Errorf("unread %d, want the old and the two unread", n)
	}
}

// The state is told when it changes: a turn is syncing and then where it left the account, and
// a state told again the same is not told twice.
func TestTheSyncStateIsToldWhenItChanges(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	c.record(ctx(), h.account.ID, nil)
	must(t, h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("wrong")))
	// The kept connection is signed in already: the next one is refused.
	s, _ := c.Syncer(h.account.ID)
	s.Disconnect()
	c.RefreshAll(ctx())
	c.record(ctx(), h.account.ID, &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindAuthenticationFailed}})
	want := []string{"syncing:0", "synced:0", "syncing:0", "sign_in_needed:0"}
	if got := r.stateList(); !slices.Equal(got, want) {
		t.Errorf("states %v, want %v", got, want)
	}
}

// Each sync state carries when the account's last sync with the server ended: none before the
// first, and a failure after it keeps the last one that worked.
func TestTheSyncStateCarriesWhenTheLastSyncEnded(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	c.record(ctx(), h.account.ID, nil)
	c.RefreshAll(ctx())
	c.record(ctx(), h.account.ID, &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindAuthenticationFailed}})
	got := r.syncedTimes()
	if len(got) < 4 {
		t.Fatalf("%d states told: %v", len(got), r.stateList())
	}
	if !got[0].IsZero() {
		t.Errorf("synced at %v before the first sync ended", got[0])
	}
	for i, at := range got[1:] {
		if !at.Equal(fixedNow) {
			t.Errorf("state %d (%s) synced at %v, want %v", i+1, r.stateList()[i+1], at, fixedNow)
		}
	}
}

// Each failure leaves the account in the state protocol.md names for it.
func TestFailuresAreToldAsTheirStates(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, r := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	id := h.account.ID
	for _, step := range []struct {
		err  error
		want string
	}{
		{nil, "synced"},
		{ErrNoPassword, "sign_in_needed"},
		{ErrNeedsSignIn, "sign_in_needed"},
		{&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindAuthenticationFailed}}, "sign_in_needed"},
		{&SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindAuthenticationFailed, Code: 535}}, "sign_in_needed"},
		{&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo}}, "error"},
		{&SyncError{Kind: KindStore}, "error"},
		{&SyncError{Kind: KindSecrets}, "error"},
		// A send refused for good, and a change given up, are not the account's: its server answered.
		{&SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindRejected, Code: 550}}, "synced"},
		{ErrActionAbandoned, "synced"},
		// The first unreachable in a row is passed over: the state before it is told again.
		{netErr(), "synced"},
		{smtpUnreachable(), "offline"},
		{ErrNoPassword, "sign_in_needed"},
		{netErr(), "sign_in_needed"},
		{netErr(), "offline"},
	} {
		c.begin(ctx(), id)
		c.record(ctx(), id, step.err)
		got := r.stateList()
		if last := got[len(got)-1]; last != step.want+":0" {
			t.Errorf("%v: told %s, want %s", step.err, last, step.want)
		}
	}
	// A cancelled turn tells nothing, not even the state before it.
	before := len(r.stateList())
	c.record(ctx(), id, ErrCancelled)
	if n := len(r.stateList()); n != before {
		t.Errorf("a cancelled turn told %v", r.stateList()[before:])
	}
}

// An account is told synced only when no turn of it runs: a turn that ends beside another leaves
// it syncing. A turn whose ctx ended tells nothing, but ends all the same.
func TestAnAccountIsToldSyncedOnlyWhenNoTurnRuns(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, r := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	id := h.account.ID
	last := func() string {
		states := r.stateList()
		if len(states) == 0 {
			return ""
		}
		return states[len(states)-1]
	}
	c.begin(ctx(), id)
	c.begin(ctx(), id)
	c.record(ctx(), id, nil)
	if got := last(); got != "syncing:0" {
		t.Errorf("one of two turns ended: told %s, want syncing:0", got)
	}
	c.record(ctx(), id, nil)
	if got := last(); got != "synced:0" {
		t.Errorf("both turns ended: told %s, want synced:0", got)
	}
	ended, cancel := context.WithCancel(ctx())
	cancel()
	c.begin(ctx(), id)
	c.begin(ended, id)
	c.record(ended, id, nil)
	c.record(ctx(), id, &SyncError{Kind: KindStore})
	if got := last(); got != "error:0" {
		t.Errorf("after a turn whose ctx ended: told %s, want error:0", got)
	}
}

// The queue's length is told as it changes: when a change is queued, and after it is sent.
func TestPendingIsToldAsTheQueueChanges(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("flag me"), "INBOX")
	c, r := h.coordinator(func(cfg *CoordinatorConfig) { cfg.ActionDelay = 100 * time.Millisecond })
	c.RefreshAll(ctx())
	h.start(c)
	h.idling()
	// The start's refresh and the watch's first sync are both noted (beside the refresh above), and
	// the account told synced once neither runs.
	wait.Until(t, "the start never settled: states", func() bool {
		states := r.stateList()
		return r.mailNotes() == 3 && states[len(states)-1] == "synced:0"
	})
	id := h.rows(model.FolderInbox)[0].ID
	told := len(r.stateList())
	if _, err := c.Queue().Do(ctx(), model.SetFlagged(id, true)); err != nil {
		t.Fatal(err)
	}
	wait.Until(t, "states", func() bool { return len(h.pending()) == 0 && slices.Contains(r.stateList()[told:], "synced:0") })
	// Queued: told at once, in the state the account is in. Sent by the cue: told again with
	// nothing pending.
	got := r.stateList()[told:]
	if !strings.HasSuffix(got[0], ":1") || got[len(got)-1] != "synced:0" {
		t.Errorf("states %v", got)
	}
}

// An IDLE that runs its time with nothing queued is no turn: nothing is told.
func TestAnIdleThatEndsWithNothingQueuedTellsNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	timers := &idleTimers{}
	c, r := h.coordinator(func(cfg *CoordinatorConfig) { cfg.IdleTimeout, cfg.idleTimer = time.Hour, timers.afterFunc })
	h.start(c)
	h.idling()
	// The start's refresh and the watch's first sync, which may end in either order, both noted
	// and the account told synced once neither runs.
	wait.Until(t, "the start to settle", func() bool {
		states := r.stateList()
		return r.mailNotes() == 2 && len(states) > 0 && states[len(states)-1] == "synced:0"
	})
	told := len(r.stateList())
	// Three IDLEs that ran their time: the watch went on past each (a turn told would come before
	// the next IDLE).
	idles := countServed(h.imap.ServedCommands(), " IDLE")
	for range 3 {
		timers.next(t, time.Hour).fire()
	}
	wait.Until(t, "three more IDLEs", func() bool { return countServed(h.imap.ServedCommands(), " IDLE") >= idles+3 })
	if got := r.stateList()[told:]; len(got) != 0 {
		t.Errorf("told %v across idles with nothing queued", got)
	}
}

// The owner's changes are told as what they did to the folders here: a flag changes the message
// where it is, a move takes it from one folder to the other, a delete in Trash takes it away.
func TestTheOwnersChangesAreToldByFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("a"), "INBOX")
	h.imap.Deliver(mail("b"), "INBOX")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	inbox, trash := h.folder(model.FolderInbox).ID, h.folder(model.FolderTrash).ID
	rows := h.rows(model.FolderInbox)
	q := c.Queue()
	_, err := q.Do(ctx(), model.SetRead(rows[0].ID, true))
	must(t, err)
	if got := r.changed(inbox); !slices.Equal(got, []model.MessageID{rows[0].ID}) || r.unread(inbox) != 1 {
		t.Errorf("changed %v, unread %d", got, r.unread(inbox))
	}
	_, err = q.Do(ctx(), model.Delete(rows[1].ID))
	must(t, err)
	if got := r.removed(inbox); !slices.Equal(got, []model.MessageID{rows[1].ID}) || r.unread(inbox) != 0 {
		t.Errorf("removed from the Inbox %v, unread %d", got, r.unread(inbox))
	}
	if got := r.added(trash); !slices.Equal(got, []model.MessageID{rows[1].ID}) || r.unread(trash) != 1 {
		t.Errorf("added to Trash %v, unread %d", got, r.unread(trash))
	}
	_, err = q.Do(ctx(), model.Delete(rows[1].ID))
	must(t, err)
	if got := r.removed(trash); !slices.Equal(got, []model.MessageID{rows[1].ID}) || r.unread(trash) != 0 {
		t.Errorf("removed from Trash %v, unread %d", got, r.unread(trash))
	}
	// Nothing to do is nothing told.
	before := len(r.mailEvents())
	_, err = q.Do(ctx(), model.Move(rows[0].ID, model.FolderInbox))
	must(t, err)
	if n := len(r.mailEvents()); n != before {
		t.Errorf("a move to where it is told %v", r.mailEvents()[before:])
	}
}

// What another client did on the server is told when a sync brings it: a flag set is a change, a
// message expunged a removal.
func TestTheServersChangesAreToldByFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("a"), "INBOX")
	h.imap.Deliver(mail("b"), "INBOX")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	inbox := h.folder(model.FolderInbox).ID
	rows := h.rows(model.FolderInbox)
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Seen`}, []uint32{rows[0].UID}, true))
	must(t, side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{rows[1].UID}, true))
	must(t, side.Expunge(ctx(), []uint32{rows[1].UID}))
	c.RefreshShown(ctx(), AllInboxes())
	if got := r.changed(inbox); !slices.Equal(got, []model.MessageID{rows[0].ID}) {
		t.Errorf("changed %v", got)
	}
	if got := r.removed(inbox); !slices.Equal(got, []model.MessageID{rows[1].ID}) {
		t.Errorf("removed %v", got)
	}
	if n := r.unread(inbox); n != 0 {
		t.Errorf("unread %d", n)
	}
}

// A folder the server renumbered tells everything held as removed, and what it holds again is
// not added: it was there to be seen.
func TestARenumberedFolderIsToldRemovedAndNotAdded(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("a"), "INBOX")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	inbox := h.folder(model.FolderInbox).ID
	held := h.rows(model.FolderInbox)[0].ID
	h.imap.SetUIDValidity("INBOX", 4242)
	c.RefreshShown(ctx(), AllInboxes())
	if got := r.removed(inbox); !slices.Equal(got, []model.MessageID{held}) {
		t.Errorf("removed %v", got)
	}
	if got := r.added(inbox); len(got) != 0 {
		t.Errorf("added %v", got)
	}
	h.imap.Deliver(mail("b"), "INBOX")
	c.RefreshShown(ctx(), AllInboxes())
	if got := r.added(inbox); len(got) != 1 {
		t.Errorf("added %v after the renumbered folder was looked at", got)
	}
}

// A removed account is told gone.
func TestARemovedAccountIsToldGone(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	must(t, h.store.RemoveAccount(ctx(), h.account.ID))
	must(t, c.AccountsChanged(ctx()))
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Equal(r.gone, []model.AccountID{h.account.ID}) {
		t.Errorf("gone %v", r.gone)
	}
}

// An account of a provider this build does not carry is kept, and never synced.
func TestAnAccountOfAProviderNotCarriedIsNotSynced(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	other := h.account
	other.ID = model.NewAccountID()
	other.Provider = "elsewhere"
	must(t, h.store.SaveAccount(ctx(), other))
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	if _, ok := c.Syncer(other.ID); ok {
		t.Error("a syncer for a provider not carried")
	}
	if logins := h.imap.LoginAttempts(); logins == 0 || h.imap.PeakSignedIn() > 1 {
		t.Errorf("%d logins, %d at once", logins, h.imap.PeakSignedIn())
	}
}

// After Stop no goroutine of the coordinator is left, and its connections are closed.
func TestStoppingLeavesNoGoroutineAndNoConnection(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	before := runtime.NumGoroutine()
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) {
		cfg.PollInterval = 50 * time.Millisecond
		cfg.ActionDelay = time.Millisecond
	})
	run, cancel := context.WithCancel(context.Background())
	must(t, c.Start(run))
	h.idling()
	c.Changed(h.account.ID)
	cancel()
	c.Wait()
	wait.Until(t, "every session closed after the stop", func() bool { return h.imap.OpenSessions() == 0 })
	wait.Until(t, "the goroutines to come back to as many as before", func() bool { return runtime.NumGoroutine() <= before })
}

// SyncTests.coordinatorRefreshesEveryAccountAndRecordsErrors
func TestRefreshAllRefreshesEveryAccountAndRecordsErrors(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("for the coordinator"), "INBOX")
	h.imap.Deliver(msg{subject: "sent", from: "jk@example.org"}.bytes(), "Sent")
	broken := model.NewAccount(model.NewAccountID(), "np@example.org", h.account.IMAP, h.account.SMTP)
	broken.SortOrder = 1
	must(t, h.store.SaveAccount(ctx(), broken))
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	if got := subjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"for the coordinator"}) {
		t.Errorf("inbox %v", got)
	}
	if got := subjects(h.rows(model.FolderSent)); !slices.Equal(got, []string{"sent"}) {
		t.Errorf("sent %v", got)
	}
	if err := c.LastError(broken.ID); !errors.Is(err, ErrNoPassword) {
		t.Errorf("the broken account's error: %v", err)
	}
	if err := c.LastError(h.account.ID); err != nil {
		t.Errorf("the good account's error: %v", err)
	}
	row := h.rows(model.FolderInbox)[0]
	must(t, c.FetchBody(ctx(), row.ID))
	if r, _ := h.message(row.ID); !r.HasBody {
		t.Error("no body")
	}
}

// SyncTests.replacingASyncerMidSendSendsOnce: a change of the account's settings while its
// message is being taken gets the account a new syncer, which does not send it again.
func TestTheCoordinatorReplacingASyncerMidSendSendsOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	old, _ := c.Syncer(h.account.ID)
	taking := newGate(t)
	h.smtp.OnAccepted(func([]byte) { taking.pass() })
	h.enqueue(model.Send(h.draft(0)))
	first := make(chan struct{})
	go func() {
		c.RefreshAll(ctx())
		close(first)
	}()
	taking.whenReached(t, "the message to be taken")
	changed := h.account
	changed.Email = "JK@example.org"
	must(t, h.store.SaveAccount(ctx(), changed))
	second := make(chan struct{})
	go func() {
		c.RefreshAll(ctx())
		close(second)
	}()
	wait.Until(t, "the account's new syncer", func() bool { s, _ := c.Syncer(h.account.ID); return s != old })
	taking.open()
	wait.Recv(t, "the first refresh", first)
	wait.Recv(t, "the second refresh", second)
	c.RefreshAll(ctx())
	if n := len(h.smtp.Received()); n != 1 || len(h.pending()) != 0 {
		t.Errorf("%d received, %d queued", n, len(h.pending()))
	}
}

// SyncTests.replacingASyncerDoesNotWaitForADeadIdle
func TestReplacingASyncerDoesNotWaitForADeadIdle(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	// The server goes silent: it will never answer the DONE that ends the IDLE.
	h.imap.StopAnswering()
	changed := h.account
	changed.Email = "JK@example.org"
	must(t, h.store.SaveAccount(ctx(), changed))
	returned := make(chan struct{})
	go func() {
		_ = c.AccountsChanged(ctx())
		close(returned)
	}()
	wait.Recv(t, "AccountsChanged, which waited for the dead IDLE", returned)
	h.imap.Stop()
}

// A syncer replaced outside AccountsChanged (a refresh finds the account's user changed) has its
// Inbox watched at once: mail delivered then comes without a refresh.
func TestAReplacedSyncersInboxIsWatched(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	h.start(c)
	h.idling()
	old, _ := c.Syncer(h.account.ID)
	changed := h.account
	changed.Email = "JK@example.org"
	must(t, h.store.SaveAccount(ctx(), changed))
	c.RefreshShown(ctx(), AllInboxes())
	if s, _ := c.Syncer(h.account.ID); s == old {
		t.Fatal("the syncer was not replaced")
	}
	h.imap.Deliver(mail("for the new syncer"), "INBOX")
	wait.Until(t, "the new syncer's Inbox was never watched", func() bool { return len(h.storedInbox()) == 1 })
}

// SyncTests.displayNameChangeKeepsTheConnectionsAndSignsNewMail
func TestADisplayNameChangeKeepsTheConnectionsAndSignsNewMail(t *testing.T) {
	h := newHarness(t)
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	told, notes := len(r.stateList()), r.mailNotes()
	h.start(c)
	h.idling()
	// The start's own refresh (the poll's first) and the watch's first sync run behind the test:
	// both end first (each notes its mail sync, and the account is told synced once neither runs),
	// or their logins, their send of the queue and the old name would be counted as this test's.
	wait.Until(t, "the start's refresh and the watch's first sync to end", func() bool {
		states := r.stateList()
		return r.mailNotes() == notes+2 && len(states) > told && states[len(states)-1] == StateSynced+":0"
	})
	logins := h.imap.LoginAttempts()
	renamed := h.account
	renamed.DisplayName = "Göran E"
	must(t, h.store.SaveAccount(ctx(), renamed))
	h.enqueue(model.Send(h.draft(0)))
	c.RefreshAll(ctx())
	if got := h.imap.LoginAttempts(); got != logins {
		t.Errorf("%d new logins", got-logins)
	}
	sent := h.smtp.Received()
	if len(sent) != 1 {
		t.Fatalf("%d sent", len(sent))
	}
	if from := headers(t, sent[0].Data).From; len(from) != 1 || from[0].Name != "Göran E" {
		t.Errorf("from %+v", from)
	}
}

// PullRefreshTests.aPullOnAllInboxesBringsTheInboxAndNoOtherFolder
func TestAPullOnAllInboxesBringsTheInboxAndNoOtherFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	h.imap.Deliver(mail("new in the Inbox"), "INBOX")
	h.imap.Deliver(msg{subject: "new in Sent", from: "jk@example.org"}.bytes(), "Sent")
	c.RefreshShown(ctx(), AllInboxes())
	if got := subjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"new in the Inbox"}) {
		t.Errorf("inbox %v", got)
	}
	if got := h.rows(model.FolderSent); len(got) != 0 {
		t.Errorf("sent %v", subjects(got))
	}
	if err := c.LastError(h.account.ID); err != nil {
		t.Error(err)
	}
}

// PullRefreshTests.aPullOnAFolderBringsThatFolder
func TestAPullOnAFolderBringsThatFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	h.imap.Deliver(mail("new in the Inbox"), "INBOX")
	h.imap.Deliver(msg{subject: "new in Sent", from: "jk@example.org"}.bytes(), "Sent")
	c.RefreshShown(ctx(), InFolder(h.folder(model.FolderSent).ID))
	if got := subjects(h.rows(model.FolderSent)); !slices.Equal(got, []string{"new in Sent"}) {
		t.Errorf("sent %v", got)
	}
	if got := h.rows(model.FolderInbox); len(got) != 0 {
		t.Errorf("inbox %v", subjects(got))
	}
}

// PullRefreshTests.aPullRecordsAnAccountThatFails
func TestAPullRecordsAnAccountThatFails(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	first, _ := h.coordinator()
	first.RefreshAll(ctx())
	must(t, h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("wrong")))
	c, _ := h.coordinator()
	c.RefreshShown(ctx(), AllInboxes())
	if err := c.LastError(h.account.ID); asSync(err).Code() != "imap.authentication_failed" {
		t.Errorf("recorded %v", err)
	}
}

// OlderMailCoordinatorTests.everyAccountsInboxIsPagedForAllAccounts
func TestEveryAccountsInboxIsPagedForAllAccounts(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "old", date: daysAgo(150)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "old sent", date: daysAgo(150)}.bytes(), "Sent")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	if got := h.rows(model.FolderInbox); len(got) != 0 {
		t.Fatalf("inbox %v", subjects(got))
	}
	if more := c.FetchOlder(ctx(), AllInboxes(), 10); more != OlderNoneLeft {
		t.Errorf("all inboxes: %v", more)
	}
	if got := subjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"old"}) {
		t.Errorf("inbox %v", got)
	}
	if got := h.rows(model.FolderSent); len(got) != 0 {
		t.Errorf("only the Inboxes are in that list: sent %v", subjects(got))
	}
	if more := c.FetchOlder(ctx(), InFolder(h.folder(model.FolderSent).ID), 10); more != OlderNoneLeft {
		t.Errorf("sent: %v", more)
	}
	if got := subjects(h.rows(model.FolderSent)); !slices.Equal(got, []string{"old sent"}) {
		t.Errorf("sent %v", got)
	}
}

// OlderMailCoordinatorTests.anAccountWithNoPasswordFailsRatherThanHavingMore
func TestAnAccountWithNoPasswordFailsRatherThanHavingMore(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "old", date: daysAgo(150)}.bytes(), "INBOX")
	first, _ := h.coordinator()
	first.RefreshAll(ctx())
	// The password is gone since.
	h.accounts = &accounts.Service{Store: h.store, Secrets: &fake.Secrets{}, Providers: h.accounts.Providers}
	c, _ := h.coordinator()
	if more := c.FetchOlder(ctx(), AllInboxes(), 10); more != OlderFailed {
		t.Errorf("got %v", more)
	}
	if err := c.LastError(h.account.ID); !errors.Is(err, ErrNoPassword) {
		t.Errorf("recorded %v", err)
	}
}

// LockTests.aCancelledRefreshKeepsTheEarlierError
func TestACancelledRefreshKeepsTheEarlierError(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("New"), "INBOX")
	c, _ := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	c.record(ctx(), h.account.ID, ErrNoPassword)
	login := newGate(t)
	h.imap.OnLogin(login.pass)
	run, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.RefreshAll(run)
		close(done)
	}()
	login.whenReached(t, "the refresh's login")
	cancel()
	wait.Recv(t, "the cancelled refresh, which waited for its login", done)
	if err := c.LastError(h.account.ID); !errors.Is(err, ErrNoPassword) {
		t.Errorf("recorded %v", err)
	}
}

// LockTests.aRefreshCancelledWhileWaitingRecordsNothing
func TestARefreshCancelledWhileWaitingRecordsNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("Slow"), "INBOX")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	c.record(ctx(), h.account.ID, ErrNoPassword)
	// Something holds the account's turn (a run of its queue does), so the refresh waits for it.
	turn := c.cfg.Locks.For(h.account.ID)
	must(t, turn.Acquire(ctx()))
	defer turn.Release()
	run, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.RefreshAll(run)
		close(done)
	}()
	wait.Until(t, "the refresh to wait for the account's turn", func() bool { return turn.Waiting() == 1 })
	cancel()
	// The turn is still held: the cancelled refresh ends without it.
	wait.Recv(t, "the cancelled refresh, which waited for the account's turn", done)
	if err := c.LastError(h.account.ID); !errors.Is(err, ErrNoPassword) {
		t.Errorf("recorded %v", err)
	}
}

func netErr() error {
	return &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet, Net: lineconn.ErrTimeout}}
}

// LockTests.oneFailureToReachTheServerIsNotShown
func TestOneFailureToReachTheServerIsNotShown(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	id := h.account.ID
	c, _ := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	c.record(ctx(), id, netErr())
	if err := c.LastError(id); err != nil {
		t.Errorf("first unreachable shown: %v", err)
	}
	c.record(ctx(), id, smtpUnreachable())
	if err := c.LastError(id); err == nil {
		t.Error("the second unreachable in a row is not shown")
	}
	c.record(ctx(), id, nil)
	c.record(ctx(), id, netErr())
	if err := c.LastError(id); err != nil {
		t.Errorf("first unreachable after a success shown: %v", err)
	}
	c.record(ctx(), id, nil)
	c.record(ctx(), id, ErrNoPassword)
	c.record(ctx(), id, netErr())
	if err := c.LastError(id); !errors.Is(err, ErrNoPassword) {
		t.Errorf("one unreachable hid what was: %v", err)
	}
}

// LockTests.aWatcherThatIsIdlingClearsTheEarlierError
func TestAWatcherThatIsIdlingClearsTheEarlierError(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	c.record(ctx(), h.account.ID, netErr())
	c.record(ctx(), h.account.ID, netErr())
	if c.LastError(h.account.ID) == nil {
		t.Fatal("not recorded")
	}
	h.start(c)
	h.idling()
	wait.Until(t, "the earlier error stays while idling", func() bool { return c.LastError(h.account.ID) == nil })
}

// LockTests.reconnectsWaitLongerEachTimeUpToTheCap: here 400 ms, then 800 ms and no longer. Each
// wait is the watch's after its server could not be reached, ended by the test, and the next try
// follows it. (A refused sign-in is not tried again at all: signin_hold_test.go.)
func TestReconnectsWaitLongerEachTimeUpToTheCap(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Stop()
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) {
		cfg.BackoffMin, cfg.BackoffMax = 400*time.Millisecond, 800*time.Millisecond
	})
	asked := make(chan time.Duration, 16)
	ends := make(chan time.Time)
	c.backoff = func(d time.Duration) <-chan time.Time {
		asked <- d
		return ends
	}
	h.start(c)
	var waits []time.Duration
	for range 4 {
		// Each wait follows a try that failed; ending it brings the next try, and its wait.
		waits = append(waits, wait.Recv(t, "the watch's wait after a failure", asked))
		ends <- time.Time{}
	}
	c.Stop()
	if want := []time.Duration{400 * time.Millisecond, 800 * time.Millisecond, 800 * time.Millisecond, 800 * time.Millisecond}; !slices.Equal(waits, want) {
		t.Errorf("waits %v, want %v: twice as long each time, capped at 800 ms", waits, want)
	}
}

// DovecotLimitsSyncTests in the coordinator's form: a day's use (refreshes, the watch, a search,
// the connection changed three times) stays well within Dovecot's ten connections.
func TestTheCoordinatorStaysWellUnderTheConnectionLimit(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.KeepDovecotLimits(0, 0)
	for i := range 30 {
		h.imap.Deliver(mail("Mail "+string(rune('A'+i))), "INBOX")
	}
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Budget = PhoneBudget })
	c.RefreshAll(ctx())
	h.start(c)
	h.idling()
	_ = c.SearchServer(ctx(), query(t, "Mail"), 50, SearchWatch{})
	for i := range 3 {
		changed := h.account
		changed.Email = []string{"JK@example.org", "jk@example.org", "Jk@example.org"}[i]
		must(t, h.store.SaveAccount(ctx(), changed))
		must(t, c.AccountsChanged(ctx()))
		h.idling()
		c.RefreshAll(ctx())
	}
	c.Stop()
	if n := h.imap.LimitRefusals(); n != 0 {
		t.Errorf("%d refused for the limit", n)
	}
	if n := h.imap.PeakSignedIn(); n > 3 {
		t.Errorf("peak %d signed in", n)
	}
}

// An account whose connection changes while its old syncer's work still holds connections (a
// slow sync and a slow search) stays within its budget: the new syncer counts the old one's
// connections until they are let go, as a disconnect's broker counts the one it replaced.
func TestAnAccountChangedWhileItsWorkRunsStaysWithinItsBudget(t *testing.T) {
	h := newHarness(t)
	h.imap.KeepDovecotLimits(0, 0)
	for i := range 5 {
		h.imap.Deliver(mail("Mail "+string(rune('A'+i))), "INBOX")
	}
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Budget = DaemonBudget })
	c.RefreshAll(ctx())
	h.start(c)
	h.idling()
	// Held, not delayed, and in every folder: the search asks its folders over two connections,
	// which may reach the server seconds apart on a busy machine, in either order.
	h.imap.HoldSearches()
	var work sync.WaitGroup
	slow := func() {
		work.Go(func() { c.RefreshAll(ctx()) })
		work.Go(func() { _ = c.SearchServer(ctx(), query(t, "Mail"), 50, SearchWatch{}) })
	}
	slow()
	func() {
		defer func() {
			if t.Failed() {
				h.imap.ReleaseSearches()
			}
		}()
		wait.Until(t, "the old syncer's work to hold two connections at once", func() bool { return h.imap.PeakSearching() >= 2 })
	}()
	changed := h.account
	changed.Email = "JK@example.org"
	must(t, h.store.SaveAccount(ctx(), changed))
	must(t, c.AccountsChanged(ctx()))
	before := h.imap.PeakSearching()
	slow()
	// The new syncer's work runs while the old one's still holds its connections: its search has
	// reached the server, or stands in line for a connection.
	func() {
		defer func() {
			if t.Failed() {
				h.imap.ReleaseSearches()
			}
		}()
		wait.Until(t, "the new syncer's work to ask for its connections", func() bool {
			s, ok := c.Syncer(h.account.ID)
			if !ok {
				return false
			}
			b := s.(*Syncer).brokerNow()
			return h.imap.PeakSearching() > before || b != nil && b.waiting() > 0
		})
	}()
	h.imap.ReleaseSearches()
	work.Wait()
	c.Stop()
	if n := h.imap.PeakSignedIn(); n > DaemonBudget.Total {
		t.Errorf("peak %d signed in, the budget is %d", n, DaemonBudget.Total)
	}
}

// QueueTests.aQueuedChangeReachesTheServerWithoutARefresh
func TestAQueuedChangeReachesTheServerWithoutARefresh(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("flag me"), "INBOX")
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.ActionDelay = 100 * time.Millisecond })
	c.RefreshAll(ctx())
	h.start(c)
	id := h.rows(model.FolderInbox)[0].ID
	if _, err := c.Queue().Do(ctx(), model.SetFlagged(id, true)); err != nil {
		t.Fatal(err)
	}
	wait.Until(t, "never flagged on the server", func() bool { return slices.Contains(h.imap.Messages("INBOX")[0].Flags, `\Flagged`) })
	wait.Until(t, "still queued", func() bool { return len(h.pending()) == 0 })
}

// QueueTests.anIdleThatTimesOutSendsTheQueue: no cue comes in time, only the end of the IDLE
// sends the change.
func TestAnIdleThatTimesOutSendsTheQueue(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("flag me while idle"), "INBOX")
	timers := &idleTimers{}
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.IdleTimeout, cfg.idleTimer = time.Hour, timers.afterFunc })
	h.start(c)
	h.idling()
	wait.Until(t, "no message", func() bool { return len(h.storedInbox()) == 1 })
	h.enqueue(model.SetFlagged(h.storedInbox()[0].ID, true))
	// The IDLE runs its time: its end sends the queue.
	timers.next(t, time.Hour).fire()
	wait.Until(t, "never flagged on the server", func() bool { return slices.Contains(h.imap.Messages("INBOX")[0].Flags, `\Flagged`) })
}

// SyncJournalTests.aRefreshNotesEachProtocol, for mail (contacts and calendars have their own).
func TestARefreshNotesTheMailSync(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	if got := r.syncNotes(); !slices.Equal(got, []string{"mail:"}) {
		t.Errorf("noted %v", got)
	}
}

// SyncJournalTests.aWrongPasswordIsNotedByCode
func TestAWrongPasswordIsNotedByCode(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	must(t, h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("wrong")))
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	if got := r.syncNotes(); !slices.Equal(got, []string{"mail:imap.authentication_failed"}) {
		t.Errorf("noted %v", got)
	}
}

// SyncJournalTests.theFirstUnreachableIsNotedToo
func TestTheFirstUnreachableIsNotedToo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Stop()
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	got := r.syncNotes()
	if len(got) != 1 || !strings.HasPrefix(got[0], "mail:imap.net") {
		t.Errorf("noted %v", got)
	}
}

// SyncJournalTests.aRefreshCutShortNotesNothing
func TestARefreshCutShortNotesNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("slow"), "INBOX")
	h.imap.HoldSelects("INBOX")
	defer h.imap.ReleaseSelects()
	c, r := h.coordinator()
	run, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		c.RefreshAll(run)
		close(done)
	}()
	wait.Until(t, "the refresh to select the Inbox", func() bool { return countServed(h.imap.ServedCommands(), `SELECT "INBOX"`) > 0 })
	cancel()
	wait.Recv(t, "the cancelled refresh, its Inbox's SELECT held", done)
	if got := r.syncNotes(); len(got) != 0 {
		t.Errorf("noted %v", got)
	}
}

// SyncJournalTests.aRepeatedFailureIsNotedOncePerQuarterHour: a change of outcome is noted at once.
func TestARepeatedFailureIsNotedOncePerQuarterHour(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	var mu sync.Mutex
	now := fixedNow
	c, r := h.coordinator(func(cfg *CoordinatorConfig) {
		cfg.Now = func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
	})
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}
	id := h.account.ID
	c.journalSync(ctx(), id, netErr())
	advance(time.Minute)
	c.journalSync(ctx(), id, netErr())
	if n := len(r.syncNotes()); n != 1 {
		t.Fatalf("%d notes after a minute", n)
	}
	advance(16 * time.Minute)
	c.journalSync(ctx(), id, netErr())
	if n := len(r.syncNotes()); n != 2 {
		t.Fatalf("%d notes after a quarter of an hour", n)
	}
	c.journalSync(ctx(), id, nil)
	c.journalSync(ctx(), id, netErr())
	if n := len(r.syncNotes()); n != 4 {
		t.Errorf("%d notes after a change of outcome", n)
	}
}

func smtpUnreachable() error {
	return &SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindNet}}
}

// storedInbox and storedIn read the store without failing the test when the folder is not there
// yet (for eventually).
// folderOf is the account's folder of that kind.
func (h *harness) folderOf(account model.AccountID, kind model.FolderKind) model.Folder {
	h.t.Helper()
	folders, err := h.store.Folders(ctx(), account)
	must(h.t, err)
	for _, f := range folders {
		if f.Kind == kind {
			return f
		}
	}
	h.t.Fatalf("no %s folder", kind)
	return model.Folder{}
}

func (h *harness) storedInbox() []model.MessageRow { return h.storedIn(model.FolderInbox) }

func (h *harness) storedIn(kind model.FolderKind) []model.MessageRow {
	folders, err := h.store.Folders(ctx(), h.account.ID)
	if err != nil {
		return nil
	}
	for _, f := range folders {
		if f.Kind == kind {
			return h.rowsIn(f.ID)
		}
	}
	return nil
}

// A message sent goes from Drafts to Sent here, and is told so.
func TestASentMessageIsToldFromDraftsToSent(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	draft := h.draft(0)
	h.enqueue(model.Send(draft))
	c.RefreshAll(ctx())
	if n := len(h.smtp.Received()); n != 1 {
		t.Fatalf("%d sent", n)
	}
	drafts, sent := h.folder(model.FolderDrafts).ID, h.folder(model.FolderSent).ID
	if got := r.removed(drafts); !slices.Contains(got, draft) {
		t.Errorf("removed from Drafts %v", got)
	}
	if got := r.added(sent); !slices.Contains(got, draft) {
		t.Errorf("added to Sent %v", got)
	}
}

// subjectsFound is the subjects of what a search found, sorted.
func subjectsFound(found []Found) []string {
	out := make([]string, 0, len(found))
	for _, f := range found {
		out = append(out, f.Row.Subject)
	}
	slices.Sort(out)
	return out
}

// The search's class filter keeps Focused or Other mail while Focused is on, and keeps everything
// once the owner turns Focused off: there is no Other then. The next search sees the change.
func TestTheClassFilterGivesEverythingWithFocusedOff(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "from bo"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "news", from: "shop@example.org", list: true}.bytes(), "INBOX")
	h.synced()
	c, _ := h.coordinator()
	find := func(query string) []string {
		t.Helper()
		q, err := ParseQuery(query)
		must(t, err)
		found, err := c.Find(ctx(), q, Page{}, 10)
		must(t, err)
		return subjectsFound(found)
	}
	if got := find("is:other"); !slices.Equal(got, []string{"news"}) {
		t.Fatalf("Other with Focused on: %v", got)
	}
	if got := find("is:focused"); !slices.Equal(got, []string{"from bo"}) {
		t.Fatalf("Focused with Focused on: %v", got)
	}
	must(t, h.store.SetFocused(ctx(), false))
	for _, query := range []string{"is:other", "is:focused"} {
		if got := find(query); !slices.Equal(got, []string{"from bo", "news"}) {
			t.Errorf("%s with Focused off: %v", query, got)
		}
	}
}

// A new message names no account: it is from the default account the owner set, and from the
// first account again once that one is gone.
func TestANewMessageIsFromTheDefaultAccount(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	second := h.account
	second.ID, second.Email, second.SortOrder = model.NewAccountID(), "work@example.org", 1
	must(t, h.store.SaveAccount(ctx(), second))
	c, _ := h.coordinator()
	from := func() model.AccountID {
		t.Helper()
		d, err := c.Compose(ctx(), writing.Request{Kind: writing.KindNew, To: []string{"bo@example.org"}, Text: "Hej"}, 0)
		must(t, err)
		return d.Account
	}
	if got := from(); got != h.account.ID {
		t.Fatalf("with no default: from %s", got)
	}
	must(t, h.store.SetDefaultAccount(ctx(), second.ID))
	if got := from(); got != second.ID {
		t.Fatalf("with the default set: from %s", got)
	}
	must(t, h.store.RemoveAccount(ctx(), second.ID))
	if got := from(); got != h.account.ID {
		t.Fatalf("the default gone: from %s", got)
	}
}
