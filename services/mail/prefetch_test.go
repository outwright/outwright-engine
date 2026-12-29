// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// The bodies of the window's mail are fetched ahead, so opening a message needs no server: the
// Inbox's first, newest first, then the other folders'; one held is not
// fetched again, and mail older than the window is left for the owner to open.

// aheadSyncer is a syncer that fetches bodies ahead as answer says (by default it keeps a small
// body), and records what it was asked for. Everything else of a syncer is not there.
type aheadSyncer struct {
	mailSyncer
	account model.Account
	store   *store.Store
	answer  func(id model.MessageID) (int, error)
	// waits, when set, runs first in each fetch (a server that takes its time).
	waits func(ctx context.Context)
	// body, when set, is the body kept for each message.
	body []byte
	// fetchedOnGoOn is whether every fetch was asked under a pass's goOn (withGoOn).
	fetchedOnGoOn, fetchedOther bool
	// spaced and atOnce count the fetches asked as requests that can wait (retry.Paced) and not.
	spaced, atOnce int

	mu     sync.Mutex
	asked  []model.MessageID
	limits []int
}

func (a *aheadSyncer) Account() model.Account { return a.account }

func (a *aheadSyncer) Update(model.Account) {}

func (a *aheadSyncer) Retire() {}

func (a *aheadSyncer) FetchAhead(ctx context.Context, _ model.FolderID, ids []model.MessageID, ask aheadAsk) (int, error) {
	return aheadOneByOne(ctx, ids, ask, a.prefetchBody)
}

func (a *aheadSyncer) prefetchBody(ctx context.Context, id model.MessageID, limit int) (kept, error) {
	a.mu.Lock()
	a.asked = append(a.asked, id)
	a.limits = append(a.limits, limit)
	if _, ok := ctx.Value(goOnKey{}).(func() bool); ok {
		a.fetchedOnGoOn = true
	} else {
		a.fetchedOther = true
	}
	if retry.IsPaced(ctx) {
		a.spaced++
	} else {
		a.atOnce++
	}
	a.mu.Unlock()
	if a.waits != nil {
		a.waits(ctx)
		if err := ctx.Err(); err != nil {
			return kept{}, &SyncError{Kind: KindCancelled, Err: err}
		}
	}
	if a.answer != nil {
		if n, err := a.answer(id); n != 0 || err != nil {
			return kept{bytes: n}, err
		}
	}
	raw := []byte("From: bo@example.org\r\n\r\nheld\r\n")
	if a.body != nil {
		raw = a.body
	}
	row, err := a.store.Message(ctx, id)
	if err != nil {
		return kept{}, err
	}
	if err := a.store.SetBody(ctx, id, raw, store.BodyFacts{Read: true, IsInvitation: row.IsInvitation}); err != nil {
		return kept{}, err
	}
	return kept{bytes: len(raw), ids: []model.MessageID{id}}, nil
}

func (a *aheadSyncer) askedFor() []model.MessageID {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := slices.Clone(a.asked)
	a.asked = nil
	return out
}

// testClock is a coordinator's clock a test moves.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (k *testClock) get() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.now
}

func (k *testClock) add(d time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.now = k.now.Add(d)
}

func (k *testClock) shape(cfg *CoordinatorConfig) { cfg.Now = k.get }

// ahead is the harness's folders and an aheadSyncer of its account.
func (h *harness) ahead() *aheadSyncer {
	h.t.Helper()
	must(h.t, h.syncer().SyncFolders(ctx()))
	return &aheadSyncer{account: h.account, store: h.store}
}

// heldRow is a message held without its body, as a sync keeps it.
type heldRow struct {
	kind       model.FolderKind
	uid        uint32
	days       float64
	read       bool
	invitation bool
	// awaits: stored as a sync that fetches its body ahead stores it.
	awaits bool
}

