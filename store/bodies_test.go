// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// asBeforeTheMove puts every message's body, header block and sealed body back in its row, as a
// store held them before the bodies left the rows, with the move still to do.
func asBeforeTheMove(t *testing.T, s *Store) {
	t.Helper()
	for _, q := range []string{
		`UPDATE message SET body = b.body, header = b.header, sealed_body = b.sealed_body FROM message_body b
			WHERE b.id = message.id`,
		`UPDATE message SET body_bytes = NULL, sealed_state = 0`,
		`DELETE FROM message_body`,
		`UPDATE store_fill SET at = (SELECT COALESCE(MAX(id), 0) + 1 FROM message),
			until = (SELECT COALESCE(MAX(id), 0) FROM message), done = 0 WHERE step = 'bodies'`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if n := rowsHoldingBodies(t, s); n == 0 {
		t.Fatal("no row holds a body before the move")
	}
}

// rowsHoldingBodies is how many message rows hold a body, a header block or a sealed body.
func rowsHoldingBodies(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	mustOK(t, s.db.QueryRow(`SELECT COUNT(*) FROM message WHERE length(body) > 0 OR header IS NOT NULL
		OR sealed_body IS NOT NULL`).Scan(&n))
	return n
}

// moveGroups runs n groups of the body move (all of it when n < 0), each one row; done is
// whether the move is.
func moveGroups(t *testing.T, s *Store, n int) bool {
	t.Helper()
	s.moveSlice = 0
	for i := 0; n < 0 || i < n; i++ {
		done, err := s.moveStep(ctx)
		mustOK(t, err)
		if done {
			return true
		}
	}
	return false
}

// bodyStages are the stages a store's bodies go through: as written now, as held before the
// move, a third of the way into it, and moved.
var bodyStages = []struct {
	name  string
	reach func(t *testing.T, s *Store)
}{
	{"written", func(*testing.T, *Store) {}},
	{"before the move", asBeforeTheMove},
	{"during the move", func(t *testing.T, s *Store) {
		asBeforeTheMove(t, s)
		if moveGroups(t, s, 4) {
			t.Fatal("the move ended in four groups")
		}
	}},
	{"after the move", func(t *testing.T, s *Store) {
		asBeforeTheMove(t, s)
		if !moveGroups(t, s, -1) {
			t.Fatal("the move did not end")
		}
		if n := rowsHoldingBodies(t, s); n != 0 {
			t.Fatalf("%d rows still hold their bodies", n)
		}
	}},
}

// bodiesFixture is a store with mail held with and without bodies, header blocks, opened and
// not, twins and an invitation; its messages, oldest first.
func bodiesFixture(t *testing.T) (*fixture, []model.MessageID) {
	t.Helper()
	f := newFixture(t)
	var rows []model.MessageRow
	for i := range 12 {
		r := msg{uid: uint32(i + 1), minutes: float64(10 * (i + 1)), read: i%3 == 0}.row()
		if i%2 == 0 {
			r.Header = []byte(fmt.Sprintf("Subject: Hej %d\r\nX-Test: %d\r\n", i, i))
		}
		if i == 7 || i == 8 {
			r.EmailID = "gm:twin"
		}
		rows = append(rows, r)
	}
	ids, err := f.s.UpsertMessages(ctx, f.inbox.ID, rows)
	f.must(err)
	for i, id := range ids {
		if i%3 == 2 || i == 7 {
			continue
		}
		raw := []byte(fmt.Sprintf("From: bo@example.org\r\n\r\nbody %d %s\r\n", i, strings.Repeat("x", 100*i)))
		facts := BodyFacts{Read: true, IndexText: fmt.Sprintf("kangaroo%d", i), IsInvitation: i == 4}
		f.must(f.s.SetBody(ctx, id, raw, facts))
	}
	f.must(f.s.MarkOpened(ctx, ids[9:11], minutes(500)))
	return f, ids
}

// What fetching ahead and making room decide (the bodies to fetch, those left to fetch, the space
// held and spared, what goes first to make room) is the same at every stage of the move: a body
// moved out of its row is held, never taken for missing.
func TestBodyStateBeforeTheMove(t *testing.T) {
	t.Parallel()
	var want string
	for _, stage := range bodyStages {
		f, ids := bodiesFixture(t)
		stage.reach(t, f.s)
		since, now := minutes(0), minutes(1000)
		fetch, err := f.s.BodiesToFetch(ctx, f.account.ID, since, now, 100, nil, 100)
		f.must(err)
		fetchIn, err := f.s.BodiesToFetchIn(ctx, f.inbox.ID, since, now, 100, 100)
		f.must(err)
		left, err := f.s.CountBodiesToFetchIn(ctx, f.inbox.ID, since, now, 100)
		f.must(err)
		held, err := f.s.BodyBytes(ctx)
		f.must(err)
		spared, err := f.s.SparedBytes(ctx, minutes(400))
		f.must(err)
		twins, err := f.s.BodyTwins(ctx, ids[8])
		f.must(err)
		rule := DropRule{Before: minutes(1000), Now: now, Accounts: []model.AccountID{f.account.ID}, Spared: minutes(400)}
		can, err := f.s.CanDrop(ctx, rule)
		f.must(err)
		var drops []string
		for range 3 {
			d, ok, err := f.s.DropOldestBody(ctx, rule)
			f.must(err)
			drops = append(drops, fmt.Sprint(d, ok))
		}
		after, err := f.s.BodyBytes(ctx)
		f.must(err)
		refetch, err := f.s.BodiesToFetch(ctx, f.account.ID, since, now, 100, nil, 100)
		f.must(err)
		got := fmt.Sprint(fetch, fetchIn, left, held, spared, twins, can, drops, after, refetch)
		if want == "" {
			want = got
			if held == 0 || len(fetch) == 0 || !can {
				t.Fatalf("the fixture holds no body, or has none to fetch or drop: %s", got)
			}
			continue
		}
		if got != want {
			t.Fatalf("%s: %s\nas written: %s", stage.name, got, want)
		}
	}
}

// A body moved out of its row reads as it did: the raw message, its header block, that it is
// held, its words found by search, its invitation awaiting intake, and parts never kept beside it.
func TestMovedBodyIsHeld(t *testing.T) {
	t.Parallel()
	var want string
	for _, stage := range bodyStages {
		f, msgs := bodiesFixture(t)
		stage.reach(t, f.s)
		var b strings.Builder
		for _, id := range msgs {
			raw, err := f.s.Body(ctx, id)
			f.must(err)
			header, err := f.s.Header(ctx, id)
			f.must(err)
			m, _ := f.message(id)
			fmt.Fprintf(&b, "%d %q %q %v\n", id, raw, header, m.HasBody)
		}
		for i := range msgs {
			fmt.Fprintf(&b, "%v ", ids(f.search(fmt.Sprintf("kangaroo%d", i))))
		}
		invitations, err := f.s.InvitationsAwaitingIntake(ctx, f.account.ID, 10, false)
		f.must(err)
		fmt.Fprintln(&b, invitations)
		// Parts fetched for a message held whole are not kept; for one without a body they are.
		for _, id := range []model.MessageID{msgs[0], msgs[2]} {
			f.must(f.s.SetParts(ctx, id, []Part{{Section: "1", Data: []byte("part")}}))
			parts, err := f.s.Parts(ctx, id)
			f.must(err)
			fmt.Fprintln(&b, len(parts))
		}
		got := b.String()
		if want == "" {
			want = got
			continue
		}
		if got != want {
			t.Fatalf("%s:\n%s\nas written:\n%s", stage.name, got, want)
		}
	}
}

// A body written after the move started, to a row the move has not reached, is kept in the
// bodies' table, and the move leaves it there.
func TestABodyWrittenDuringTheMoveStays(t *testing.T) {
	t.Parallel()
	f, ids := bodiesFixture(t)
	asBeforeTheMove(t, f.s)
	if moveGroups(t, f.s, 1) {
		t.Fatal("the move ended in one group")
	}
	raw := []byte("From: bo@example.org\r\n\r\nwritten during the move\r\n")
	f.must(f.s.SetBody(ctx, ids[2], raw, BodyFacts{}))
	f.must(f.s.SetBody(ctx, ids[0], raw, BodyFacts{}))
	moveGroups(t, f.s, -1)
	for _, id := range []model.MessageID{ids[0], ids[2]} {
		if got, err := f.s.Body(ctx, id); err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("body of %d: %q %v", id, got, err)
		}
	}
	if n := rowsHoldingBodies(t, f.s); n != 0 {
		t.Fatalf("%d rows still hold their bodies", n)
	}
}

