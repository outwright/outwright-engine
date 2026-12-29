// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// commitOrder is the order the writes that logged themselves (by triggers on commit_log) committed
// in, as SQLite saw it.
func commitOrder(f *fixture) []string {
	f.t.Helper()
	var order []string
	out, err := f.s.db.QueryContext(ctx, `SELECT what FROM commit_log ORDER BY seq`)
	f.must(err)
	defer out.Close()
	for out.Next() {
		var w string
		f.must(out.Scan(&w))
		order = append(order, w)
	}
	f.must(out.Err())
	return order
}

// Several accounts' writers share the store's gate and its pool of connections: the owner goes
// first, the background gives way, reads go on beside a write, and a suspended store holds no file.
func TestWritersAndTheConnectionPool(t *testing.T) {
	shortBusyTimeout(t, 1)
	f := newFixtureConns(t, 3)
	accounts := []model.Account{f.account, f.addAccount("A1", "a1@example.org", 1), f.addAccount("A2", "a2@example.org", 2)}
	body := []byte("Subject: Hej\r\n\r\n" + strings.Repeat("ord och mer ord ", 250))

	if !t.Run("writers side by side on different accounts never fail for the lock", func(t *testing.T) {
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
			held[i] = f.upsert(inboxes[i].ID, manyMsgs(1, 30)...)
		}
		var wg sync.WaitGroup
		for i := range accounts {
			inbox, ids := inboxes[i], held[i]
			wg.Go(func() {
				for i := 0; i+10 <= len(ids); i += 10 {
					ws := make([]BodyWrite, 0, 10)
					for _, id := range ids[i : i+10] {
						ws = append(ws, BodyWrite{ID: id, Raw: body, Facts: BodyFacts{IndexText: string(body), Read: true}})
					}
					fail(f.s.SetBodies(ctx, ws))
				}
			})
			wg.Go(func() {
				for b := range 3 {
					rows := make([]model.MessageRow, 0, 10)
					for _, m := range manyMsgs(uint32(1000+b*10), 10) {
						rows = append(rows, m.row())
					}
					_, err := f.s.UpsertMessages(ctx, inbox.ID, rows)
					fail(err)
					fail(f.s.UpdateFlags(ctx, ids[b], true, false))
					fail(f.s.SetFolderState(ctx, inbox.ID, 1, uint64(b+1)))
				}
			})
			wg.Go(func() {
				for _, id := range ids[:10] {
					q, err := f.s.Enqueue(ctx, model.SetRead(id, true))
					fail(err)
					if err == nil && q != 0 {
						fail(f.s.Complete(ctx, q))
					}
				}
			})
		}
		wait.Returns(t, "the writers done", wg.Wait)
		for i, err := range failures {
			if i == 5 {
				t.Errorf("... %d failures in all", len(failures))
				break
			}
			t.Errorf("a write failed: %v (SQLite code %d)", err, sqliteCode(err))
		}
	}) {
		return
	}

	if !t.Run("writes waiting go the owner's first, the rest of theirs after the next, a fetch group last", func(t *testing.T) {
		ids := f.upsert(f.folderOf(accounts[0].ID, model.FolderInbox).ID, manyMsgs(5000, 4)...)
		_, err := f.s.db.ExecContext(ctx, `CREATE TABLE commit_log (seq INTEGER PRIMARY KEY, what TEXT);
			CREATE TRIGGER read_log AFTER UPDATE OF is_read ON message WHEN NEW.id IN (`+idList(ids)+`)
			BEGIN INSERT INTO commit_log (what) VALUES ('read ' || NEW.id); END;
			CREATE TRIGGER body_log AFTER UPDATE OF body ON message WHEN NEW.id IN (`+idList(ids)+`)
			BEGIN INSERT INTO commit_log (what) VALUES ('body ' || NEW.id); END;`)
		f.must(err)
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
		queue(func() error { return f.s.UpdateFlags(OwnersRest(OwnerFirst(ctx)), ids[2], true, false) })
		queue(func() error { return f.s.UpdateFlags(OwnerFirst(ctx), ids[3], true, false) })
		f.s.gate.leave()
		wait.Returns(t, "the writes done", wg.Wait)
		want := []string{fmt.Sprint("read ", int64(ids[3])), fmt.Sprint("read ", int64(ids[2])), fmt.Sprint("read ", int64(ids[1])),
			fmt.Sprint("body ", int64(ids[0]))}
		if got := commitOrder(f); !slices.Equal(got, want) {
			t.Fatalf("written in the order %v, want the owner's, the rest of theirs, the sync's, the group's %v", got, want)
		}
	}) {
		return
	}

	if !t.Run("a long group of bodies gives way to the owner between two of its slices", func(t *testing.T) {
		was := groupSlice
		groupSlice = 0
		t.Cleanup(func() { groupSlice = was })
		inbox := f.folderOf(accounts[1].ID, model.FolderInbox)
		ids := f.upsert(inbox.ID, manyMsgs(6000, 7)...)
		owner, group := ids[6], ids[:6]
		_, err := f.s.db.ExecContext(ctx, `DROP TABLE commit_log; CREATE TABLE commit_log (seq INTEGER PRIMARY KEY, what TEXT);
			CREATE TRIGGER owner_read AFTER UPDATE OF is_read ON message WHEN NEW.id = `+fmt.Sprint(int64(owner))+`
			BEGIN INSERT INTO commit_log (what) VALUES ('owner'); END;
			CREATE TRIGGER last_body AFTER UPDATE OF body ON message WHEN NEW.id = `+fmt.Sprint(int64(group[len(group)-1]))+`
			BEGIN INSERT INTO commit_log (what) VALUES ('last'); END;`)
		f.must(err)
		var ws []BodyWrite
		for _, id := range group {
			ws = append(ws, BodyWrite{ID: id, Raw: body, Facts: BodyFacts{IndexText: "ord"}})
		}
		held, release := make(chan struct{}), make(chan struct{})
		var once, closing sync.Once
		let := func() { closing.Do(func() { close(release) }) }
		t.Cleanup(let)
		f.s.WatchGate(func(e GateEvent) {
			if e.Op == "set bodies" && !e.Leave {
				once.Do(func() {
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
		let()
		wait.Returns(t, "the writes done", wg.Wait)
		order := commitOrder(f)
		if i := slices.Index(order, "owner"); i < 0 || i > slices.Index(order, "last") {
			t.Fatalf("commits in the order %v: the owner waited for the whole group", order)
		}
	}) {
		return
	}

	if !t.Run("the pool holds its connections, writes and the owner's reads have their own", func(t *testing.T) {
		s, err := OpenWith(t.TempDir()+"/pool.db", OpenOptions{Conns: 3, CacheKiB: 1024, MmapBytes: 1 << 20})
		f.must(err)
		t.Cleanup(func() { _ = s.Close() })
		check := func(when string) {
			t.Helper()
			var held []*sql.Conn
			for range 2 {
				conn, err := s.db.Conn(ctx)
				f.must(err)
				held = append(held, conn)
				var cache, mmap int64
				f.must(conn.QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&cache))
				f.must(conn.QueryRowContext(ctx, `PRAGMA mmap_size`).Scan(&mmap))
				if cache != -1024 || mmap != 1<<20 {
					t.Fatalf("%s: a connection reads with cache %d and map %d", when, cache, mmap)
				}
			}
			short, cancel := context.WithCancel(ctx)
			waited := s.db.Stats().WaitCount
			extra := make(chan error, 1)
			go func() {
				c, err := s.db.Conn(short)
				if err == nil {
					_ = c.Close()
				}
				extra <- err
			}()
			wait.Until(t, "a third connection waiting for one", func() bool { return s.db.Stats().WaitCount > waited })
			cancel()
			if err := wait.Recv(t, "the third connection's end", extra); err == nil {
				t.Fatalf("%s: a third connection opened", when)
			}
			// While the reads hold every shared connection, a write and the owner's read are answered.
			done := make(chan error, 2)
			go func() { done <- s.SetRule("a1", "send", RuleAlways) }()
			go func() {
				_, err := s.Accounts(model.OwnersRead(ctx))
				done <- err
			}()
			for range 2 {
				f.must(wait.Recv(t, "a write or the owner's read while the reads hold every connection", done))
			}
			for _, c := range held {
				f.must(c.Close())
			}
			if st := s.db.Stats(); st.Idle != 2 {
				t.Fatalf("%s: %d of %d connections kept idle", when, st.Idle, st.OpenConnections)
			}
		}
		check("opened")
		f.must(s.Suspend(ctx))
		if _, err := s.Accounts(model.OwnersRead(ctx)); !errors.Is(err, ErrSuspended) {
			t.Fatalf("the owner's read while suspended: %v", err)
		}
		f.must(s.Resume())
		check("resumed")
		one := open(t, t.TempDir()+"/one.db")
		if one.readDB(model.OwnersRead(ctx)) != one.db {
			t.Fatal("the owner's read has a pool of its own beside a single connection")
		}
	}) {
		return
	}

	t.Run("the upkeep goes on every upkeepStarve while the owner acts, by the hand clock", func(t *testing.T) {
		s := open(t, t.TempDir()+"/starve.db")
		c := handClockOn(s)
		s.NoteOwner()
		for group := range 2 {
			began := c.Now()
			for range 2 {
				c.whileWaiting(t, s, func() {
					if c.Now().Sub(began) > upkeepStarve+time.Second {
						t.Fatalf("group %d waited %v and was never let on", group, c.Now().Sub(began))
					}
					s.NoteOwner()
					c.advance(20 * time.Millisecond)
				})
			}
		}
	})
}

// idList is ids as the numbers of a SQL list.
func idList(ids []model.MessageID) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprint(int64(id))
	}
	return strings.Join(parts, ", ")
}
