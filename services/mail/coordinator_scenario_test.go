// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// states are what a recorder was told of an account's sync state, from the nth on.
func settled(r *recorder, from int) bool {
	states := r.stateList()
	return len(states) > from && states[len(states)-1] == StateSynced+":0"
}

// TestTheCoordinatorsDay is the coordinator over two accounts from its start through accounts
// coming and going, the owner's changes and the server's, the failures it tells, a pause and a
// reset, to its stop.
func TestTheCoordinatorsDay(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	other, srv := h.anotherAccount("two@example.org")
	comp := &companion{}
	timers := &idleTimers{}
	var hooks sync.Mutex
	var hooked []model.AccountID
	c, r := h.coordinator(withCompanion(comp), slowReplay, func(cfg *CoordinatorConfig) {
		cfg.IdleTimeout, cfg.idleTimer = time.Hour, timers.afterFunc
		cfg.AfterRefresh = []func(context.Context, model.AccountID){func(_ context.Context, id model.AccountID) {
			hooks.Lock()
			defer hooks.Unlock()
			hooked = append(hooked, id)
		}}
	})
	h.imap.Deliver(mail("held before"), "INBOX")
	srv.Deliver(mail("held at two"), "INBOX")

	// 1. Starting with two accounts polls both Inboxes, tells each one's sync states, and syncs the
	// calendars and contacts beside the mail.
	h.start(c)
	h.idling()
	wait.Until(t, "both accounts' mail", func() bool { return len(h.storedInbox()) == 1 && len(h.inboxRowsOf(other.ID)) == 1 })
	wait.Until(t, "the start to settle", func() bool { return settled(r, 0) && comp.count("refresh") >= 2 })
	inbox := h.folder(model.FolderInbox).ID
	if got := r.added(inbox); len(got) != 0 {
		t.Errorf("mail that was there is told added: %v", got)
	}
	h.imap.Deliver(mail("pushed"), "INBOX")
	wait.Until(t, "the pushed message", func() bool { return len(h.storedInbox()) == 2 })
	wait.Until(t, "told added", func() bool { return len(r.added(inbox)) == 1 && r.unread(inbox) == 2 })
	h.imap.Deliver(msg{subject: "sent elsewhere", from: "jk@example.org"}.bytes(), "Sent")
	h.paces.fire(t, PacePoll)
	wait.Until(t, "Sent polled", func() bool { return len(h.storedIn(model.FolderSent)) == 1 })

	// 2. An account turned off stops syncing and queues nothing, yet its after-refresh hooks run;
	// turned on again it resumes, and announces only what comes after.
	must(t, h.store.SetNotifies(ctx(), other.ID, true))
	must(t, c.SetAccountOff(ctx(), other.ID, true))
	wait.Until(t, "the account's sessions to close", func() bool { return srv.OpenSessions() == 0 })
	logins := srv.LoginAttempts()
	srv.Deliver(msg{subject: "while off", date: time.Now()}.bytes(), "INBOX")
	c.RefreshAll(ctx())
	if srv.LoginAttempts() != logins {
		t.Errorf("%d logins to an account turned off", srv.LoginAttempts()-logins)
	}
	if _, ok := c.Syncer(other.ID); ok {
		t.Error("the account turned off has a syncer")
	}
	hooks.Lock()
	if !slices.Contains(hooked, other.ID) {
		t.Error("the after-refresh hooks did not run for the account turned off")
	}
	hooks.Unlock()
	if n := len(h.inboxRowsOf(other.ID)); n != 1 {
		t.Errorf("%d messages held of the account turned off", n)
	}
	row := h.storedInbox()[0]
	must(t, h.store.SetAccountOff(ctx(), h.account.ID, true))
	if _, err := c.Queue().Do(ctx(), model.SetFlagged(row.ID, true)); !errors.Is(err, ErrNoSuchAccount) || len(h.pending()) != 0 {
		t.Errorf("a change for an account turned off: %v, %d queued", err, len(h.pending()))
	}
	must(t, h.store.SetAccountOff(ctx(), h.account.ID, false))
	must(t, c.SetAccountOff(ctx(), other.ID, false))
	wait.Until(t, "the mail that came while off", func() bool { return len(h.inboxRowsOf(other.ID)) == 2 })
	wait.Until(t, "the notices' mark set again", func() bool {
		marked, err := h.store.MarkedAccounts(ctx(), store.MarkNotices)
		return err == nil && slices.Contains(marked, other.ID)
	})
	if claimed, err := h.store.ClaimNew(ctx(), other.ID, store.MarkNotices, time.Now()); err != nil || len(claimed) != 0 {
		t.Errorf("announced %d that came while off (%v)", len(claimed), err)
	}
	srv.Deliver(msg{subject: "after", date: time.Now()}.bytes(), "INBOX")
	wait.Until(t, "the mail after", func() bool { return len(h.inboxRowsOf(other.ID)) == 3 })
	if claimed, err := h.store.ClaimNew(ctx(), other.ID, store.MarkNotices, time.Now()); err != nil || len(claimed) != 1 {
		t.Errorf("announced %d of the mail after, want 1 (%v)", len(claimed), err)
	}

	// 3. The owner's changes are told by folder; so are the server's; a renumbered folder is told
	// removed and not added.
	trash := h.folder(model.FolderTrash).ID
	rows := h.storedInbox()
	byTitle := map[string]model.MessageRow{}
	for _, m := range rows {
		byTitle[m.Subject] = m
	}
	held, pushed := byTitle["held before"], byTitle["pushed"]
	q := c.Queue()
	_, err := q.Do(ctx(), model.SetRead(held.ID, true))
	must(t, err)
	if got := r.changed(inbox); !slices.Contains(got, held.ID) || r.unread(inbox) != 1 {
		t.Errorf("changed %v, unread %d", got, r.unread(inbox))
	}
	_, err = q.Do(ctx(), model.Delete(pushed.ID))
	must(t, err)
	if got := r.removed(inbox); !slices.Contains(got, pushed.ID) || r.unread(inbox) != 0 {
		t.Errorf("removed from the Inbox %v, unread %d", got, r.unread(inbox))
	}
	if got := r.added(trash); !slices.Contains(got, pushed.ID) {
		t.Errorf("added to Trash %v", got)
	}
	_, err = q.Do(ctx(), model.Delete(pushed.ID))
	must(t, err)
	if got := r.removed(trash); !slices.Contains(got, pushed.ID) {
		t.Errorf("removed from Trash %v", got)
	}
	before := len(r.mailEvents())
	_, err = q.Do(ctx(), model.Move(held.ID, model.FolderInbox))
	must(t, err)
	if n := len(r.mailEvents()); n != before {
		t.Errorf("a move to where it is told %v", r.mailEvents()[before:])
	}
	h.paces.atOnce()
	wait.Until(t, "the owner's changes on the server", func() bool { return len(h.pending()) == 0 })
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Flagged`}, []uint32{held.UID}, true))
	side.Logout(ctx())
	c.RefreshShown(ctx(), AllInboxes())
	if got := r.changed(inbox); !slices.Contains(got, held.ID) {
		t.Errorf("the server's flag is not told: %v", got)
	}
	h.imap.SetUIDValidity("INBOX", 4242)
	c.RefreshShown(ctx(), AllInboxes())
	if got := r.removed(inbox); !slices.Contains(got, held.ID) {
		t.Errorf("a renumbered folder is not told removed: %v", got)
	}
	addedBefore := len(r.added(inbox))
	h.imap.Deliver(mail("after renumbering"), "INBOX")
	c.RefreshShown(ctx(), AllInboxes())
	if got := r.added(inbox); len(got)-addedBefore != 1 {
		t.Errorf("added %v after the renumbered folder was looked at", got)
	}

	// 4. A pull on every Inbox brings the Inbox and no other folder; a pull on a folder, that
	// folder; older mail is paged for every Inbox; refreshing the accounts named reaches only
	// those, and what sits beside the mail goes after it.
	h.imap.Deliver(mail("pulled into the Inbox"), "INBOX")
	h.imap.Deliver(msg{subject: "pulled into Sent", from: "jk@example.org"}.bytes(), "Sent")
	h.imap.Deliver(msg{subject: "ancient", date: daysAgo(150)}.bytes(), "INBOX")
	c.RefreshShown(ctx(), AllInboxes())
	if !slices.Contains(subjects(h.storedInbox()), "pulled into the Inbox") || len(h.storedIn(model.FolderSent)) != 1 {
		t.Errorf("a pull on the Inboxes: %v, Sent %v", subjects(h.storedInbox()), subjects(h.storedIn(model.FolderSent)))
	}
	c.RefreshShown(ctx(), InFolder(h.folder(model.FolderSent).ID))
	if len(h.storedIn(model.FolderSent)) != 2 {
		t.Errorf("a pull on a folder: %v", subjects(h.storedIn(model.FolderSent)))
	}
	if more := c.FetchOlder(ctx(), AllInboxes(), 10); more != OlderNoneLeft || !slices.Contains(subjects(h.storedInbox()), "ancient") {
		t.Errorf("older mail: %v, %v", more, subjects(h.storedInbox()))
	}
	gone, cancel := context.WithCancel(ctx())
	cancel()
	c.RefreshAll(gone)

	// 5. An idle clears the earlier error of an account that could not be reached twice in a row.
	id := h.account.ID
	c.record(ctx(), id, netErr())
	c.record(ctx(), id, netErr())
	if c.LastError(id) == nil {
		t.Fatal("two unreachable in a row are not shown")
	}
	c.NetworkChanged()
	wait.Until(t, "an idle to clear the earlier error", func() bool { return c.LastError(id) == nil })

	// A syncer replaced outside AccountsChanged (a refresh finds the user changed) has its Inbox
	// watched at once; a rename keeps the connections.
	h.idling()
	oldSyncer, _ := c.Syncer(h.account.ID)
	changed := h.account
	changed.Email = "JK@example.org"
	must(t, h.store.SaveAccount(ctx(), changed))
	c.RefreshShown(ctx(), AllInboxes())
	if s, _ := c.Syncer(h.account.ID); s == oldSyncer {
		t.Fatal("the syncer was not replaced")
	}
	h.imap.Deliver(mail("for the new syncer"), "INBOX")
	wait.Until(t, "the new syncer's Inbox to be watched", func() bool { return slices.Contains(subjects(h.storedInbox()), "for the new syncer") })

	// 7. A network change watches again on new connections; calendars and contacts go beside.
	h.idling()
	logins, refreshes := h.imap.LoginAttempts(), comp.count("refresh")
	c.NetworkChanged()
	wait.Until(t, "the watch on new connections", func() bool {
		return h.imap.LoginAttempts() > logins && comp.count("refresh") > refreshes && comp.count("replan") > 0
	})

	// Each account keeps its own window over the device's; the correspondents suggested are the
	// account's own, none of an account turned off.
	third, srv3 := h.anotherAccount("three@example.org")
	fourth, srv4 := h.anotherAccount("four@example.org")
	for _, s := range []*imapserver.Server{srv3, srv4} {
		s.Deliver(msg{subject: "recent", date: daysAgo(1), from: "ann@example.org"}.bytes(), "INBOX")
		s.Deliver(msg{subject: "older", date: daysAgo(100)}.bytes(), "INBOX")
	}
	must(t, h.store.SetDeviceSyncWindowDays(ctx(), 30))
	must(t, h.store.SetSyncWindowDays(ctx(), third.ID, 120))
	must(t, c.AccountsChanged(ctx()))
	wait.Until(t, "the accounts' own windows", func() bool {
		return len(h.inboxRowsOf(third.ID)) == 2 && len(h.inboxRowsOf(fourth.ID)) == 1
	})
	must(t, h.store.RunUpkeep(ctx(), store.UpkeepOptions{}))
	people, err := c.People(ctx(), fourth.ID, 10)
	must(t, err)
	if len(people) != 1 || people[0].Email != "ann@example.org" {
		t.Errorf("the fourth account's own correspondents: %v", people)
	}
	must(t, h.store.SetAccountOff(ctx(), fourth.ID, true))
	if all, err := c.People(ctx(), "", 10); err != nil || slices.ContainsFunc(all, func(a model.Address) bool { return a.Email == "ann@example.org" && len(h.inboxRowsOf(third.ID)) == 0 }) {
		t.Errorf("every account's correspondents: %v, %v", all, err)
	}

	// 8. Pause: no server is talked to and nothing is fetched; a refresh once brings the mail and
	// leaves no connection, cut short it is no failure; Resume catches up, and answers while the
	// server holds the sign-in.
	h.idling()
	pause(t, c)
	pause(t, c)
	wait.Until(t, "every session of the first account closed", func() bool { return h.imap.OpenSessions() == 0 })
	h.imap.Deliver(mail("while paused"), "INBOX")
	if slices.Contains(subjects(h.storedInbox()), "while paused") {
		t.Fatal("fetched while paused")
	}
	if _, err := c.RefreshOnce(ctx(), wait.Deadline()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(subjects(h.storedInbox()), "while paused") {
		t.Error("a refresh once did not bring the mail")
	}
	h.imap.HoldSelects("Sent")
	h.imap.Deliver(mail("first in a cut pass"), "INBOX")
	h.imap.ForgetServedCommands()
	pass, cut := context.WithCancel(ctx())
	type refreshed struct {
		r   Refresh
		err error
	}
	done := make(chan refreshed, 1)
	go func() { r, err := c.RefreshOnce(pass, wait.Deadline()); done <- refreshed{r, err} }()
	wait.Until(t, "the pass to select Sent", func() bool { return countServed(h.imap.ServedCommands(), `SELECT "SENT"`) > 0 })
	cut()
	res := wait.Recv(t, "the pass cut short", done)
	must(t, res.err)
	if got := res.r.Accounts[id]; got.NewMail != 1 || got.Failed || !got.Incomplete {
		t.Errorf("a pass cut by its deadline: %+v", got)
	}
	h.imap.ReleaseSelects()
	h.enqueue(model.SetRead(h.storedInbox()[0].ID, true))
	held2, release := holdLogins(h)
	wait.Returns(t, "Resume, while the server holds the sign-in", func() { must(t, c.Resume(ctx())) })
	wait.Recv(t, "the wake's sign-in", held2)
	release()
	h.idling()
	must(t, c.Resume(ctx()))
	h.imap.Deliver(mail("after resuming"), "INBOX")
	wait.Until(t, "the Inbox watched after resuming", func() bool { return slices.Contains(subjects(h.storedInbox()), "after resuming") })

	// 10. Stopping leaves no goroutine and no connection.
	c.Stop()
	wait.Until(t, "every session closed after the stop", func() bool { return h.imap.OpenSessions() == 0 && srv.OpenSessions() == 0 })
}

// TestACoordinatorWorkOnItsOwn is a coordinator that is not started, driven by hand: the failures it
// tells and notes, a syncer replaced while it works, and the reset of an account.
func TestACoordinatorWorkOnItsOwn(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	comp := &companion{}
	c, r := h.coordinator(withCompanion(comp))
	inbox := h.folder0(c)
	gone, cancel := context.WithCancel(ctx())
	cancel()
	h.imap.Deliver(mail("held before"), "INBOX")
	c.RefreshAll(ctx())
	must(t, c.AccountsChanged(ctx()))
	// RefreshAccounts brings only the accounts named; what sits beside the mail goes after it.
	h.imap.Deliver(mail("named"), "INBOX")
	var besides []model.AccountID
	var bm sync.Mutex
	beside := func(_ context.Context, a model.Account) error {
		bm.Lock()
		defer bm.Unlock()
		besides = append(besides, a.ID)
		return nil
	}
	c.RefreshAccounts(ctx(), []model.AccountID{"nobody"}, true, beside)
	c.RefreshAccounts(ctx(), []model.AccountID{h.account.ID}, false, beside)
	if len(besides) != 1 || slices.Contains(subjects(h.storedInbox()), "named") {
		t.Errorf("beside alone: %v, %v", besides, subjects(h.storedInbox()))
	}
	c.RefreshAccounts(ctx(), []model.AccountID{h.account.ID}, true, beside)
	if len(besides) != 2 || !slices.Contains(subjects(h.storedInbox()), "named") {
		t.Errorf("with mail: %v", besides)
	}
	// The owner's sync of the folder shown goes before the background's waiting for the turn.
	locks := &accounts.Locks{}
	shownC, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Locks = locks; cfg.Budget = Budget{Total: 4} })
	h.imap.Deliver(msg{subject: "sent", from: "jk@example.org"}.bytes(), "Sent")
	shownC.RefreshAll(ctx())
	syncer, _ := shownC.Syncer(h.account.ID)
	turn := locks.For(h.account.ID)
	must(t, turn.Acquire(ctx()))
	h.imap.ForgetServedCommands()
	background := make(chan error, 1)
	go func() { background <- syncer.SyncFolder(ctx(), h.folder(model.FolderSent).ID) }()
	wait.Until(t, "the background sync to wait for the turn", func() bool { return turn.Waiting() == 1 })
	shown := make(chan struct{})
	go func() { shownC.RefreshShown(ctx(), InFolder(inbox)); close(shown) }()
	wait.Until(t, "the shown folder's sync to wait for the turn as the owner's", turn.OwnerWaiting)
	turn.Release()
	wait.Recv(t, "the shown folder's sync", shown)
	must(t, wait.Recv(t, "the background sync", background))
	selectInbox, selectSent := -1, -1
	for i, line := range h.imap.ServedCommands() {
		switch {
		case selectInbox < 0 && strings.Contains(line, `SELECT "INBOX"`):
			selectInbox = i
		case selectSent < 0 && strings.Contains(line, `SELECT "SENT"`):
			selectSent = i
		}
	}
	if selectInbox < 0 || selectSent < 0 || selectInbox > selectSent {
		t.Errorf("served %v: the shown Inbox did not go first", h.imap.ServedCommands())
	}

	// 1. A failure is told as the state it leaves, and noted by its code; the first unreachable
	// is passed over; a cancelled refresh keeps the earlier error; an idle clears it.
	id := h.account.ID
	for _, step := range []struct {
		err  error
		want string
	}{
		{nil, "synced"},
		{ErrNoPassword, "sign_in_needed"},
		{ErrNeedsSignIn, "sign_in_needed"},
		{&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindAuthenticationFailed}}, "sign_in_needed"},
		{&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo}}, "error"},
		{&SyncError{Kind: KindStore}, "error"},
		{ErrActionAbandoned, "synced"},
		{netErr(), "synced"},
		{smtpUnreachable(), "offline"},
	} {
		c.begin(ctx(), id)
		c.record(ctx(), id, step.err)
		got := r.stateList()
		if last := got[len(got)-1]; last != step.want+":0" {
			t.Errorf("%v: told %s, want %s", step.err, last, step.want)
		}
	}
	c.begin(ctx(), id)
	c.begin(ctx(), id)
	c.record(ctx(), id, nil)
	if got := r.stateList(); got[len(got)-1] != "syncing:0" {
		t.Errorf("one of two turns ended: told %s", got[len(got)-1])
	}
	c.record(ctx(), id, nil)
	told := len(r.stateList())
	c.record(gone, id, ErrCancelled)
	if n := len(r.stateList()); n != told {
		t.Errorf("a cancelled turn told %v", r.stateList()[told:])
	}
	c.record(ctx(), id, ErrNoPassword)
	c.record(ctx(), id, netErr())
	if err := c.LastError(id); !errors.Is(err, ErrNoPassword) {
		t.Errorf("one unreachable hid what was: %v", err)
	}
	c.record(ctx(), id, nil)
	c.record(ctx(), id, netErr())
	if c.LastError(id) != nil {
		t.Error("the first unreachable after a success is shown")
	}
	c.record(ctx(), id, netErr())
	if c.LastError(id) == nil {
		t.Error("the second unreachable in a row is not shown")
	}
	// The journal gets every failure noted, a repeat once a quarter hour.
	notes := len(r.syncNotes())
	c.journalSync(ctx(), id, ErrNoPassword)
	c.journalSync(ctx(), id, ErrNoPassword)
	if got := r.syncNotes()[notes:]; len(got) != 2 {
		t.Errorf("noted %v", got)
	}
	// A refresh cut short by its ending notes nothing; a mail sync is noted once.
	h.imap.HoldSelects("INBOX")
	notes = len(r.syncNotes())
	run, stopRun := context.WithCancel(ctx())
	ended := make(chan struct{})
	h.imap.ForgetServedCommands()
	go func() { c.RefreshAll(run); close(ended) }()
	wait.Until(t, "the refresh to select the Inbox", func() bool { return countServed(h.imap.ServedCommands(), `SELECT "INBOX"`) > 0 })
	stopRun()
	wait.Recv(t, "the refresh cut short", ended)
	h.imap.ReleaseSelects()
	if got := r.syncNotes()[notes:]; slices.ContainsFunc(got, func(n string) bool { return strings.HasPrefix(n, AreaMail+":") }) {
		t.Errorf("a refresh cut short noted %v", got)
	}

	// 2. A syncer replaced while idle takes no wait for the dead idle; replaced outside
	// AccountsChanged its Inbox is watched at once; replaced mid-send it sends once; a rename keeps
	// the connections and signs new mail.
	old, _ := c.Syncer(id)
	renamed := h.account
	renamed.DisplayName = "Göran E"
	must(t, h.store.SaveAccount(ctx(), renamed))
	h.enqueue(model.Send(h.draft(0)))
	c.RefreshAll(ctx())
	if got := h.smtp.Received(); len(got) != 1 || headers(t, got[0].Data).From[0].Name != "Göran E" {
		t.Errorf("sent %d", len(got))
	}
	changed := renamed
	changed.Email = "JK@example.org"
	must(t, h.store.SaveAccount(ctx(), changed))
	taking := newGate(t)
	h.smtp.OnAccepted(func([]byte) { taking.pass() })
	h.enqueue(model.Send(h.draft(0)))
	first := make(chan struct{})
	go func() { c.RefreshAll(ctx()); close(first) }()
	taking.whenReached(t, "the message to be taken")
	changed.Email = "Jk@example.org"
	must(t, h.store.SaveAccount(ctx(), changed))
	second := make(chan struct{})
	go func() { c.RefreshAll(ctx()); close(second) }()
	wait.Until(t, "the account's new syncer", func() bool { s, _ := c.Syncer(id); return s != old })
	taking.open()
	wait.Recv(t, "the first refresh", first)
	wait.Recv(t, "the second refresh", second)
	c.RefreshAll(ctx())
	if n := len(h.smtp.Received()); n != 2 || len(h.pending()) != 0 {
		t.Errorf("%d received, %d queued", n, len(h.pending()))
	}

	// 3. A reset drops the mailbox and has it fetched anew, none of it told added, waits for a sync
	// under way, leaves a change under way, has the calendars and contacts made anew and today's
	// fetching ahead start again.
	c.mu.Lock()
	c.aheadSpent[id] = daySpent{day: fixedNow, bytes: 1 << 40}
	c.aheadPaused[id] = fixedNow.Add(24 * time.Hour)
	c.mu.Unlock()
	oldSyncer, _ := c.Syncer(id)
	lock := c.cfg.Locks.For(id)
	must(t, lock.Acquire(ctx()))
	resetting := make(chan error, 1)
	go func() { resetting <- c.ResetAccount(ctx(), id, nil) }()
	wait.Until(t, "the reset to wait for the account's turn", func() bool { return lock.Waiting() == 1 })
	if len(h.storedInbox()) == 0 {
		t.Fatal("dropped before the turn was free")
	}
	lock.Release()
	must(t, wait.Recv(t, "the reset", resetting))
	if len(h.storedInbox()) != 0 {
		t.Errorf("held %d right after the reset", len(h.storedInbox()))
	}
	if now, ok := c.Syncer(id); !ok || now == oldSyncer {
		t.Error("the syncer from before the reset")
	}
	c.mu.Lock()
	_, spent := c.aheadSpent[id]
	_, paused := c.aheadPaused[id]
	c.mu.Unlock()
	if spent || paused {
		t.Error("today's fetching ahead was not started again")
	}
	inboxRows := len(h.imap.Messages("INBOX"))
	addedBefore := len(r.added(inbox))
	c.RefreshAll(ctx())
	if n := len(h.storedInbox()); n != inboxRows || comp.count("gone") < 1 {
		t.Errorf("held %d of %d after the reset; companion %v", n, inboxRows, comp.callList())
	}
	if got := r.added(inbox); len(got) != addedBefore {
		t.Errorf("mail fetched again is told added: %d", len(got)-addedBefore)
	}

}

// TestTheCoordinatorUnderStrain is what a coordinator does against a server that is down, one that
// refuses, one that is slow, and a day's use against a connection limit.
func TestTheCoordinatorUnderStrain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.KeepDovecotLimits(0, 0)
	for i := range 6 {
		h.imap.Deliver(mail("Mail "+string(rune('A'+i))), "INBOX")
	}
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Budget = PhoneBudget })
	logged := newCounting()
	bad, r := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Log = slog.New(logged) })
	c.RefreshAll(ctx())

	// A day's use stays under the limit: refreshes, the watch, a search, the connection changed.
	h.start(c)
	h.idling()
	_ = c.SearchServer(ctx(), query(t, "Mail"), 50, SearchWatch{})
	for i := range 2 {
		changed := h.account
		changed.Email = []string{"JK@example.org", "jk@example.org"}[i]
		must(t, h.store.SaveAccount(ctx(), changed))
		must(t, c.AccountsChanged(ctx()))
		h.idling()
		c.RefreshAll(ctx())
	}
	if n := h.imap.LimitRefusals(); n != 0 || h.imap.PeakSignedIn() > 3 {
		t.Errorf("%d refused for the limit, peak %d signed in", n, h.imap.PeakSignedIn())
	}

	// A wrong password is noted by its code and shown as sign-in needed; the right one clears it;
	// a check names the server that refused the sign-in.
	must(t, h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("wrong")))
	bad.RefreshAll(ctx())
	if got := r.syncNotes(); !slices.Equal(got, []string{"mail:imap.authentication_failed"}) {
		t.Errorf("noted %v", got)
	}
	if err := bad.LastError(h.account.ID); asSync(err).Code() != "imap.authentication_failed" {
		t.Errorf("recorded %v", err)
	}
	bad.RefreshAll(ctx())
	bad.RefreshAll(ctx())
	if n := logged.count("sync failed"); n != 1 {
		t.Errorf("%d log lines for a sync failing alike three times", n)
	}
	durs := durations{mu: &sync.Mutex{}, ms: &[]int64{}}
	timed, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Log = slog.New(durs) })
	timed.record(ctx(), h.account.ID, &SyncError{Kind: KindSecrets})
	durs.mu.Lock()
	if len(*durs.ms) != 1 || (*durs.ms)[0] != -1 {
		t.Errorf("a failure of a turn that never began logged durations %v", *durs.ms)
	}
	durs.mu.Unlock()
	var se *SyncError
	err := bad.Check(ctx(), h.account.ID)
	if !errors.As(err, &se) || se.Kind != KindIMAP || !SignInRefused(err) {
		t.Fatalf("IMAP refusing: %v", err)
	}
	h.imap.AcceptPassword("wrong")
	err = bad.Check(ctx(), h.account.ID)
	if !errors.As(err, &se) || se.Kind != KindSMTP || !SignInRefused(err) {
		t.Fatalf("SMTP refusing: %v", err)
	}
	must(t, h.secrets.Remove(accounts.PasswordKey(h.account.ID)))
	if err := bad.Check(ctx(), h.account.ID); !errors.Is(err, ErrNoPassword) {
		t.Fatalf("no password: %v", err)
	}
	fresh, _ := h.coordinator()
	if more := fresh.FetchOlder(ctx(), AllInboxes(), 10); more != OlderFailed {
		t.Errorf("older mail with no password: %v", more)
	}
	must(t, h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret(imapserver.Password)))

	// An account of a provider this build does not carry is kept and never synced.
	elsewhere := h.account
	elsewhere.ID, elsewhere.Provider = model.NewAccountID(), "elsewhere"
	must(t, h.store.SaveAccount(ctx(), elsewhere))
	c.RefreshAll(ctx())
	if _, ok := c.Syncer(elsewhere.ID); ok {
		t.Error("a syncer for a provider not carried")
	}
	must(t, h.store.RemoveAccount(ctx(), elsewhere.ID))

	// A replaced syncer does not wait for an idle whose server went silent.
	h.imap.StopAnswering()
	changed := h.account
	changed.Email = "JK@example.org"
	must(t, h.store.SaveAccount(ctx(), changed))
	returned := make(chan struct{})
	go func() { _ = c.AccountsChanged(ctx()); close(returned) }()
	wait.Recv(t, "AccountsChanged, which waited for the dead idle", returned)
	h.imap.Stop()

	// A Graph account's check asks Graph, never IMAP or SMTP; refused without the mail consent it is
	// a sign-in the owner mends.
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

	// With the server down every try waits twice as long as the one before, up to the cap.
	down := newHarness(t)
	down.imap.Stop()
	bc, _ := down.coordinator(func(cfg *CoordinatorConfig) {
		cfg.BackoffMin, cfg.BackoffMax = 400*time.Millisecond, 800*time.Millisecond
	})
	asked := make(chan time.Duration, 16)
	ends := make(chan time.Time)
	bc.backoff = func(d time.Duration) <-chan time.Time {
		asked <- d
		return ends
	}
	down.start(bc)
	var waits []time.Duration
	for range 4 {
		waits = append(waits, wait.Recv(t, "the watch's wait after a failure", asked))
		ends <- time.Time{}
	}
	bc.Stop()
	if want := []time.Duration{400 * time.Millisecond, 800 * time.Millisecond, 800 * time.Millisecond, 800 * time.Millisecond}; !slices.Equal(waits, want) {
		t.Errorf("waits %v, want %v", waits, want)
	}
}

// TestACoordinatorStartedPaused is the coordinator the one-shot engine opens: it talks to no server
// until asked, refreshes the one account asked, and a push's refresh brings the Inbox and the
// folders that alert and no other.
func TestACoordinatorStartedPaused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Archive", `\Archive`)
	h.imap.AddFolder("Rules", "")
	h.imap.AddFolder("Gone", "")
	nopass := h.account
	nopass.ID, nopass.Email = model.NewAccountID(), "other@example.org"
	must(t, h.store.SaveAccount(ctx(), nopass))
	comp := &companion{}
	c, _ := h.coordinator(withCompanion(comp))
	must(t, c.StartPaused(ctx()))
	wait.Returns(t, "the coordinator's work to end", c.Wait)
	h.imap.Deliver(mail("first"), "INBOX")
	if h.imap.OpenSessions() != 0 || len(h.storedInbox()) != 0 {
		t.Fatal("a coordinator started paused talked to the server")
	}
	// Refresh one account: the other, which would fail, is never tried.
	r, err := c.RefreshAccount(ctx(), h.account.ID, wait.Deadline())
	must(t, err)
	if r.NewMail != 1 || r.Failed {
		t.Fatalf("refresh %+v", r)
	}
	rules, gone := h.folderAt("Rules"), h.folderAt("Gone")
	must(t, h.store.SetFolderAlerts(ctx(), gone.ID, true, time.Now()))
	must(t, h.store.SetFolderAlerts(ctx(), rules.ID, true, time.Now()))
	refreshed := comp.count("refresh")
	h.imap.Deliver(mail("pushed"), "INBOX")
	h.imap.Deliver(mail("ruled"), "Rules")
	h.imap.Deliver(mail("archived"), "Archive")
	r, err = c.RefreshAlerting(ctx(), h.account.ID, wait.Deadline())
	must(t, err)
	if r.NewMail != 1 || r.Failed || len(h.storedInbox()) != 2 || len(h.rowsIn(rules.ID)) != 1 || len(h.rows(model.FolderArchive)) != 0 {
		t.Errorf("the push's refresh %+v: %d in the Inbox, %d in Rules", r, len(h.storedInbox()), len(h.rowsIn(rules.ID)))
	}
	if n := comp.count("refresh"); n != refreshed {
		t.Errorf("the calendars refreshed %d times by a push", n-refreshed)
	}
	// A folder that fails does not stop the ones after it.
	s := c.current(ctx())[h.account.ID]
	defer s.Disconnect()
	h.imap.Deliver(mail("ruled again"), "Rules")
	synced, err := c.refreshAlerting(ctx(), h.account.ID, failingIn{s, gone.ID})
	if err == nil || !slices.Contains(synced, rules.ID) {
		t.Errorf("the push's refresh past a failing folder: %v, %v", synced, err)
	}
	// RefreshOnce is for a paused coordinator; a running one refuses it.
	if _, err := c.RefreshOnce(ctx(), wait.Deadline()); err != nil {
		t.Errorf("a refresh once while paused: %v", err)
	}
	run := h.coordinatorStarted()
	if _, err := run.RefreshOnce(ctx(), wait.Deadline()); !errors.Is(err, ErrRunning) {
		t.Errorf("a refresh once while running: %v", err)
	}
}

// coordinatorStarted is a started coordinator of the harness's store.
func (h *harness) coordinatorStarted() *Coordinator {
	c, _ := h.coordinator()
	h.start(c)
	return c
}

// folder0 settles the account's folders by a refresh and answers its Inbox.
func (h *harness) folder0(c *Coordinator) model.FolderID {
	c.RefreshAll(ctx())
	return h.folder(model.FolderInbox).ID
}

// inboxRowsOf is the account's Inbox's messages, none while its folders are not yet held.
func (h *harness) inboxRowsOf(account model.AccountID) []model.MessageRow {
	folders, err := h.store.Folders(ctx(), account)
	if err != nil {
		return nil
	}
	for _, f := range folders {
		if f.Kind == model.FolderInbox {
			return h.rowsIn(f.ID)
		}
	}
	return nil
}