// A sealed (encrypted) draft whose body moved out of its row stays sealed: a header sync and an
// edit saved again keep it encrypted, with no plain text in the bodies' table or the file, and it
// reads back as written.
func TestSealedDraftStaysSealedAfterTheMove(t *testing.T) {
	t.Parallel()
	f, _ := sealedFixture(t, true)
	raw := []byte("Subject: Zebrafinch plans\r\n\r\nThe quokka meeting is moved.\r\n")
	row := model.MessageRow{Thread: "d1", Subject: "Zebrafinch plans", Preview: "The quokka meeting",
		InboxClass: model.InboxFocused, Header: []byte("Subject: ...\r\n")}
	id, err := f.keep(Draft{Row: row, Body: raw, Facts: BodyFacts{Read: true, IndexText: "The quokka meeting is moved.",
		Preview: "The quokka meeting", RefreshPreview: true}, Protection: encrypting(), Then: model.ActionSaveDraft})
	f.must(err)
	asBeforeTheMove(t, f.s)
	moveGroups(t, f.s, -1)

	sealedAsWritten := func(when string, text []byte) {
		t.Helper()
		got := f.stored(id)
		var state int
		f.must(f.s.db.QueryRow(`SELECT sealed_state FROM message WHERE id = ?`, int64(id)).Scan(&state))
		if state != 2 || got.sealedBody == nil || len(got.body) != 0 || got.bodyNull || got.subject != "" || got.preview != "" {
			t.Fatalf("%s: held plain (state %d): %+v", when, state, got)
		}
		for _, w := range []string{"zebrafinch", "quokka", "wombat"} {
			if f.indexHolds(w) || f.fileHolds(w) {
				t.Fatalf("%s: %q is held plain", when, w)
			}
		}
		body, err := f.s.Body(ctx, id)
		f.must(err)
		if !bytes.Equal(body, text) {
			t.Fatalf("%s: reads %q", when, body)
		}
	}
	sealedAsWritten("moved", raw)

	// The server's copy of the draft comes back with a header sync.
	synced := row
	synced.ID, synced.Folder, synced.Subject, synced.Preview = id, f.archive.ID, "Zebrafinch plans", "The quokka"
	_, err = f.s.UpsertMessages(ctx, f.archive.ID, []model.MessageRow{synced})
	f.must(err)
	sealedAsWritten("after a header sync", raw)

	edited := []byte("Subject: Zebrafinch plans\r\n\r\nThe quokka meeting is moved; the wombat comes too.\r\n")
	row.ID = id
	_, err = f.keep(Draft{Row: row, Body: edited, Facts: BodyFacts{Read: true, IndexText: "The quokka meeting; the wombat",
		Preview: "The quokka meeting", RefreshPreview: true}, Protection: encrypting(), Then: model.ActionSaveDraft})
	f.must(err)
	sealedAsWritten("edited and saved again", edited)

	if n, err := f.s.SealHeld(ctx, 10); err != nil || n != 0 {
		t.Fatalf("taken for held plain: %d %v", n, err)
	}
	// Kept with no fingerprints (Plus started since), it is found to have them made, as a draft.
	_, err = f.s.db.Exec(`DELETE FROM sealed_word WHERE message = ?`, int64(id))
	f.must(err)
	unindexed, _, err := f.s.Unindexed(ctx, 0, 10)
	f.must(err)
	if len(unindexed) != 1 || unindexed[0].ID != id || !unindexed[0].Draft {
		t.Fatalf("unindexed: %+v", unindexed)
	}
	// Its saves sent, under another device's key it is a draft that cannot be opened.
	_, err = f.s.db.Exec(`DELETE FROM pending_action`)
	f.must(err)
	f.s.SetSealer(keyedSealer{&fakeSealer{key: 8, indexes: true}, true})
	lost, _, err := f.s.Unopenable(ctx, 0, 10)
	f.must(err)
	if len(lost) != 1 || lost[0].ID != id || !lost[0].Draft {
		t.Fatalf("unopenable under another key: %+v", lost)
	}
}

