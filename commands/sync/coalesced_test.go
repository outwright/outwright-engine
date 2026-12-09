// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package sync

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// A refresh the background refused to begin (the engine paused as iOS suspended the app) is not
// left counted as running: the next refresh of the same runs.
func TestARefusedRefreshDoesNotHoldTheNext(t *testing.T) {
	c := &coalesced{running: map[string]bool{}, again: map[string]bool{}}
	refuse := func(func(context.Context)) bool { return false }
	ran := make(chan struct{}, 2)
	work := func(context.Context) { ran <- struct{}{} }
	c.start("mail", refuse, work)
	run := func(w func(context.Context)) bool {
		go w(context.Background())
		return true
	}
	c.start("mail", run, work)
	wait.Recv(t, "the refresh after a refused one ran", ran)
}