func (h *harness) hold(rows ...heldRow) []model.MessageID {
	h.t.Helper()
	var ids []model.MessageID
	for _, r := range rows {
		got, err := h.store.UpsertMessages(ctx(), h.folder(r.kind).ID, []model.MessageRow{{
			UID: r.uid, Thread: model.ThreadID("t" + string(rune('a'+len(ids)))), From: model.Address{Email: "bo@example.org"},
			Subject: "Hej", Date: daysAgo(r.days), IsRead: r.read, IsInvitation: r.invitation, InboxClass: model.InboxFocused,
			AwaitsBody: r.awaits,
		}})
		must(h.t, err)
		ids = append(ids, got...)
	}
	return ids
}

func TestTheWindowsBodiesAreFetchedAheadInboxFirstNewestFirst(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 2, read: true},
		heldRow{kind: model.FolderInbox, uid: 2, days: 3},
		heldRow{kind: model.FolderInbox, uid: 3, days: 1},
		heldRow{kind: model.FolderInbox, uid: 4, days: 0.5},
		heldRow{kind: model.FolderInbox, uid: 5, days: 100}, // older than the window
		heldRow{kind: model.FolderSent, uid: 1, days: 0.1, read: true},
	)
	must(t, h.store.SetBody(ctx(), ids[3], []byte("From: bo@example.org\r\n\r\nheld\r\n"), store.BodyFacts{}))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if got, want := s.askedFor(), []model.MessageID{ids[2], ids[0], ids[1], ids[5]}; !slices.Equal(got, want) {
		t.Fatalf("fetched ahead %v, want %v", got, want)
	}
	if s.spaced != 4 || s.atOnce != 0 {
		t.Errorf("%d fetches as requests that can wait and %d at once, want all 4 able to wait", s.spaced, s.atOnce)
	}
	c.prefetch(ctx(), s)
	if got := s.askedFor(); len(got) != 0 {
		t.Errorf("fetched again what is held: %v", got)
	}
}

func TestFetchingAheadStopsWhenTheServerAsksToWaitAndGoesOnFromThereNextTime(t *testing.T) {
	t.Parallel()
	for name, stop := range map[string]error{
		"unavailable": &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindUnavailable, Code: "UNAVAILABLE"}},
		"lost":        &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet}},
		// A NO the server says itself, a limit or a quota, is no failure of one message.
		"limit": &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Code: "LIMIT", Text: "Too much downloaded"}},
		"alert": &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Code: "ALERT", Text: "Bandwidth exceeded"}},
		"429":   &SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindThrottled, Status: 429}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			s := h.ahead()
			ids := h.hold(
				heldRow{kind: model.FolderInbox, uid: 1, days: 1},
				heldRow{kind: model.FolderInbox, uid: 2, days: 2},
				heldRow{kind: model.FolderInbox, uid: 3, days: 3},
			)
			s.answer = func(id model.MessageID) (int, error) {
				if id == ids[1] {
					return 0, stop
				}
				return 0, nil
			}
			clock := &testClock{now: fixedNow}
			c, _ := h.coordinator(clock.shape)
			c.prefetch(ctx(), s)
			if got, want := s.askedFor(), ids[:2]; !slices.Equal(got, want) {
				t.Fatalf("fetched ahead %v, want %v and no more", got, want)
			}
			s.answer = nil
			c.prefetch(ctx(), s)
			if got := s.askedFor(); len(got) != 0 {
				t.Fatalf("asked again at once after the stop: %v", got)
			}
			clock.add(time.Second)
			c.prefetch(ctx(), s)
			if got, want := s.askedFor(), ids[1:]; !slices.Equal(got, want) {
				t.Fatalf("the next time fetched %v, want %v", got, want)
			}
		})
	}
}

func TestAMessageThatCannotBeHadHoldsBackNoOther(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderInbox, uid: 2, days: 2},
	)
	s.answer = func(id model.MessageID) (int, error) {
		if id == ids[0] {
			return 0, &SyncError{Kind: KindIMAP, Err: imap.ErrMessageGone}
		}
		return 0, nil
	}
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids) {
		t.Fatalf("fetched ahead %v, want %v", got, ids)
	}
	if !h.hasBody(ids[1]) {
		t.Error("the second message has no body")
	}
}

