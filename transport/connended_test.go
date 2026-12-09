// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// The commands hear of a connection that went, by the id their requests carried.
func TestTheCommandsHearAConnectionWent(t *testing.T) {
	cfg := testConfig(t)
	ended := make(chan string, 1)
	cfg.Registry.OnConnEnded(func(conn string) { ended <- conn })
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := dial(t, s)
	_ = c.nc.Close()
	if id := wait.Recv(t, "word that the connection went", ended); id == "" {
		t.Error("told of a connection with no id")
	}
}
