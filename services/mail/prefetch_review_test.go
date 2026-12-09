// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// largeMail is a message of about one and a half ranges.
func largeMail(subject string) []byte {
	return msg{subject: subject, body: strings.Repeat("abcdefgh", prefetchChunk/8*3/2)}.bytes()
}

// inboxIDs is the harness's Inbox messages by subject.
func (h *harness) inboxIDs() map[string]model.MessageID {
	h.t.Helper()
	out := map[string]model.MessageID{}
	for _, r := range h.rows(model.FolderInbox) {
		out[r.Subject] = r.ID
	}
	return out
}

// A size the server gives is exact (RFC 3501 › 2.3.4): a body whose bytes come to another length
// (an estimate, Exchange's, or 0) keeps no body, and the message is not asked for ahead again; it
// comes when it is opened.
func TestASizeThatDisagreesKeepsNoBodyAndIsNotAskedAgain(t *testing.T) {
	t.Parallel()
	for _, size := range []int{prefetchChunk - 1, 0, prefetchChunk * 2} {
		h := newHarness(t)
		h.imap.Deliver(largeMail("large"), "INBOX")
		h.imap.ReportSizesAs(size)
		s := h.synced()
		id := h.inboxIDs()["large"]
		c, _ := h.coordinator()
		c.prefetch(ctx(), s)
		if h.hasBody(id) {
			t.Fatalf("size %d: a body kept whose length disagrees", size)
		}
		ids, err := h.store.BodiesToFetch(ctx(), h.account.ID, daysAgo(90), fixedNow, store.MaxFetchAheadMessageMB, nil, 10)
		must(t, err)
		if slices.Contains(ids, id) {
			t.Errorf("size %d: asked for ahead again", size)
		}
	}
}

// A server that answers the whole message for a range is held to the cap by what it sent; one
// that answers a range from another place keeps nothing.
func TestARangeTheServerDoesNotKeepToKeepsNoWrongBody(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	large := largeMail("large")
	h.imap.Deliver(large, "INBOX")
	h.imap.Deliver(mail("small"), "INBOX")
	h.imap.OmitSizes()
	h.imap.IgnoreRanges()
	s := h.synced()
	ids := h.inboxIDs()
	if _, err := s.prefetchBody(ctx(), ids["large"], prefetchChunk); !errors.Is(err, errBodyTooLarge) || h.hasBody(ids["large"]) {
		t.Fatalf("the whole answered past the cap: %v", err)
	}
	if k, err := s.prefetchBody(ctx(), ids["small"], prefetchChunk); err != nil || k.bytes == 0 {
		t.Fatalf("the whole answered under the cap: %+v %v", k, err)
	}

	h2 := newHarness(t)
	h2.imap.Deliver(large, "INBOX")
	h2.imap.AnswerRangesFromTheStart()
	s2 := h2.synced()
	id := h2.inboxIDs()["large"]
	_, err := s2.prefetchBody(ctx(), id, 4*prefetchChunk)
	if err == nil || h2.hasBody(id) {
		t.Fatalf("a range from the start kept as the next: %v", err)
	}
	if stopsPass(err) {
		t.Errorf("a range from another place stops every message: %v", err)
	}
}

// A refusal of one message for good (a NO of its own, a Graph failure for its MIME) leaves that
// message and goes on, and that message is not asked for again in this run.
func TestAMessageTheServerRefusesIsLeftAndThePassGoesOn(t *testing.T) {
	t.Parallel()
	for name, refusal := range map[string]error{
		"no":        &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Text: "Some messages could not be FETCHed (Failure)"}},
		"serverbug": &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Code: "SERVERBUG", Text: "Internal error"}},
		"graph 500": &SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindStatus, Status: 500, Code: "ErrorMimeContentConversionFailed"}},
		"graph 400": &SyncError{Kind: KindGraph, Err: &graph.Error{Kind: graph.KindStatus, Status: 400}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			s := h.ahead()
			ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1}, heldRow{kind: model.FolderInbox, uid: 2, days: 2})
			s.answer = func(id model.MessageID) (int, error) {
				if id == ids[0] {
					return 0, refusal
				}
				return 0, nil
			}
			c, _ := h.coordinator()
			c.prefetch(ctx(), s)
			if got := s.askedFor(); !slices.Equal(got, ids) || !h.hasBody(ids[1]) {
				t.Fatalf("asked %v", got)
			}
			c.prefetch(ctx(), s)
			if got := s.askedFor(); len(got) != 0 {
				t.Errorf("asked again for %v", got)
			}
		})
	}
}