func TestAMessageOverTheSizeCapIsNotFetchedAheadAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderInbox, uid: 2, days: 2},
	)
	s.answer = func(id model.MessageID) (int, error) {
		if id == ids[0] {
			return 0, errBodyTooLarge
		}
		return 0, nil
	}
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids) {
		t.Fatalf("fetched ahead %v, want %v", got, ids)
	}
	c.prefetch(ctx(), s)
	if got := s.askedFor(); len(got) != 0 {
		t.Errorf("asked again for %v", got)
	}
	if h.hasBody(ids[0]) {
		t.Error("the large message's body is held")
	}
}

// bigBody is a body of just over 1 MB.
var bigBody = append([]byte("From: bo@example.org\r\n\r\n"), make([]byte, 1<<20)...)

// At the owner's total the oldest bodies held make room for newer mail: only the body goes, and
// never that of a message with a change waiting for its server.
func TestAtTheTotalTheOldestBodiesMakeRoomForNewerMail(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderInbox, uid: 2, days: 30, read: true},
		heldRow{kind: model.FolderInbox, uid: 3, days: 40, read: true},
	)
	fresh, old, changed := ids[0], ids[1], ids[2]
	must(t, h.store.SetBody(ctx(), old, bigBody, store.BodyFacts{}))
	must(t, h.store.SetBody(ctx(), changed, bigBody, store.BodyFacts{}))
	h.enqueue(model.SetFlagged(changed, true))
	// Both bodies come to just over 2 MB.
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 2))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	// The old body went for the fresh one, and is not fetched ahead again (it comes when opened).
	if got := s.askedFor(); !slices.Equal(got, []model.MessageID{fresh}) || !h.hasBody(fresh) {
		t.Fatalf("fetched ahead %v", got)
	}
	if h.hasBody(old) {
		t.Error("the oldest body free to go stayed")
	}
	if row, err := h.store.Message(ctx(), old); err != nil || row.Subject != "Hej" {
		t.Errorf("the row went with its body: %+v %v", row, err)
	}
	if !h.hasBody(changed) {
		t.Error("the body of a message with a change waiting went")
	}
}

// Under the total nothing is dropped; and no newer body goes for older mail.
func TestNothingGoesUnderTheTotalNorForOlderMail(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 30},
		heldRow{kind: model.FolderInbox, uid: 2, days: 2, read: true},
	)
	older, newer := ids[0], ids[1]
	must(t, h.store.SetBody(ctx(), newer, bigBody, store.BodyFacts{}))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 1))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if got := s.askedFor(); len(got) != 0 || !h.hasBody(newer) {
		t.Fatalf("made room for older mail: asked %v", got)
	}
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 2))
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, []model.MessageID{older}) || !h.hasBody(newer) {
		t.Fatalf("under the total: asked %v", got)
	}
}

// The total is every account's: one account's bodies leave the other none.
func TestTheTotalCountsEveryAccountsBodies(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	other := model.NewAccount(model.NewAccountID(), "bo@example.org", h.account.IMAP, h.account.SMTP)
	must(t, h.store.SaveAccount(ctx(), other))
	must(t, h.store.ReplaceFolders(ctx(), other.ID, []model.Folder{
		{Account: other.ID, Path: "INBOX", Name: "Inbox", Kind: model.FolderInbox, UIDValidity: 1}}))
	folders, err := h.store.Folders(ctx(), other.ID)
	must(t, err)
	hers, err := h.store.UpsertMessages(ctx(), folders[0].ID, []model.MessageRow{{UID: 1, Thread: "tz",
		From: model.Address{Email: "bo@example.org"}, Subject: "Hers", Date: daysAgo(0.5), InboxClass: model.InboxFocused}})
	must(t, err)
	must(t, h.store.SetBody(ctx(), hers[0], bigBody, store.BodyFacts{}))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 1))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if got := s.askedFor(); len(got) != 0 || h.hasBody(ids[0]) {
		t.Fatalf("fetched ahead past the other account's: %v", got)
	}
}

func TestTheOwnersLargestMessageIsTheCapAskedWith(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	must(t, h.store.SetDeviceFetchAheadMessageMB(ctx(), 3))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !slices.Equal(s.limits, []int{3 << 20}) {
		t.Errorf("asked with limits %v, want 3 MB", s.limits)
	}
}

