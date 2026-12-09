// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// The calendars, contacts and feeds that sync beside the mail (services/davsync), as the
// coordinator runs them: SyncCoordinator.refreshAll, sendQueue and the Inbox's invitations.

// companion records what the coordinator asks of it, and fails Refresh and Changes as scripted.
type companion struct {
	mu        sync.Mutex
	calls     []string
	fetched   []model.MessageID
	refreshed map[model.AccountID]int
	refresh   error
	changes   error
	// onChanges runs inside Changes: a calendar change that queues a meeting's mail.
	onChanges func()
	// behind is what Fetched answers: the server's calendars are ahead. hold, when set, keeps
	// RefreshCalendars from returning until it is closed.
	behind bool
	hold   chan struct{}
	// intakeHold, when set, keeps Fetched from returning until it is closed: an intake waiting
	// for the calendar's turn.
	intakeHold chan struct{}
	// failingArea and failingCode are what Failing answers.
	failingArea, failingCode string
}

func (c *companion) note(call string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, call)
}

func (c *companion) Refresh(_ context.Context, a model.Account) error {
	c.note("refresh")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refreshed == nil {
		c.refreshed = map[model.AccountID]int{}
	}
	c.refreshed[a.ID]++
	return c.refresh
}

func (c *companion) Changes(context.Context, model.Account) error {
	c.note("changes")
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.onChanges != nil {
		c.onChanges()
	}
	return c.changes
}

func (c *companion) Queued(context.Context, model.Account) { c.note("queued") }

func (c *companion) Fetched(ctx context.Context, _ model.Account, ids []model.MessageID) bool {
	c.note("fetched")
	if c.intakeHold != nil {
		select {
		case <-c.intakeHold:
		case <-ctx.Done():
			return false
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fetched = append(c.fetched, ids...)
	return c.behind
}

func (c *companion) RefreshCalendars(ctx context.Context, _ model.Account) error {
	c.note("calendars")
	if c.hold != nil {
		select {
		case <-c.hold:
		case <-ctx.Done():
		}
	}
	return nil
}

func (c *companion) RefreshShared(context.Context) { c.note("shared") }
func (c *companion) Tick(context.Context)          { c.note("tick") }
func (c *companion) Replan(context.Context)        { c.note("replan") }
func (c *companion) Gone(id model.AccountID)       { c.note("gone") }
func (c *companion) Failing(model.AccountID) (area, code string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failingArea, c.failingCode
}

func (c *companion) callList() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

func (c *companion) count(call string) int {
	n := 0
	for _, x := range c.callList() {
		if x == call {
			n++
		}
	}
	return n
}

func (c *companion) fetchedIDs() []model.MessageID {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.fetched)
}

func withCompanion(c *companion) func(*CoordinatorConfig) {
	return func(cfg *CoordinatorConfig) { cfg.Companion = c }
}

// How an account stands names its mail when the mail fails, else what its companion says is
// failing (its contacts or calendar), so a mail sync that works leaves a failing part named.
func TestTheStandingNamesTheMailFirstThenTheFailingPart(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	comp := &companion{failingArea: AreaContacts, failingCode: "dav.status.400"}
	c, _ := h.coordinator(withCompanion(comp))
	c.RefreshAll(ctx())
	s, err := c.SyncStanding(ctx(), h.account.ID)
	if err != nil || s.State != StateSynced || s.Area != AreaContacts || s.Code != "dav.status.400" {
		t.Fatalf("standing %+v %v", s, err)
	}
	must(t, h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("wrong")))
	c2, _ := h.coordinator(withCompanion(comp))
	c2.RefreshAll(ctx())
	if s, _ := c2.SyncStanding(ctx(), h.account.ID); s.Area != AreaMail || s.Code != "imap.authentication_failed" {
		t.Fatalf("with the mail failing: standing %+v", s)
	}
}

// A refresh lays the events out first (a new day), fetches the subscribed calendars beside the
// accounts, syncs each account's calendars and contacts after its mail, and plans the reminders
// once everything is in.
func TestARefreshSyncsTheCalendarsAfterTheMailAndPlansTheReminders(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("for the coordinator"), "INBOX")
	comp := &companion{}
	c, _ := h.coordinator(withCompanion(comp))
	c.RefreshAll(ctx())
	calls := comp.callList()
	if len(calls) == 0 || calls[0] != "tick" || calls[len(calls)-1] != "replan" {
		t.Fatalf("calls %v", calls)
	}
	if comp.count("refresh") != 1 || comp.count("shared") != 1 {
		t.Errorf("calls %v", calls)
	}
	if len(h.rows(model.FolderInbox)) != 1 {
		t.Error("the mail was not synced")
	}
}

