// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package store

import (
	"context"
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// heldByThisProcess is whether this process has the file at path open: what iOS looks at when it
// suspends an app holding a lock on a file in a shared container. It compares every open
// descriptor's device and inode with the file's.
func heldByThisProcess(t *testing.T, path string) bool {
	t.Helper()
	var want syscall.Stat_t
	if err := syscall.Stat(path, &want); err != nil {
		return false
	}
	for fd := range 4096 {
		var got syscall.Stat_t
		if syscall.Fstat(fd, &got) == nil && got.Dev == want.Dev && got.Ino == want.Ino {
			return true
		}
	}
	return false
}

func TestASuspendedStoreHoldsNoFile(t *testing.T) {
	dir := t.TempDir()
	s := open(t, filepath.Join(dir, "outwright.db"))
	if err := s.SetRule("a1", "send", RuleAlways); err != nil {
		t.Fatal(err)
	}
	if !heldByThisProcess(t, filepath.Join(dir, "outwright.db")) {
		t.Fatal("the open store holds no file: the test can't see what it looks for")
	}
	if err := s.Suspend(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"outwright.db", "outwright.db-wal", "outwright.db-shm"} {
		if heldByThisProcess(t, filepath.Join(dir, name)) {
			t.Errorf("suspended, %s is still open", name)
		}
	}
	if err := s.Resume(); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Rule("a1", "send"); err != nil || r != RuleAlways {
		t.Errorf("after resume: %q %v, want %q", r, err, RuleAlways)
	}
}

func TestSuspendTwiceAndResumeTwiceAreHarmless(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	for range 2 {
		if err := s.Suspend(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := s.Resume(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Rule("a1", "send"); err != nil {
		t.Errorf("after two resumes: %v", err)
	}
}

// A connection in use when the store is suspended (a transaction, a query) is waited for: the
// files close only once it is done, never under it.
func TestSuspendWaitsForAConnectionInUse(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	// The suspension waits past the test's wait for a connection in use.
	old := suspendWait
	suspendWait = 2 * wait.Limit
	t.Cleanup(func() { suspendWait = old })
	done := make(chan error, 1)
	go func() { done <- s.Suspend(context.Background()) }()
	wait.Until(t, "the suspension looking again at the connection in use", func() bool { return s.idleLooks.Load() >= 2 })
	select {
	case err := <-done:
		t.Fatalf("suspended with a transaction open: %v", err)
	default:
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := wait.Recv(t, "the suspension's end", done); err != nil {
		t.Fatal(err)
	}
	if heldByThisProcess(t, filepath.Join(dir, "outwright.db")) {
		t.Fatal("suspended, the database is still open")
	}
}

// One that never ends is told: Suspend answers ErrInUse after its wait, and the store is closed
// all the same.
func TestSuspendSaysWhenAConnectionStaysInUse(t *testing.T) {
	// Its wait is over at once: the connection is still in use then.
	old := suspendWait
	suspendWait = 0
	t.Cleanup(func() { suspendWait = old })
	s, err := Open(filepath.Join(t.TempDir(), "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.Suspend(context.Background()); !errors.Is(err, ErrInUse) {
		t.Fatalf("suspend: %v", err)
	}
}

// A suspension's deadline bounds its wait for a connection in use, however long the store would
// wait without one (#247).
func TestSuspendWaitsNoLongerThanItsDeadline(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	// Without its deadline the store would wait past the test's wait; the deadline is already past.
	old := suspendWait
	suspendWait = 2 * wait.Limit
	t.Cleanup(func() { suspendWait = old })
	ctx, cancel := context.WithDeadline(context.Background(), time.Now())
	defer cancel()
	wait.Returns(t, "the suspension at its deadline", func() {
		if err := s.Suspend(ctx); !errors.Is(err, ErrInUse) {
			t.Errorf("suspend: %v", err)
		}
	})
}

// A store suspended and resumed while it is read (a read that raced the suspension) never has a
// read see the database half swapped: reads in between fail, none crashes or races (run under the
// race detector), and the reads after the resume succeed.
func TestReadsBesideSuspendAndResume(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	if err := s.SetRule("a1", "send", RuleAlways); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = s.Rule("a1", "send")
		}
	}()
	for range 20 {
		if err := s.Suspend(context.Background()); err != nil && !errors.Is(err, ErrInUse) {
			t.Fatal(err)
		}
		if err := s.Resume(); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	<-done
	if r, err := s.Rule("a1", "send"); err != nil || r != RuleAlways {
		t.Errorf("after the resumes: %q %v", r, err)
	}
}
