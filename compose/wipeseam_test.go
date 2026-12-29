// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
)

// A composition may have its home erased before the engine opens it, and close the running engine
// so the next start does.
func TestACompositionErasesBeforeTheEngineOpens(t *testing.T) {
	dir, err := os.MkdirTemp("", "ow")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ctx := context.Background()
	var (
		pieces  compose.Pieces
		refusal error
		asked   []string
		early   bool
	)
	services := fake.Services()
	services.Alert = &fake.Alert{Allow: true}
	o := compose.Options{Plan: "open", Platform: services,
		BeforeOpen: func(home string, secrets platform.Secrets) error {
			asked = append(asked, home)
			_, err := os.Stat(filepath.Join(home, "outwright.db"))
			early = errors.Is(err, os.ErrNotExist) && secrets != nil
			return refusal
		},
		Extra: func(r *commands.Registry, p compose.Pieces) {
			pieces = p
			r.Add(commands.Spec{
				Command: protocol.Command{Name: "test.close", Title: "Close", Group: "Test", Class: protocol.ClassChange},
				Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
					if p.Close == nil {
						return commands.Result{}, errors.New("no way to close the engine")
					}
					p.Close()
					return commands.Result{Answer: "closing"}, nil
				},
			})
		},
	}
	graced := make(chan context.CancelFunc, 1)
	o.PipeGrace = func(ctx context.Context) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(ctx)
		graced <- cancel
		return ctx, cancel
	}
	open := map[string]func(context.Context, compose.Options, string) (*compose.Engine, error){
		"the syncing engine": compose.Start, "the one-shot engine": compose.OpenOnce}

	if !t.Run("it runs before the store opens, in either engine, and its error stops the start", func(t *testing.T) {
		refusal = errors.New("not erased yet")
		for name, start := range open {
			home := filepath.Join(dir, "refused")
			asked, early = nil, false
			e, err := start(ctx, o, home)
			if e != nil {
				e.Close()
			}
			if !errors.Is(err, refusal) || len(asked) != 1 || asked[0] != home || !early {
				t.Errorf("%s: %v, asked %q, before the store %v", name, err, asked, early)
			}
			if _, err := os.Stat(filepath.Join(home, "outwright.db")); err == nil {
				t.Errorf("%s: the store was opened all the same", name)
			}
		}
		refusal = nil
	}) {
		return
	}

	if !t.Run("a home that can't be locked says why in its log", func(t *testing.T) {
		home := filepath.Join(dir, "unlockable")
		// A directory where the lock file goes.
		if err := os.MkdirAll(filepath.Join(home, "daemon.lock"), 0o700); err != nil {
			t.Fatal(err)
		}
		e, err := compose.Start(ctx, o, home)
		if err == nil {
			e.Close()
			t.Fatal("started without the lock")
		}
		raw, err := os.ReadFile(filepath.Join(home, "daemon.log"))
		if err != nil {
			t.Fatal(err)
		}
		logged := false
		for line := range strings.Lines(string(raw)) {
			var record struct {
				Level, Msg, Err string
			}
			logged = logged || json.Unmarshal([]byte(line), &record) == nil && record.Level == "ERROR" && record.Msg == "lock" && record.Err != ""
		}
		if !logged {
			t.Errorf("the log has no lock error: %s", raw)
		}
	}) {
		return
	}

	// run runs test.close over c.
	run := func(t *testing.T, c *client.Client) {
		t.Helper()
		end, err := c.Run(ctx, protocol.CommandRequest{Command: "test.close"}, nil)
		if err != nil || end.Answer != "closing" {
			t.Fatalf("test.close: %+v, %v", end, err)
		}
	}

	if !t.Run("a linked engine told to close answers, ends the app's pipes and lets the home go", func(t *testing.T) {
		home := filepath.Join(dir, "linked")
		e, err := compose.Start(ctx, o, home)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(e.Close)
		if pieces.Home != home {
			t.Errorf("the pieces' home %q", pieces.Home)
		}
		select {
		case <-graced:
		default:
		}
		other := e.OwnerPipe(ctx)
		ended := make(chan error, 1)
		go func() {
			buf := make([]byte, 1024)
			for {
				if _, err := other.Read(buf); err != nil {
					ended <- err
					return
				}
			}
		}()
		c, err := client.Over(ctx, e.OwnerPipe(ctx))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		run(t, c)
		// The pipes outlast the answer until the grace for it ends.
		fire := wait.Recv(t, "the grace to begin", graced)
		select {
		case err := <-ended:
			t.Errorf("the pipe ended before its grace: %v", err)
		default:
		}
		fire()
		wait.Recv(t, "the app's pipe to end", ended)
		wait.Until(t, "the home to be free", func() bool {
			again, err := compose.Start(ctx, o, home)
			if err == nil {
				again.Close()
			}
			return err == nil
		})
	}) {
		return
	}

	t.Run("a daemon told to close answers and exits", func(t *testing.T) {
		home := filepath.Join(dir, "daemon")
		serving, stop := context.WithCancel(ctx)
		defer stop()
		served := make(chan error, 1)
		go func() { served <- compose.Serve(serving, o, home) }()
		var c *client.Client
		wait.Until(t, "the daemon to answer", func() bool {
			c, err = client.Dial(ctx, home, client.NoStart())
			return err == nil
		})
		defer func() { _ = c.Close() }()
		run(t, c)
		if err := wait.Recv(t, "the daemon to exit", served); err != nil {
			t.Fatal(err)
		}
	})
}
