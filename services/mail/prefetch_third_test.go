// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// What stops a pass, and what is a refusal of one message alone.
func TestWhatStopsAPass(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		err   error
		stops bool
	}{
		"gone":         {&SyncError{Kind: KindIMAP, Err: imap.ErrMessageGone}, false},
		"no":           {&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Text: "could not be FETCHed"}}, false},
		"bad":          {&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindBad, Text: "not connected"}}, false},
		"limit":        {&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Code: "LIMIT"}}, true},
		"unavailable":  {&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindUnavailable, Code: "UNAVAILABLE"}}, true},
		"net":          {&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet}}, true},
		"sign-in":      {&SyncError{Kind: KindNeedsSignIn}, true},
		"graph 404":    {&SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindNotFound}}, false},
		"graph 502":    {&SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindStatus, Status: 502}}, false},
		"graph 429":    {&SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindThrottled, Status: 429}}, true},
		"not on":       {ErrNotOnServer, false},
		"store":        {&SyncError{Kind: KindStore, Err: errors.New("disk")}, true},
		"other folder": {&folderRefusal{err: &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Code: "NONEXISTENT"}}}, false},
	} {
		if got := stopsPass(c.err); got != c.stops {
			t.Errorf("%s: stops %v, want %v", name, got, c.stops)
		}
	}
}

// A server that refuses every message without a code (Exchange Online's BAD, a throttle without
// RFC 5530's codes) stops the pass after three in a row, and waits as a throttle does.
func TestRefusalsInARowStopThePass(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	var rows []heldRow
	for i := range 6 {
		rows = append(rows, heldRow{kind: model.FolderInbox, uid: uint32(i + 1), days: float64(i + 1)})
	}
	ids := h.hold(rows...)
	s.answer = func(model.MessageID) (int, error) {
		return 0, &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindBad, Text: "User is authenticated but not connected"}}
	}
	clock := &testClock{now: fixedNow}
	c, _ := h.coordinator(clock.shape)
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids[:refusalsInARow]) {
		t.Fatalf("asked %v", got)
	}
	c.prefetch(ctx(), s)
	if got := s.askedFor(); len(got) != 0 {
		t.Fatalf("asked again at once: %v", got)
	}
}

// A message refused is asked for again an hour later.
func TestARefusedMessageIsAskedForAgainAfterAWhile(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	refuse := true
	s.answer = func(model.MessageID) (int, error) {
		if refuse {
			return 0, &SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindStatus, Status: 502}}
		}
		return 0, nil
	}
	clock := &testClock{now: fixedNow}
	c, _ := h.coordinator(clock.shape)
	c.prefetch(ctx(), s)
	refuse = false
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids) {
		t.Fatalf("asked %v, want once within the hour", got)
	}
	clock.add(refusedFor)
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids) || !h.hasBody(ids[0]) {
		t.Fatalf("after the hour: %v", got)
	}
}

// A folder the server will not open (NO [NONEXISTENT], [NOPERM]) is left for the pass: one
// refusal, not one per message, and the other folders go on.
func TestAFolderTheServerWillNotOpenIsLeftForThePass(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "sent one", date: daysAgo(1)}.bytes(), "Sent", `\Seen`)
	h.imap.Deliver(msg{subject: "sent two", date: daysAgo(2)}.bytes(), "Sent", `\Seen`)
	h.imap.Deliver(msg{subject: "in", date: daysAgo(3)}.bytes(), "INBOX")
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	for _, kind := range []model.FolderKind{model.FolderInbox, model.FolderSent} {
		must(t, s.SyncFolder(ctx(), h.folder(kind).ID))
	}
	sentRow := h.rows(model.FolderSent)[0]
	h.imap.Refuse("SELECT", "Sent", "NO [NONEXISTENT]", 0)
	if _, err := s.prefetchBody(ctx(), sentRow.ID, prefetchChunk); !errors.As(err, new(*folderRefusal)) {
		t.Fatalf("a SELECT refused: %v", err)
	}
	counting := &countingSyncer{mailSyncer: s}
	c, _ := h.coordinator()
	c.prefetch(ctx(), counting)
	if !h.hasBody(h.inboxIDs()["in"]) {
		t.Error("the Inbox was left with the folder")
	}
	if n := counting.asked(h.folder(model.FolderSent).ID, h.store); n != 1 {
		t.Errorf("the folder refused was asked %d times", n)
	}
}

// countingSyncer counts the bodies asked of a syncer.
type countingSyncer struct {
	mailSyncer
	mu  sync.Mutex
	ids []model.MessageID
}

func (c *countingSyncer) FetchAhead(ctx context.Context, folder model.FolderID, ids []model.MessageID, ask aheadAsk) (int, error) {
	each := ask.Each
	ask.Each = func(id model.MessageID, k kept, err error) bool {
		c.mu.Lock()
		c.ids = append(c.ids, id)
		c.mu.Unlock()
		return each(id, k, err)
	}
	return c.mailSyncer.FetchAhead(ctx, folder, ids, ask)
}

func (c *countingSyncer) asked(folder model.FolderID, st *store.Store) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, id := range c.ids {
		if row, err := st.Message(ctx(), id); err == nil && row.Folder == folder {
			n++
		}
	}
	return n
}

