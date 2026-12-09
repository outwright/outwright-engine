// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"modernc.org/sqlite"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// shortBusyTimeout stands SQLite's busy timeout down to ms for the test, so a wait the size of a
// big store's writes is a wait the size of a test's.
func shortBusyTimeout(t *testing.T, ms int) {
	t.Helper()
	was := busyTimeoutMS
	busyTimeoutMS = ms
	t.Cleanup(func() { busyTimeoutMS = was })
}

// sqliteCode is err's SQLite result code (extended), 0 for none.
func sqliteCode(err error) int {
	var se *sqlite.Error
	if errors.As(err, &se) {
		return se.Code()
	}
	return 0
}

// Several accounts' fetching ahead, folder syncs and queues write side by side, as the engine runs
// them: however long one waits for another's write, none fails for the lock.
func TestWritersSideBySideNeverFailForTheLock(t *testing.T) {
	shortBusyTimeout(t, 1)
	f := newFixtureConns(t, 4) // writers side by side, each reading as it goes
	accounts := []model.Account{f.account}
	for i := 1; i < 7; i++ {
		accounts = append(accounts, f.addAccount(fmt.Sprintf("A%d", i), fmt.Sprintf("a%d@example.org", i), i))
	}
	body := []byte("Subject: Hej\r\n\r\n" + strings.Repeat("ord och mer ord ", 4000))
	var mu sync.Mutex
	var failures []error
	fail := func(err error) {
		if err != nil {
			mu.Lock()
			failures = append(failures, err)
			mu.Unlock()
		}
	}
	inboxes := make([]model.Folder, len(accounts))
	held := make([][]model.MessageID, len(accounts))
	for i, a := range accounts {
		inboxes[i] = f.folderOf(a.ID, model.FolderInbox)
		held[i] = f.upsert(inboxes[i].ID, manyMsgs(1, 120)...)
	}
	var wg sync.WaitGroup
	for i := range accounts {
		inbox, ids := inboxes[i], held[i]
		// Fetching ahead: groups of bodies.
		wg.Go(func() {
			for i := 0; i+10 <= len(ids); i += 10 {
				ws := make([]BodyWrite, 0, 10)
				for _, id := range ids[i : i+10] {
					ws = append(ws, BodyWrite{ID: id, Raw: body, Facts: BodyFacts{IndexText: string(body), Read: true}})
				}
				fail(f.s.SetBodies(ctx, ws))
			}
		})
		// The folder's sync: new mail in batches, flags, the folder's state.
		wg.Go(func() {
			for b := range 6 {
				rows := make([]model.MessageRow, 0, 20)
				for _, m := range manyMsgs(uint32(1000+b*20), 20) {
					rows = append(rows, m.row())
				}
				_, err := f.s.UpsertMessages(ctx, inbox.ID, rows)
				fail(err)
				for _, id := range ids[b*10 : b*10+10] {
					fail(f.s.UpdateFlags(ctx, id, true, false))
				}
				fail(f.s.SetFolderState(ctx, inbox.ID, 1, uint64(b+1)))
			}
		})
		// The queue: the owner's changes.
		wg.Go(func() {
			for _, id := range ids[:20] {
				q, err := f.s.Enqueue(ctx, model.SetRead(id, true))
				fail(err)
				if err == nil && q != 0 {
					fail(f.s.Complete(ctx, q))
				}
			}
		})
	}
	wg.Wait()
	for i, err := range failures {
		if i == 5 {
			t.Errorf("… %d failures in all", len(failures))
			break
		}
		t.Errorf("a write failed (sqlite code %d): %v", sqliteCode(err), err)
	}
}

// manyMsgs is n messages from uid on.
func manyMsgs(uid uint32, n int) []msg {
	out := make([]msg, n)
	for i := range out {
		out[i] = msg{uid: uid + uint32(i), minutes: float64(i)}
	}
	return out
}

// A long group of bodies gives way part of the way through: the owner's write asked for while it
// runs is committed before the group's last body, not after the whole group.
func TestALongGroupGivesWayToTheOwner(t *testing.T) {
	// Every body is a slice of its own: the group gives way after each.
	was := groupSlice
	groupSlice = 0
	t.Cleanup(func() { groupSlice = was })
	f := newFixtureConns(t, 4) // writers side by side, each reading as it goes
	var rows []msg
	for i := range 101 {
		rows = append(rows, msg{uid: uint32(i + 1)})
	}
	ids := f.upsert(f.inbox.ID, rows...)
	owner, group := ids[100], ids[:100]
	_, err := f.s.db.ExecContext(ctx, `CREATE TABLE commit_log (seq INTEGER PRIMARY KEY, what TEXT);
		CREATE TRIGGER owner_read AFTER UPDATE OF is_read ON message WHEN NEW.id = `+fmt.Sprint(int64(owner))+`
		BEGIN INSERT INTO commit_log (what) VALUES ('owner'); END;
		CREATE TRIGGER last_body AFTER UPDATE OF body ON message WHEN NEW.id = `+fmt.Sprint(int64(group[len(group)-1]))+`
		BEGIN INSERT INTO commit_log (what) VALUES ('last'); END;`)
	f.must(err)
	var ws []BodyWrite
	for _, id := range group {
		raw := append(rawOf("ord"), make([]byte, 300_000)...)
		ws = append(ws, BodyWrite{ID: id, Raw: raw, Facts: BodyFacts{IndexText: strings.Repeat("ord ", 5000)}})
	}
	// The group's first slice holds the gate until the owner's write waits for it.
	held, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	f.s.WatchGate(func(e GateEvent) {
		if e.Op == "set bodies" && !e.Leave {
			first.Do(func() {
				close(held)
				<-release
			})
		}
	})
	t.Cleanup(func() { f.s.WatchGate(nil) })
	var wg sync.WaitGroup
	wg.Go(func() { f.must(f.s.SetBodies(ctx, ws)) })
	wait.Recv(t, "the group's first slice in the gate", held)
	wg.Go(func() { f.must(f.s.UpdateFlags(ctx, owner, true, false)) })
	wait.Until(t, "the owner's write waiting at the gate", func() bool { return f.s.gate.waiters(classOrdinary) > 0 })
	close(release)
	wait.Returns(t, "the writes done", wg.Wait)
	var order []string
	out, err := f.s.db.QueryContext(ctx, `SELECT what FROM commit_log ORDER BY seq`)
	f.must(err)
	for out.Next() {
		var w string
		f.must(out.Scan(&w))
		order = append(order, w)
	}
	f.must(out.Close())
	if slices.Index(order, "owner") < 0 || slices.Index(order, "owner") > slices.Index(order, "last") {
		t.Errorf("commits in the order %v: the owner waited for the whole group", order)
	}
}

