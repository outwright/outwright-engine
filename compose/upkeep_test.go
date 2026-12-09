// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/store"
)

// Upkeep runs while the engine does: Resume starts it, Suspend stops it before the store closes,
// with no connection left in use, and the next Resume goes on with what was left.
func TestUpkeepStopsOnSuspend(t *testing.T) {
	r := startEngine(t, &fake.Alert{Allow: true})
	r.suspend(t)
	// While suspended, mail held in a folder whose kind changes: upkeep has a fill to do.
	ctx := context.Background()
	st, err := store.Open(filepath.Join(r.home, "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceFolders(ctx, r.account.ID, []model.Folder{{Account: r.account.ID, Path: "Kept",
		Name: "Kept", Kind: model.FolderOther, UIDValidity: 1}}); err != nil {
		t.Fatal(err)
	}
	folders, err := st.Folders(ctx, r.account.ID)
	if err != nil || len(folders) == 0 {
		t.Fatalf("folders %v %v", folders, err)
	}
	rows := make([]model.MessageRow, 5000)
	for i := range rows {
		rows[i] = model.MessageRow{UID: uint32(i + 1), Thread: model.ThreadID(fmt.Sprintf("t%05d", i)),
			From: model.Address{Email: "bo@example.org"}, Subject: "Hej", Date: time.Unix(int64(i), 0),
			InboxClass: model.InboxFocused}
	}
	if _, err := st.UpsertMessages(ctx, folders[0].ID, rows); err != nil {
		t.Fatal(err)
	}
	// Kept becomes a Sent folder: the people are filled again.
	if err := st.ReplaceFolders(ctx, r.account.ID, []model.Folder{{Account: r.account.ID, Path: "Kept",
		Name: "Kept", Kind: model.FolderSent, UIDValidity: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	entered, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	var suspended atomic.Bool
	var whileSuspended, afterResume atomic.Int64
	r.engine.Store().WatchGate(func(e store.GateEvent) {
		if e.Op != "fill people" || e.Leave {
			return
		}
		switch {
		case suspended.Load():
			whileSuspended.Add(1)
		default:
			afterResume.Add(1)
		}
		first.Do(func() {
			close(entered)
			<-release
		})
	})
	t.Cleanup(func() { r.engine.Store().WatchGate(nil) })
	var released sync.Once
	letGo := func() { released.Do(func() { close(release) }) }
	t.Cleanup(letGo)
	if err := r.engine.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	wait.Recv(t, "upkeep to start on Resume", entered)
	done := make(chan error, 1)
	go func() { done <- r.engine.Suspend(wait.Context(t)) }()
	// The suspension is halting the upkeep whose group is held: then the group goes on.
	wait.Until(t, "the suspension to halt the upkeep", r.engine.HaltingUpkeep)
	letGo()
	if err := wait.Recv(t, "the suspension", done); err != nil {
		t.Fatalf("suspended during upkeep: %v", err)
	}
	// The suspension returned once the upkeep had ended: no group of it can start from here on.
	suspended.Store(true)
	if n := whileSuspended.Load(); n > 0 {
		t.Fatalf("%d groups of upkeep ran while suspended", n)
	}
	if held := r.filesHeld(t); len(held) > 0 {
		t.Fatalf("suspended, still held: %v", held)
	}
	resumedFrom := afterResume.Load()
	suspended.Store(false)
	if err := r.engine.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	wait.Until(t, "upkeep to go on after the next Resume", func() bool { return afterResume.Load() != resumedFrom })
}

// Upkeep done runs again when the store wants it: what a folder whose kind changed leaves to fill
// is filled while the engine runs, not at its next start.
func TestUpkeepRunsAgainWhenWanted(t *testing.T) {
	r := startEngine(t, &fake.Alert{Allow: true})
	// The engine's first sync done, so it does not put the server's folders back over Kept while
	// the test writes to it.
	r.refresh(t)
	ctx := context.Background()
	st := r.engine.Store()
	kept := func(kind model.FolderKind) {
		t.Helper()
		if err := st.ReplaceFolders(ctx, r.account.ID, []model.Folder{{Account: r.account.ID, Path: "Kept",
			Name: "Kept", Kind: kind, UIDValidity: 1}}); err != nil {
			t.Fatal(err)
		}
	}
	kept(model.FolderOther)
	folders, err := st.Folders(ctx, r.account.ID)
	if err != nil || len(folders) == 0 {
		t.Fatalf("folders %v %v", folders, err)
	}
	if _, err := st.UpsertMessages(ctx, folders[0].ID, []model.MessageRow{{UID: 1, Thread: "t1",
		From: model.Address{Email: "bo@example.org"}, Subject: "Hej", Date: time.Unix(1, 0), InboxClass: model.InboxFocused}}); err != nil {
		t.Fatal(err)
	}
	filled := func() bool {
		_, err := st.People(ctx, 1)
		return err == nil
	}
	wait.Until(t, "the people to be filled", filled)
	// The upkeep at rest, so a group of it from here on is one the kind's change asked for.
	wait.Until(t, "the upkeep to be at rest", st.UpkeepIdle)
	var groups atomic.Int64
	st.WatchGate(func(e store.GateEvent) {
		if e.Op == "fill people" && !e.Leave {
			groups.Add(1)
		}
	})
	t.Cleanup(func() { st.WatchGate(nil) })
	kept(model.FolderSent)
	wait.Until(t, "the people's fill to run again after the kind changed", func() bool { return groups.Load() > 0 && filled() })
}