// A message over the cap is asked for again once the owner raises it.
func TestARaisedCapAsksAgainForWhatWasTooLarge(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	s.answer = func(model.MessageID) (int, error) { return 0, errBodyTooLarge }
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids) {
		t.Fatalf("asked %v, want once", got)
	}
	s.answer = nil
	must(t, h.store.SetDeviceFetchAheadMessageMB(ctx(), 50))
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids) || !h.hasBody(ids[0]) {
		t.Fatalf("after the cap was raised: %v", got)
	}
}

func TestNothingIsFetchedAheadWhileTheOwnerHasItOff(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	must(t, h.store.SetDeviceFetchAheadOn(ctx(), false))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if got := s.askedFor(); len(got) != 0 {
		t.Fatalf("fetched ahead while off: %v", got)
	}
	must(t, h.store.SetDeviceFetchAheadOn(ctx(), true))
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids) {
		t.Fatalf("on again: %v", got)
	}
}

// On a metered connection bodies are fetched ahead unless the owner said not to there.
func TestAMeteredConnectionFetchesAheadOnlyWhenTheOwnerAllowsIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	first := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	c, _ := h.coordinator()
	c.SetMetered(true)
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, first) {
		t.Fatalf("metered and allowed: %v", got)
	}
	second := h.hold(heldRow{kind: model.FolderInbox, uid: 2, days: 2})
	must(t, h.store.SetDeviceFetchAheadOnMetered(ctx(), false))
	c.prefetch(ctx(), s)
	if got := s.askedFor(); len(got) != 0 {
		t.Fatalf("metered and not allowed: %v", got)
	}
	c.SetMetered(false)
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, second) {
		t.Fatalf("no longer metered: %v", got)
	}
}

// The owner's sync window is what is fetched ahead.
func TestTheOwnersWindowIsWhatIsFetchedAhead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderInbox, uid: 2, days: 100},
	)
	c, _ := h.coordinator()
	must(t, h.store.SetDeviceSyncWindowDays(ctx(), 30))
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids[:1]) {
		t.Fatalf("a 30-day window: %v", got)
	}
	must(t, h.store.SetDeviceSyncWindowDays(ctx(), 120))
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids[1:]) {
		t.Fatalf("a 120-day window: %v", got)
	}
}

// An invitation fetched ahead in the Inbox goes to the calendar's intake; one elsewhere waits until
// it is read, as before.
func TestAnInboxInvitationFetchedAheadGoesToTheIntake(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderInbox, uid: 2, days: 2, invitation: true},
		heldRow{kind: model.FolderSent, uid: 1, days: 3, invitation: true},
	)
	comp := &companion{}
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Companion = comp })
	c.prefetch(ctx(), s)
	if got := s.askedFor(); len(got) != 3 {
		t.Fatalf("fetched ahead %v", got)
	}
	comp.mu.Lock()
	defer comp.mu.Unlock()
	if !slices.Equal(comp.fetched, ids[1:2]) {
		t.Errorf("the intake was given %v, want %v", comp.fetched, ids[1:2])
	}
}

// Once started, an account's synced mail has its bodies fetched without being opened.
func TestAStartedAccountsMailHasItsBodiesFetchedAhead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("one"), "INBOX")
	h.imap.Deliver(mail("two"), "INBOX", `\Seen`)
	h.imap.Deliver(mail("sent"), "Sent", `\Seen`)
	c, _ := h.coordinator()
	h.start(c)
	held := func(kind model.FolderKind, n int) bool {
		folders, err := h.store.Folders(ctx(), h.account.ID)
		if err != nil || !slices.ContainsFunc(folders, func(f model.Folder) bool { return f.Kind == kind }) {
			return false
		}
		rows := h.rows(kind)
		return len(rows) == n && !slices.ContainsFunc(rows, func(r model.MessageRow) bool { return !r.HasBody })
	}
	wait.Until(t, "bodies not fetched ahead: inbox", func() bool { return held(model.FolderInbox, 2) && held(model.FolderSent, 1) })
}