// A message found too large is not asked for again by the next engine either.
func TestATooLargeMarkOutlivesARestart(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1})
	s.answer = func(model.MessageID) (int, error) { return 0, errBodyTooLarge }
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	again, _ := h.coordinator()
	again.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids) {
		t.Fatalf("asked %v, want once", got)
	}
}

// Turning fetching ahead off, or the connection turning metered, stops a pass at the next message.
func TestASettingChangedDuringAPassStopsItAtTheNextMessage(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*harness, *Coordinator){
		"off":     func(h *harness, _ *Coordinator) { must(h.t, h.store.SetFetchAheadOn(ctx(), false)) },
		"metered": func(_ *harness, c *Coordinator) { c.SetMetered(true) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			s := h.ahead()
			ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1}, heldRow{kind: model.FolderInbox, uid: 2, days: 2})
			must(t, h.store.SetFetchAheadOnMetered(ctx(), false))
			c, _ := h.coordinator()
			s.answer = func(model.MessageID) (int, error) {
				change(h, c)
				return 0, nil
			}
			c.prefetch(ctx(), s)
			if got := s.askedFor(); !slices.Equal(got, ids[:1]) {
				t.Fatalf("asked %v after the change", got)
			}
		})
	}
}

// No body goes for a message that then cannot be fetched.
func TestNoBodyGoesForAMessageThatCannotBeFetched(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(heldRow{kind: model.FolderInbox, uid: 1, days: 1}, heldRow{kind: model.FolderInbox, uid: 2, days: 30, read: true})
	must(t, h.store.SetBody(ctx(), ids[1], bigBody, store.BodyFacts{}))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 1))
	s.answer = func(model.MessageID) (int, error) { return 0, errBodyTooLarge }
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if !h.hasBody(ids[1]) {
		t.Fatal("a body went for a message that was too large")
	}
}

// Only bodies of accounts in step with their servers make room: another account's that could not
// be reached keep theirs (it may be the only copy).
func TestOnlyAnAccountInStepGivesUpItsBodies(t *testing.T) {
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
		From: model.Address{Email: "bo@example.org"}, Subject: "Hers", Date: daysAgo(30), InboxClass: model.InboxFocused}})
	must(t, err)
	must(t, h.store.SetBody(ctx(), hers[0], bigBody, store.BodyFacts{}))
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 1))
	c, _ := h.coordinator()
	h.running(c, s)
	c.mu.Lock()
	c.entries[other.ID] = &entry{account: other, syncer: &aheadSyncer{account: other, store: h.store}}
	c.mu.Unlock()
	c.prefetch(ctx(), s)
	if got := s.askedFor(); len(got) != 0 || !h.hasBody(hers[0]) {
		t.Fatalf("an account not in step gave up its body: asked %v", got)
	}
	c.mu.Lock()
	c.settled[other.ID] = StateSynced
	c.mu.Unlock()
	c.prefetch(ctx(), s)
	if got := s.askedFor(); !slices.Equal(got, ids) || h.hasBody(hers[0]) {
		t.Fatalf("an account in step kept its body: asked %v", got)
	}
}

// The twins' bodies count toward the total: a mail held twice leaves no room for older mail.
func TestTwinsCountTowardTheTotal(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	half := msg{subject: "half", date: daysAgo(1), body: strings.Repeat("abcdefgh", (1<<20)/8*6/10)}.bytes()
	h.imap.Deliver(half, "INBOX")
	h.imap.Deliver(msg{subject: "older", date: daysAgo(10)}.bytes(), "INBOX")
	s := h.synced()
	ids := h.inboxIDs()
	row, err := h.store.Message(ctx(), ids["half"])
	must(t, err)
	h.setEmailID(row, "gm:9")
	_, err = h.store.UpsertMessages(ctx(), h.folder(model.FolderTrash).ID, []model.MessageRow{{UID: 5, Thread: row.Thread,
		From: row.From, Subject: row.Subject, Date: row.Date, InboxClass: model.InboxFocused, EmailID: "gm:9"}})
	must(t, err)
	must(t, h.store.SetFetchAheadTotalMB(ctx(), 1))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	if !h.hasBody(ids["half"]) || h.hasBody(ids["older"]) {
		t.Fatalf("half held %v, older held %v", h.hasBody(ids["half"]), h.hasBody(ids["older"]))
	}
}