// Passes of two accounts at once keep the total between them, give or take one message each. The
// accounts are on two servers: two on one take turns (TestAccountsOnOneServerTakeTurnsFetchingAhead).
func TestPassesOfTwoAccountsAtOnceKeepTheTotal(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	s.body = bigBody
	var mine []heldRow
	// Unread and read Inbox mail and Sent mail, mixed in age.
	for i := range 8 {
		kind := model.FolderInbox
		if i%3 == 2 {
			kind = model.FolderSent
		}
		mine = append(mine, heldRow{kind: kind, uid: uint32(i + 1), days: float64(i + 1), read: i%3 != 0})
	}
	h.hold(mine...)
	elsewhere := h.account.IMAP
	elsewhere.Host = "mail.example.org"
	other := model.NewAccount(model.NewAccountID(), "bo@example.org", elsewhere, h.account.SMTP)
	must(t, h.store.SaveAccount(ctx(), other))
	must(t, h.store.ReplaceFolders(ctx(), other.ID, []model.Folder{
		{Account: other.ID, Path: "INBOX", Name: "Inbox", Kind: model.FolderInbox, UIDValidity: 1}}))
	folders, err := h.store.Folders(ctx(), other.ID)
	must(t, err)
	for i := range 8 {
		_, err := h.store.UpsertMessages(ctx(), folders[0].ID, []model.MessageRow{{UID: uint32(i + 1), Thread: model.ThreadID("o" + string(rune('a'+i))),
			From: model.Address{Email: "bo@example.org"}, Subject: "Hers", Date: daysAgo(float64(i) + 1.5), IsRead: i%2 == 0,
			InboxClass: model.InboxFocused}})
		must(t, err)
	}
	hers := &aheadSyncer{account: other, store: h.store, body: bigBody}
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 3))
	c, _ := h.coordinator()
	h.running(c, s)
	c.mu.Lock()
	c.entries[other.ID] = &entry{account: other, syncer: hers}
	// Neither has synced: each pass makes room only from its own account's bodies.
	c.mu.Unlock()
	// Each pass's first fetch waits for the other's: the passes overlap.
	var arrived sync.WaitGroup
	arrived.Add(2)
	for _, a := range []*aheadSyncer{s, hers} {
		var once sync.Once
		a.waits = func(context.Context) {
			once.Do(func() {
				arrived.Done()
				arrived.Wait()
			})
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { c.prefetch(ctx(), s) })
	wg.Go(func() { c.prefetch(ctx(), hers) })
	wg.Wait()
	held, err := h.store.BodyBytes(ctx())
	must(t, err)
	if most := int64(3<<20) + 2*int64(len(bigBody)); held > most {
		t.Fatalf("held %d bytes, more than %d", held, most)
	}
}

// A range that changes between reads (a server making the MIME again for each) keeps no body.
func TestABodyThatChangesBetweenRangesIsRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(largeMail("large"), "INBOX")
	h.imap.ChangeBetweenReads()
	s := h.synced()
	id := h.inboxIDs()["large"]
	_, err := s.prefetchBody(ctx(), id, 4*prefetchChunk)
	if !errors.Is(err, errUnfitAhead) || h.hasBody(id) {
		t.Fatalf("a body that changed: %v, held %v", err, h.hasBody(id))
	}
}

// A server that answers NIL for a range at the end of a message keeps the body when the size it
// gave says that is the end, and keeps none when it gave no size or NIL comes before the end.
func TestANilRangeIsTheEndOnlyAtTheSizeGiven(t *testing.T) {
	t.Parallel()
	exact := msg{subject: "exact"}.bytes()
	exact = append(exact, bytes.Repeat([]byte("x"), prefetchChunk-len(exact))...)
	longer := append(slices.Clone(exact), bytes.Repeat([]byte("y"), prefetchChunk/2)...)
	for name, c := range map[string]struct {
		body  []byte
		back  int
		sized bool
		kept  bool
	}{
		"at the end, sized":   {exact, prefetchOverlap, true, true},
		"at the end, no size": {exact, prefetchOverlap, false, false},
		"before the end":      {longer, len(longer) - (prefetchChunk - prefetchOverlap), true, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.imap.Deliver(c.body, "INBOX")
			h.imap.NilFromTheEnd(c.back)
			if !c.sized {
				h.imap.OmitSizes()
			}
			s := h.synced()
			id := h.inboxIDs()["exact"]
			_, err := s.prefetchBody(ctx(), id, 4*prefetchChunk)
			if h.hasBody(id) != c.kept || (err == nil) != c.kept {
				t.Fatalf("kept %v, %v", h.hasBody(id), err)
			}
		})
	}
}

// A pass whose account went ends, keeps nothing of it, and sets no wait for it.
func TestAPassOfAnAccountGoneEndsAndKeepsNothingOfIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1}, heldRow{kind: model.FolderInbox, uid: 2, days: 2})
	c, _ := h.coordinator()
	h.running(c, s)
	s.answer = func(model.MessageID) (int, error) {
		c.mu.Lock()
		delete(c.entries, h.account.ID)
		c.mu.Unlock()
		return 0, &SyncError{Kind: KindIMAP, Err: imap.ErrMessageGone}
	}
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids[:1]) {
		t.Fatalf("asked %v", got)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, kept := c.refused[h.account.ID]; kept {
		t.Error("refusals kept for an account gone")
	}
	if _, kept := c.aheadPaused[h.account.ID]; kept {
		t.Error("a wait set for an account gone")
	}
}

// A body dated after now goes first when room is made, so a hostile date holds no room.
func TestABodyDatedAfterNowMakesRoomFirst(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderInbox, uid: 2, days: -1825, read: true},
		heldRow{kind: model.FolderInbox, uid: 3, days: 30, read: true},
	)
	must(t, h.store.SetBody(ctx(), ids[1], bigBody, store.BodyFacts{}))
	must(t, h.store.SetBody(ctx(), ids[2], bigBody, store.BodyFacts{}))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 2))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if body, _ := h.store.Body(ctx(), ids[2]); len(body) != len(bigBody) {
		t.Errorf("an older body went before the one dated after now: %d bytes", len(body))
	}
	if body, _ := h.store.Body(ctx(), ids[1]); len(body) == len(bigBody) {
		t.Error("the body dated after now held its room")
	}
}