// A failure of the calendars is the account's, as the mail's is: a refused password is a sign-in
// needed, kept as the account's last error by its code.
func TestACalendarFailureIsTheAccountsState(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	comp := &companion{refresh: &SyncError{Kind: KindDAV, Err: davFailure{dav.ErrUnauthorized}}}
	c, r := h.coordinator(withCompanion(comp))
	c.RefreshAll(ctx())
	err := c.LastError(h.account.ID)
	var se *SyncError
	if !errors.As(err, &se) || se.Code() != "dav.unauthorized" {
		t.Fatalf("last error %v", err)
	}
	if states := r.stateList(); len(states) == 0 || !strings.HasPrefix(states[len(states)-1], StateSignInNeeded) {
		t.Errorf("states %v", states)
	}
	// Once it works again, the account is synced.
	comp.mu.Lock()
	comp.refresh = nil
	comp.mu.Unlock()
	c.RefreshAll(ctx())
	if err := c.LastError(h.account.ID); err != nil {
		t.Errorf("still %v", err)
	}
}

// A calendar server out of reach is as the mail server out of reach: passed over once, offline
// from the second in a row.
func TestAnUnreachableCalendarServerIsOfflineFromTheSecondTime(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	comp := &companion{refresh: &SyncError{Kind: KindDAV, Err: davFailure{dav.ErrNet}}}
	c, r := h.coordinator(withCompanion(comp))
	c.RefreshAll(ctx())
	if err := c.LastError(h.account.ID); err != nil {
		t.Fatalf("the first is kept: %v", err)
	}
	c.RefreshAll(ctx())
	if err := c.LastError(h.account.ID); err == nil {
		t.Fatal("the second is not kept")
	}
	if states := r.stateList(); !strings.HasPrefix(states[len(states)-1], StateOffline) {
		t.Errorf("states %v", states)
	}
}

// davFailure is a calendar's failure as davsync hands it over: a code of its own over the DAV
// adapter's error.
type davFailure struct{ err error }

func (f davFailure) Error() string { return "calendar: " + f.Code() }
func (f davFailure) Unwrap() error { return f.err }
func (f davFailure) Code() string {
	var de *dav.Error
	if errors.As(f.err, &de) {
		return "dav." + map[dav.Kind]string{dav.KindNet: "net", dav.KindUnauthorized: "unauthorized"}[de.Kind]
	}
	return "dav"
}

// SyncCoordinator.sendQueue: a change queued reaches the companion too. What a change brings
// (an invitation out of Junk) goes in first, the reminders follow before and after the send.
func TestAQueuedChangeSendsTheCalendarsChangesToo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	comp := &companion{}
	c, _ := h.coordinator(withCompanion(comp), func(cfg *CoordinatorConfig) { cfg.ActionDelay = 10 * time.Millisecond })
	h.start(c)
	before := len(comp.callList())
	c.Changed(h.account.ID)
	wait.Until(t, "calls", func() bool { return comp.count("changes") > 0 && comp.callList()[len(comp.callList())-1] == "replan" })
	calls := comp.callList()[before:]
	queued, changes := slices.Index(calls, "queued"), slices.Index(calls, "changes")
	if queued < 0 || changes < queued {
		t.Errorf("calls %v", calls)
	}
}

// A calendar change that queues a meeting's mail (an invitation, an update, a cancellation) has
// that mail sent in the same turn, not at the next IDLE timeout or poll.
func TestAMeetingsMailGoesInTheSameTurnAsItsChange(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	id := h.draft(0)
	comp := &companion{}
	var once sync.Once
	comp.onChanges = func() { once.Do(func() { h.enqueue(model.Send(id)) }) }
	c, _ := h.coordinator(withCompanion(comp), func(cfg *CoordinatorConfig) {
		cfg.ActionDelay = 10 * time.Millisecond
		cfg.IdleTimeout = time.Hour
		cfg.PollInterval = time.Hour
	})
	h.start(c)
	c.Changed(h.account.ID)
	wait.Until(t, "the meeting's mail waits", func() bool { return len(h.smtp.Received()) == 1 })
}

// The Inbox's invitations that came without a body get it with the sync, and go to the
// companion's intake unopened.
func TestTheInboxsNewInvitationsGoToTheCompanion(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(invitationMail("Invitation: Planning"), "INBOX")
	h.imap.Deliver(mail("Plain"), "INBOX")
	comp := &companion{}
	c, _ := h.coordinator(withCompanion(comp))
	c.RefreshAll(ctx())
	var invitation model.MessageRow
	for _, r := range h.rows(model.FolderInbox) {
		if r.Subject == "Invitation: Planning" {
			invitation = r
		}
	}
	if !invitation.HasBody {
		t.Fatal("the invitation has no body")
	}
	if got := comp.fetchedIDs(); !slices.Equal(got, []model.MessageID{invitation.ID}) {
		t.Errorf("fetched %v", got)
	}
}