// Writes waiting go in line: the owner's own first, then the others in the order they came, a
// group of bodies fetched ahead last.
func TestWritesWaitingGoTheOwnersFirst(t *testing.T) {
	f := newFixtureConns(t, 4) // writers side by side, each reading as it goes
	ids := f.upsert(f.inbox.ID, manyMsgs(1, 4)...)
	// The order the writes commit in, as SQLite saw it.
	_, err := f.s.db.ExecContext(ctx, `CREATE TABLE commit_log (seq INTEGER PRIMARY KEY, id INTEGER);
		CREATE TRIGGER read_log AFTER UPDATE OF is_read ON message BEGIN INSERT INTO commit_log (id) VALUES (NEW.id); END;
		CREATE TRIGGER body_log AFTER UPDATE OF body ON message BEGIN INSERT INTO commit_log (id) VALUES (NEW.id); END;`)
	f.must(err)
	// A write under way, for as long as the test likes.
	f.must(f.s.gate.enter(ctx, classOrdinary))
	var wg sync.WaitGroup
	queue := func(write func() error) {
		n := f.s.gate.waiters(classUpkeep)
		wg.Go(func() { f.must(write()) })
		wait.Until(t, "the write waiting at the gate", func() bool { return f.s.gate.waiters(classUpkeep) > n })
	}
	queue(func() error {
		return f.s.SetBodies(ctx, []BodyWrite{{ID: ids[0], Raw: rawOf("ord"), Facts: BodyFacts{IndexText: "ord"}}})
	})
	queue(func() error { return f.s.UpdateFlags(ctx, ids[1], true, false) })
	queue(func() error { return f.s.UpdateFlags(ctx, ids[2], true, false) })
	queue(func() error { return f.s.UpdateFlags(OwnerFirst(ctx), ids[3], true, false) })
	f.s.gate.leave()
	wait.Returns(t, "the writes done", wg.Wait)
	var order []model.MessageID
	out, err := f.s.db.QueryContext(ctx, `SELECT id FROM commit_log ORDER BY seq`)
	f.must(err)
	for out.Next() {
		var id int64
		f.must(out.Scan(&id))
		order = append(order, model.MessageID(id))
	}
	f.must(out.Close())
	if want := []model.MessageID{ids[3], ids[1], ids[2], ids[0]}; !slices.Equal(order, want) {
		t.Errorf("written in the order %v, want the owner's, the two syncs', the group's %v", order, want)
	}
}

// The rest of an owner's change, written after it answered, goes after the owner's next change
// and before the background's writes.
func TestTheRestOfAChangeGoesAfterTheOwnersNext(t *testing.T) {
	f := newFixtureConns(t, 4)
	ids := f.upsert(f.inbox.ID, manyMsgs(1, 3)...)
	_, err := f.s.db.ExecContext(ctx, `CREATE TABLE commit_log (seq INTEGER PRIMARY KEY, id INTEGER);
		CREATE TRIGGER read_log AFTER UPDATE OF is_read ON message BEGIN INSERT INTO commit_log (id) VALUES (NEW.id); END;`)
	f.must(err)
	f.must(f.s.gate.enter(ctx, classOrdinary))
	var wg sync.WaitGroup
	queue := func(write func() error) {
		n := f.s.gate.waiters(classUpkeep)
		wg.Go(func() { f.must(write()) })
		wait.Until(t, "the write waiting at the gate", func() bool { return f.s.gate.waiters(classUpkeep) > n })
	}
	queue(func() error { return f.s.UpdateFlags(ctx, ids[0], true, false) })
	queue(func() error { return f.s.UpdateFlags(OwnersRest(OwnerFirst(ctx)), ids[1], true, false) })
	queue(func() error { return f.s.UpdateFlags(OwnerFirst(ctx), ids[2], true, false) })
	f.s.gate.leave()
	wait.Returns(t, "the writes done", wg.Wait)
	var order []model.MessageID
	out, err := f.s.db.QueryContext(ctx, `SELECT id FROM commit_log ORDER BY seq`)
	f.must(err)
	for out.Next() {
		var id int64
		f.must(out.Scan(&id))
		order = append(order, model.MessageID(id))
	}
	f.must(out.Close())
	if want := []model.MessageID{ids[2], ids[1], ids[0]}; !slices.Equal(order, want) {
		t.Errorf("written in the order %v, want the owner's, the rest of theirs, the sync's %v", order, want)
	}
}