// passFirst is a syncer whose body a pass fetches just before the owner's fetch of it gets its
// turn, as when the open's row was read before the pass kept the body.
type passFirst struct {
	mailSyncer
	c *Coordinator
}

func (p *passFirst) TakeBody(ctx context.Context, id model.MessageID) (kept, error) {
	p.c.prefetch(ctx, p)
	return p.mailSyncer.TakeBody(ctx, id)
}

// A body a pass fetched goes to the intake once: the owner's fetch that finds it held then hands
// nothing on.
func TestABodyFetchedAheadGoesToTheIntakeOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(invitationMail("Planning"), "INBOX")
	s := h.synced()
	id := h.inboxIDs()["Planning"]
	comp := &companion{}
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Companion = comp })
	h.running(c, &passFirst{mailSyncer: s, c: c})
	must(t, c.FetchBody(ctx(), id))
	comp.mu.Lock()
	defer comp.mu.Unlock()
	if !slices.Equal(comp.fetched, []model.MessageID{id}) {
		t.Errorf("the intake was given %v", comp.fetched)
	}
}

// dropping is a syncer whose first body fetched is let go of again at once, as another account's
// pass making room would.
type dropping struct {
	mailSyncer
	st      *store.Store
	dropped bool
	// always: every body fetched goes again at once.
	always bool
}

func (d *dropping) TakeBody(ctx context.Context, id model.MessageID) (kept, error) {
	k, err := d.mailSyncer.TakeBody(ctx, id)
	if err == nil && (!d.dropped || d.always) {
		d.dropped = true
		_, _, err = d.st.DropOldestBody(ctx, store.DropRule{Before: fixedNow.Add(time.Hour), Now: fixedNow.Add(time.Hour), Accounts: []model.AccountID{d.Account().ID}, Except: nil, Spared: fixedNow.Add(time.Hour)})
	}
	return k, err
}

// An open whose body went between its fetch and its reading fetches it again; one that loses it
// every time fails instead of showing an empty message.
func TestAnOpenWhoseBodyWentMeanwhileFetchesItAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "old", date: daysAgo(30), body: "The plan, as agreed."}.bytes(), "INBOX")
	real := h.synced()
	id := h.inboxIDs()["old"]
	c, _ := h.coordinator()
	h.running(c, &dropping{mailSyncer: real, st: h.store})
	o, err := c.Open(ctx(), id)
	must(t, err)
	if !strings.Contains(o.Text, "The plan") {
		t.Fatalf("opened %q", o.Text)
	}
	c.replace(h.account.ID, &dropping{mailSyncer: real, st: h.store, always: true})
	if _, dropped, err := h.store.DropOldestBody(ctx(), store.DropRule{Before: fixedNow.Add(time.Hour), Now: fixedNow.Add(time.Hour), Accounts: []model.AccountID{h.account.ID}, Except: nil, Spared: fixedNow.Add(time.Hour)}); !dropped || err != nil {
		t.Fatalf("the body held was not let go of: %v", err)
	}
	if o, err := c.Open(ctx(), id); err == nil {
		t.Fatalf("an open that never kept its body answered %q", o.Text)
	}
}

// A delta begun before its window was kept counts as begun under the default window.
func TestAGraphDeltaKeptWithoutItsWindowWasTheDefault(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	g.graph.PutMail(g.folders["inbox"], g.message("Recent", daysAgo(1)))
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	must(t, g.store.SetSyncWindowDays(ctx(), 60))
	inbox := g.folder(model.FolderInbox).ID
	gid, link, _, err := g.store.GraphFolder(ctx(), inbox)
	must(t, err)
	must(t, g.store.SetGraphDelta(ctx(), inbox, gid, link, 0))
	before := len(g.graph.Requests())
	g.sync(s, model.FolderInbox)
	for _, r := range g.graph.Requests()[before:] {
		if strings.Contains(r.Path, "/messages/delta") && !strings.Contains(r.Path, "token=") {
			t.Fatalf("a narrower window began a delta again: %s", r.Path)
		}
	}
	must(t, g.store.SetSyncWindowDays(ctx(), 120))
	before = len(g.graph.Requests())
	g.sync(s, model.FolderInbox)
	fresh := slices.ContainsFunc(g.graph.Requests()[before:], func(r graphserver.Request) bool {
		return strings.Contains(r.Path, "/messages/delta") && !strings.Contains(r.Path, "token=")
	})
	if !fresh {
		t.Fatal("a window wider than the default began no delta")
	}
}
