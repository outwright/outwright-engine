// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// A group of bodies waiting for the owner's writes returns as soon as its ctx ends, not once they
// are done.
func TestAGroupWaitingForTheOwnerEndsWithItsContext(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	// An owner's write under way, for as long as the test likes.
	if err := s.gate.enter(context.Background(), classOrdinary); err != nil {
		t.Fatal(err)
	}
	defer s.gate.leave()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.writeGroup(ctx, "group", func(execer) error { return nil }) }()
	wait.Until(t, "the group waiting at the gate", func() bool { return s.gate.waiters(classGroup) > 0 })
	cancel()
	// The owner's write still holds the gate.
	if err := wait.Recv(t, "the cancelled group's end", done); err == nil {
		t.Error("a cancelled group was written")
	}
}