// Over IMAP a body over the cap is not fetched: the server's size says so first.
func TestAnIMAPMessageOverTheCapIsLeftOnTheServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	big := msg{subject: "big", body: strings.Repeat("abcdefgh", 4000)}.bytes()
	h.imap.Deliver(big, "INBOX")
	h.imap.Deliver(mail("small"), "INBOX")
	s := h.synced()
	var bigID, smallID model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		if r.Subject == "big" {
			bigID = r.ID
		} else {
			smallID = r.ID
		}
	}
	if _, err := s.prefetchBody(ctx(), bigID, 16384); !errors.Is(err, errBodyTooLarge) {
		t.Fatalf("a body over the cap: %v", err)
	}
	if h.hasBody(bigID) {
		t.Error("the large body is held")
	}
	k, err := s.prefetchBody(ctx(), smallID, 16384)
	if err != nil || k.bytes == 0 || !h.hasBody(smallID) {
		t.Fatalf("a body under the cap: %+v, %v", k, err)
	}
	if k, err := s.prefetchBody(ctx(), smallID, 16384); err != nil || k.bytes != 0 {
		t.Errorf("a body held is fetched again: %+v, %v", k, err)
	}
}

// A server that gives no size has its bodies fetched ahead all the same, held to the cap by what
// is read; a body larger than a range comes whole, range by range.
func TestAnIMAPBodyIsReadInRangesHeldToTheCapWithoutASize(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	large := msg{subject: "large", body: strings.Repeat("abcdefgh", prefetchChunk/8*2+100)}.bytes()
	h.imap.Deliver(large, "INBOX")
	h.imap.Deliver(mail("small"), "INBOX")
	h.imap.OmitSizes()
	s := h.synced()
	id := map[string]model.MessageID{}
	for _, r := range h.rows(model.FolderInbox) {
		id[r.Subject] = r.ID
	}
	if _, err := s.prefetchBody(ctx(), id["large"], prefetchChunk); !errors.Is(err, errBodyTooLarge) || h.hasBody(id["large"]) {
		t.Fatalf("over the cap without a size: %v", err)
	}
	if k, err := s.prefetchBody(ctx(), id["small"], prefetchChunk); err != nil || k.bytes == 0 {
		t.Fatalf("under the cap without a size: %+v %v", k, err)
	}
	k, err := s.prefetchBody(ctx(), id["large"], 4*prefetchChunk)
	must(t, err)
	body, err := h.store.Body(ctx(), id["large"])
	must(t, err)
	if k.bytes != len(large) || !bytes.Equal(body, large) {
		t.Fatalf("kept %d bytes of %d", len(body), len(large))
	}
}

// Over Graph a body over the cap is not kept.
func TestAGraphMessageOverTheCapIsLeftOnTheServer(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	m := g.message("Big", fixedNow.Add(-time.Hour))
	m.MIME = []byte("From: Ann <ann@example.org>\r\nSubject: Big\r\n\r\n" + strings.Repeat("abcdefgh", 1000) + "\r\n")
	g.graph.PutMail(g.folders["inbox"], m)
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	rows := g.rows(model.FolderInbox)
	if len(rows) != 1 {
		t.Fatalf("rows %+v", rows)
	}
	if _, err := fetchOneAhead(s, rows[0].ID, 4096); !errors.Is(err, errBodyTooLarge) {
		t.Fatalf("a body over the cap: %v", err)
	}
	if row, err := g.store.Message(ctx(), rows[0].ID); err != nil || row.HasBody {
		t.Errorf("row %+v, %v", row, err)
	}
	if k, err := fetchOneAhead(s, rows[0].ID, 1<<20); err != nil || k.bytes != len(m.MIME) {
		t.Errorf("under the cap: %+v, %v", k, err)
	}
}

func (h *harness) hasBody(id model.MessageID) bool {
	h.t.Helper()
	row, err := h.store.Message(ctx(), id)
	must(h.t, err)
	return row.HasBody
}

// running gives c a run of its own, as Start does, with s as the account's syncer and nothing
// watched; the run ends with the test, and its goroutines with it.
func (h *harness) running(c *Coordinator, s mailSyncer) {
	h.t.Helper()
	run, stop := context.WithCancel(context.Background())
	c.mu.Lock()
	c.run, c.stop = run, stop
	c.entries[h.account.ID] = &entry{account: h.account, syncer: s}
	c.mu.Unlock()
	h.t.Cleanup(func() {
		stop()
		c.Wait()
	})
}