// The move resumes where it stopped: a store closed and opened again halfway goes on from there,
// moving each row once.
func TestBodyMoveResumes(t *testing.T) {
	t.Parallel()
	f, _ := bodiesFixture(t)
	asBeforeTheMove(t, f.s)
	before := rowsHoldingBodies(t, f.s)
	moveGroups(t, f.s, 3)
	mid := rowsHoldingBodies(t, f.s)
	if mid >= before {
		t.Fatalf("three groups moved nothing: %d then %d", before, mid)
	}
	mustOK(t, f.s.Close())
	f.s = open(t, f.path)
	var steps int
	for steps = 1; !moveGroups(t, f.s, 1); steps++ {
		if steps > 100 {
			t.Fatal("the move never ended")
		}
	}
	if n := rowsHoldingBodies(t, f.s); n != 0 {
		t.Fatalf("%d rows still hold their bodies", n)
	}
	var total int
	mustOK(t, f.s.db.QueryRow(`SELECT COUNT(*) FROM message`).Scan(&total))
	if steps > total-3+1 {
		t.Fatalf("%d groups after the restart for %d rows: rows moved twice", steps, total)
	}
}

// The upkeep waits while the store's disk is short of room for the next group of the move (four
// times the last group's bytes, and 64 MB), and goes on once there is room.
func TestUpkeepPausesWhenLowOnSpace(t *testing.T) {
	t.Parallel()
	f, _ := bodiesFixture(t)
	asBeforeTheMove(t, f.s)
	f.s.moveSlice = 0
	f.s.lowSpaceWait = time.Millisecond
	var free atomic.Int64
	free.Store(spaceMargin - 1)
	// asked counts the looks at the disk: a second look means the first found it short and the
	// upkeep waited, the move not begun.
	var asked atomic.Int32
	freeSpace := func() (int64, error) {
		asked.Add(1)
		return free.Load(), nil
	}
	moved := make(chan int, 1000)
	f.s.WatchGate(func(e GateEvent) {
		if e.Op == opMoveBodies && e.Leave {
			moved <- 1
		}
	})
	t.Cleanup(func() { f.s.WatchGate(nil) })
	done := make(chan error, 1)
	run, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		done <- f.s.RunUpkeep(run, UpkeepOptions{FreeSpace: freeSpace})
	}()
	wait.Until(t, "the disk looked at again", func() bool { return asked.Load() >= 2 })
	select {
	case <-moved:
		t.Fatal("the move went on with no room")
	case err := <-done:
		t.Fatalf("the upkeep ended with no room: %v", err)
	default:
	}
	free.Store(1 << 40)
	wait.Recv(t, "the move went on with room", moved)
	if err := wait.Recv(t, "the upkeep's end", done); err != nil {
		t.Fatal(err)
	}
	if n := rowsHoldingBodies(t, f.s); n != 0 {
		t.Fatalf("%d rows still hold their bodies", n)
	}
	// With a group's bytes known, the room asked is four times them besides the margin.
	asBeforeTheMove(t, f.s)
	f.s.lastGroupBytes.Store(1 << 20)
	free.Store(spaceMargin + 3<<20)
	for len(moved) > 0 {
		<-moved
	}
	asked.Store(0)
	run2, stop2 := context.WithCancel(ctx)
	go func() {
		done <- f.s.RunUpkeep(run2, UpkeepOptions{FreeSpace: freeSpace})
	}()
	wait.Until(t, "the disk looked at again", func() bool { return asked.Load() >= 2 })
	if len(moved) > 0 {
		t.Fatal("the move went on with room for less than four groups")
	}
	stop2()
	mustOK(t, wait.Recv(t, "the upkeep's end", done))
}

