// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// Every command that changes something runs as the owner's own work, its writes before the
// background's; a read does not.
func TestEveryChangeCommandIsTheOwners(t *testing.T) {
	first := map[string]bool{}
	spec := func(name string, class protocol.Class, read bool) commands.Spec {
		return commands.Spec{
			Command: protocol.Command{Name: name, Title: name, Class: class, Read: read},
			Run: func(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
				first[name] = model.IsOwnerFirst(ctx)
				return commands.Result{Answer: "done"}, nil
			},
		}
	}
	s, err := New(testConfig(t, spec("test.read", protocol.ClassRead, true), spec("test.change", protocol.ClassChange, false)))
	if err != nil {
		t.Fatal(err)
	}
	c := dial(t, s)
	for _, name := range []string{"test.read", "test.change"} {
		if _, end := c.run(protocol.CommandRequest{Command: name}); end.Type != protocol.TypeResult {
			t.Fatalf("%s: %+v", name, end)
		}
	}
	if first["test.read"] || !first["test.change"] {
		t.Errorf("owner's first: %v", first)
	}
}