// replace makes s the account's syncer, as an account edit does.
func (c *Coordinator) replace(id model.AccountID, s mailSyncer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[id].syncer = s
}

// passes counts the passes of fetching ahead that ended.
type passes struct {
	mu sync.Mutex
	n  int
}

func (p *passes) ended(model.AccountID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n++
}

func (p *passes) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.n
}

// Cues while a pass runs fold into one more pass, on the account's syncer of the moment: a pass
// whose syncer was replaced ends, and the next goes on the new one.
func TestCuesDuringAPassFoldIntoOneMoreOnTheSyncerOfTheMoment(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	first := h.ahead()
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1}, heldRow{kind: model.FolderInbox, uid: 2, days: 2})
	entered, release := make(chan struct{}), make(chan struct{})
	first.answer = func(model.MessageID) (int, error) {
		close(entered)
		<-release
		return 0, &SyncError{Kind: KindIMAP, Err: imap.ErrMessageGone}
	}
	c, _ := h.coordinator()
	ended := &passes{}
	c.afterPrefetch = ended.ended
	h.running(c, first)
	c.prefetchSoon(h.account.ID)
	<-entered
	c.prefetchSoon(h.account.ID)
	c.prefetchSoon(h.account.ID)
	second := &aheadSyncer{account: h.account, store: h.store}
	c.replace(h.account.ID, second)
	close(release)
	wait.Until(t, "two passes to end", func() bool { return ended.count() == 2 })
	if got := first.askedFor(); !slices.Equal(got, ids[:1]) {
		t.Errorf("the replaced syncer was asked %v", got)
	}
	if got := second.askedFor(); !slices.Equal(got, ids[1:]) || !h.hasBody(ids[1]) {
		t.Fatalf("the syncer of the moment fetched %v", got)
	}
	// The account's passes are over once it is no longer fetching ahead: a third cue not folded in
	// would have kept it at it.
	wait.Until(t, "the passes to be over", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.prefetching[h.account.ID]
	})
	if n := ended.count(); n != 2 {
		t.Errorf("%d passes for three cues", n)
	}
}

// A pause during a pass ends it at once: the pause drains.
func TestAPauseDuringAPassEndsIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1}, heldRow{kind: model.FolderInbox, uid: 2, days: 2})
	entered := make(chan struct{})
	s.waits = func(ctx context.Context) {
		close(entered)
		<-ctx.Done()
	}
	c, _ := h.coordinator()
	h.running(c, s)
	c.prefetchSoon(h.account.ID)
	<-entered
	// The pass's fetch waits until its ctx ends: a pause that did not end the pass would not drain.
	must(t, c.Pause(wait.Context(t)))
	if got := s.askedFor(); len(got) != 1 {
		t.Errorf("asked %v after the pause", got)
	}
}

// Once the connection is no longer metered, a started coordinator fetches what waited.
func TestWhatWaitedOnAMeteredConnectionComesOnceItIsNot(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	must(t, h.store.SetDeviceFetchAheadOnMetered(ctx(), false))
	c, _ := h.coordinator()
	ended := &passes{}
	c.afterPrefetch = ended.ended
	h.running(c, s)
	c.SetMetered(true)
	c.prefetchSoon(h.account.ID)
	wait.Until(t, "the pass never ended", func() bool { return ended.count() == 1 })
	if got := s.askedFor(); len(got) != 0 || h.hasBody(ids[0]) {
		t.Fatalf("fetched ahead on a metered connection: %v", got)
	}
	c.SetMetered(false)
	wait.Until(t, "the body never came", func() bool { return h.hasBody(ids[0]) })
}

// What is kept of an account that went is let go of with it.
func TestAnAccountGoneTakesWhatWasKeptOfItsBodies(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	c, _ := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	c.markRefused(h.account.ID, 7)
	must(t, h.store.RemoveAccount(ctx(), h.account.ID))
	must(t, c.AccountsChanged(ctx()))
	if c.isRefused(h.account.ID, 7) {
		t.Fatal("the account's refused messages are kept")
	}
}
