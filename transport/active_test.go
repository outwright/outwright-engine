// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// Every command run tells the composition the owner is active, a read as well as a change, so
// the engine's housekeeping waits while they work.
func TestACommandTellsTheOwnerIsActive(t *testing.T) {
	var told atomic.Int64
	cfg := testConfig(t)
	cfg.Active = func() { told.Add(1) }
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := dial(t, s)
	if _, end := c.run(protocol.CommandRequest{Command: "about"}); end.Type != protocol.TypeResult {
		t.Fatalf("got %+v", end)
	}
	if told.Load() == 0 {
		t.Fatal("a read command did not tell the owner was active")
	}
}
