// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// ownersOnly is a command for the owner alone, counting what of it ran.
func ownersOnly(name string, class protocol.Class, cli bool, prepared, ran *atomic.Int32) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{Name: name, Title: "Owner's", Group: "Test", Class: class, Read: class == protocol.ClassRead,
			NotForAgents: true, CLI: cli},
		Prepare: func(context.Context, commands.Request) (any, error) { prepared.Add(1); return nil, nil },
		Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			ran.Add(1)
			return commands.Result{Answer: "done"}, nil
		},
	}
}

// A command for the owner alone is refused on any other connection before anything of it runs,
// and runs on the owner's own connection and a verified Outwright app's.
func TestACommandNotForAgentsRunsOnlyForTheOwnerAndOurApps(t *testing.T) {
	var prepared, ran, readRan, unused atomic.Int32
	cfg := testConfig(t, ownersOnly("test.own", protocol.ClassChange, false, &prepared, &ran),
		ownersOnly("test.own_read", protocol.ClassRead, false, &unused, &readRan))
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	other := dial(t, s)
	for _, name := range []string{"test.own", "test.own_read"} {
		if _, end := other.run(protocol.CommandRequest{Command: name}); end.Code != protocol.CodeRefused {
			t.Fatalf("%s on another connection: %+v", name, end)
		}
	}
	if prepared.Load() != 0 || ran.Load() != 0 || readRan.Load() != 0 {
		t.Fatalf("refused, and still prepared %d, ran %d and %d", prepared.Load(), ran.Load(), readRan.Load())
	}
	owner := dialOwner(t, s)
	for _, name := range []string{"test.own", "test.own_read"} {
		if _, end := owner.run(protocol.CommandRequest{Command: name}); end.Type != protocol.TypeResult {
			t.Fatalf("%s on the owner's connection: %+v", name, end)
		}
	}
	if ran.Load() != 1 || readRan.Load() != 1 {
		t.Fatalf("ran %d and %d", ran.Load(), readRan.Load())
	}
}

func TestACommandNotForAgentsRunsForAVerifiedApp(t *testing.T) {
	var prepared, ran atomic.Int32
	s := ownerServer(t, true)
	s.cfg.Registry.Add(ownersOnly("test.own", protocol.ClassChange, false, &prepared, &ran))
	app := dial(t, s)
	if _, end := app.run(protocol.CommandRequest{Command: "test.own"}); end.Type != protocol.TypeResult || ran.Load() != 1 {
		t.Fatalf("on a verified app: %+v, ran %d", end, ran.Load())
	}
}

// One the CLI runs too goes on under its gate on any connection.
func TestACommandNotForAgentsTheCLIRunsGoesOnElsewhere(t *testing.T) {
	var prepared, ran atomic.Int32
	c := dial(t, newTestServer(t, ownersOnly("test.cli", protocol.ClassRead, true, &prepared, &ran)))
	if _, end := c.run(protocol.CommandRequest{Command: "test.cli"}); end.Type != protocol.TypeResult || ran.Load() != 1 {
		t.Fatalf("got %+v, ran %d", end, ran.Load())
	}
}