// A body the owner opens goes to the intake too; one already held is not handed over again.
func TestAnOpenedBodyGoesToTheCompanion(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("Plain"), "INBOX")
	comp := &companion{}
	c, _ := h.coordinator(withCompanion(comp))
	c.RefreshAll(ctx())
	row := h.rows(model.FolderInbox)[0]
	must(t, c.FetchBody(ctx(), row.ID))
	must(t, c.FetchBody(ctx(), row.ID))
	if got := comp.fetchedIDs(); !slices.Equal(got, []model.MessageID{row.ID}) {
		t.Errorf("fetched %v", got)
	}
}

// An open answers once the body is kept, never waiting for the calendar's intake (which waits for
// the calendar's turn, held by its sync for seconds); the intake still takes the body, after the
// open, even when the open's own context has ended by then (the owner went on to the next mail).
func TestAnOpenNeverWaitsForTheCalendarsIntake(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("Plain"), "INBOX")
	comp := &companion{intakeHold: make(chan struct{})}
	c, _ := h.coordinator(withCompanion(comp))
	c.RefreshAll(ctx())
	row := h.rows(model.FolderInbox)[0]
	if row.HasBody {
		t.Fatal("the body is held before the open")
	}
	open, cancel := context.WithCancel(ctx())
	done := make(chan error, 1)
	go func() {
		_, err := c.Open(open, row.ID)
		done <- err
	}()
	// The intake is held: an open that waited for it would never answer.
	must(t, wait.Recv(t, "the open, which waits for the calendar's intake", done))
	cancel()
	close(comp.intakeHold)
	wait.Until(t, "fetched", func() bool { return slices.Equal(comp.fetchedIDs(), []model.MessageID{row.ID}) })
}

// A body that says the server's calendars are ahead has them synced: before Start at once, after
// it on the coordinator's own run, so the read returns without waiting for the sync, and cues
// that come while one runs are folded into it.
func TestCalendarsBehindAreSyncedOffTheRead(t *testing.T) {
	h := newHarness(t)
	h.imap.Deliver(mail("One"), "INBOX")
	h.imap.Deliver(mail("Two"), "INBOX")
	h.imap.Deliver(mail("Three"), "INBOX")
	comp := &companion{behind: true}
	c, _ := h.coordinator(withCompanion(comp))
	c.RefreshAll(ctx())
	rows := h.rows(model.FolderInbox)
	must(t, c.FetchBody(ctx(), rows[0].ID))
	if n := comp.count("calendars"); n != 1 {
		t.Fatalf("before Start: synced %d times", n)
	}

	comp.hold = make(chan struct{})
	h.start(c)
	must(t, c.FetchBody(ctx(), rows[1].ID))
	must(t, c.FetchBody(ctx(), rows[2].ID))
	wait.Until(t, "calls", func() bool { return comp.count("calendars") == 2 })
	close(comp.hold)
	// The sync under way has ended once the account's is let go of; a cue it did not fold in
	// would have started another before.
	wait.Until(t, "the calendars' sync to end", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.behind[h.account.ID]
	})
	if n := comp.count("calendars"); n != 2 {
		t.Errorf("synced %d times, want the cue folded into the one running", n)
	}
}

// The clock runs beside the watch: a new day lays the events out again without a sync.
func TestTheClockTicksOnceStarted(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	comp := &companion{}
	c, _ := h.coordinator(withCompanion(comp), func(cfg *CoordinatorConfig) { cfg.ClockInterval = 10 * time.Millisecond })
	h.start(c)
	wait.Until(t, "calls", func() bool { return comp.count("tick") >= 3 })
}

func TestARemovedAccountIsGoneForTheCompanion(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	comp := &companion{}
	c, _ := h.coordinator(withCompanion(comp))
	c.RefreshAll(ctx())
	must(t, h.store.RemoveAccount(ctx(), h.account.ID))
	must(t, c.AccountsChanged(ctx()))
	if comp.count("gone") != 1 {
		t.Errorf("calls %v", comp.callList())
	}
}

// The subscribed calendars belong to no account: a refresh fetches them with no account at all.
func TestARefreshWithNoAccountStillRefreshesTheShared(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	must(t, h.store.RemoveAccount(ctx(), h.account.ID))
	comp := &companion{}
	c, _ := h.coordinator(withCompanion(comp))
	c.RefreshAll(ctx())
	if comp.count("shared") != 1 || comp.count("refresh") != 0 {
		t.Errorf("calls %v", comp.callList())
	}
}