// A draft to be encrypted, held plain from before the store had a sealer and moved out of its row
// so, is stored encrypted whole by the sealing job: its body is read from where it moved, and no
// plain text is left in the bodies' table or the file.
func TestAPlainDraftMovedIsSealedWhole(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	raw := []byte("Subject: Quokka\r\n\r\nThe numbat text")
	id, err := f.keep(Draft{Row: model.MessageRow{Thread: "d1", Subject: "Quokka", InboxClass: model.InboxFocused},
		Body: raw, Facts: BodyFacts{Read: true, IndexText: "The numbat text"}, Protection: encrypting(),
		Then: model.ActionSaveDraft})
	f.must(err)
	asBeforeTheMove(t, f.s)
	moveGroups(t, f.s, -1)
	f.s.SetSealer(&fakeSealer{key: 7, indexes: true})
	for n := 1; n > 0; {
		n, err = f.s.SealHeld(ctx, 10)
		f.must(err)
	}
	if got := f.stored(id); got.sealedBody == nil || len(got.body) != 0 || f.fileHolds("numbat") {
		t.Fatalf("held plain: %+v", got)
	}
	if body, err := f.s.Body(ctx, id); err != nil || !bytes.Equal(body, raw) {
		t.Fatalf("reads %q %v", body, err)
	}
}
