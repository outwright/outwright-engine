// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/settings"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/setup"
)

// composedPart is a composition's own setup part, holding one item.
type composedPart struct{}

func (composedPart) Name() string                           { return "composed" }
func (composedPart) Title() string                          { return "Composed" }
func (composedPart) Version() int                           { return 1 }
func (composedPart) Export(context.Context) ([]byte, error) { return []byte(`{}`), nil }
func (p composedPart) Summary([]byte) ([]setup.Item, error) {
	return p.Items(context.Background()), nil
}
func (composedPart) Differences(context.Context, []byte) []setup.Difference { return nil }
func (composedPart) Import(context.Context, []byte, int, setup.Choices) setup.Report {
	return setup.Report{}
}
func (composedPart) Items(context.Context) []setup.Item {
	return []setup.Item{{Kind: setup.ItemOwnKey, Label: "composed-item"}}
}

// A composition's commands, settings and setup parts are served by its daemon, made on the daemon's own
// store, accounts and mail: its command is catalogued and runs, and a setup made there carries its
// part.
func TestTheDaemonServesTheCompositionsCommandsAndSetupParts(t *testing.T) {
	dir, err := os.MkdirTemp("", "ow")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	home := dir + "/home"
	services := fake.Services()
	services.Alert = &fake.Alert{Allow: true}
	var given, settled Pieces
	o := Options{Plan: "full", Platform: services,
		Extra: func(r *commands.Registry, p Pieces) {
			given = p
			r.Add(commands.Spec{Command: protocol.Command{Name: "composed.hello", Title: "Hello", Group: "Test",
				Class: protocol.ClassRead, Read: true},
				Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
					return commands.Result{Answer: "hello"}, nil
				}})
		},
		SetupParts: func(Pieces) []setup.Part { return []setup.Part{composedPart{}} },
		Settings:   func(_ *settings.Registry, p Pieces) { settled = p },
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- Serve(ctx, o, home) }()
	t.Cleanup(func() {
		cancel()
		<-stopped
	})
	var c *client.Client
	wait.Until(t, "the daemon to answer", func() bool {
		if c, err = client.Dial(context.Background(), home, client.NoStart()); err != nil {
			return false
		}
		t.Cleanup(func() { _ = c.Close() })
		return true
	})
	if given.Store == nil || given.Accounts == nil || given.Mail == nil || settled != given {
		t.Errorf("the composition was given %+v, its settings %+v", given, settled)
	}
	end, err := c.Run(ctx, protocol.CommandRequest{Command: "composed.hello"}, nil)
	if err != nil || end.Type != protocol.TypeResult || end.Answer != "hello" {
		t.Fatalf("composed.hello: %+v, %v", end, err)
	}
	end, err = c.Run(ctx, protocol.CommandRequest{Command: "setup.export"}, nil)
	if err != nil || end.Type != protocol.TypeResult {
		t.Fatalf("setup.export: %+v, %v", end, err)
	}
	var made struct {
		Items []setup.Item `json:"items"`
	}
	if err := json.Unmarshal(end.Payload, &made); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(made.Items, func(i setup.Item) bool { return i.Label == "composed-item" }) {
		t.Errorf("the setup carries %+v", made.Items)
	}
}
