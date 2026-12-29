// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/protocol"
)

// A broadcast to the apps reaches the Outwright apps that opted in and nobody else (not the command
// line or the MCP server, not an app that did not opt in), says whether any did, and an app that
// opts in later is announced to the composition so it can tell what was held for it.
func TestBroadcastToAppsReachesAppsOnly(t *testing.T) {
	peers := &verdicts{}
	var listening atomic.Int32
	cfg := testConfig(t)
	cfg.Platform = platform.Services{Peers: peers}
	cfg.AppListening = func() { listening.Add(1) }
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	fault := protocol.Event{Type: protocol.TypeFault, Payload: []byte(`{"kind":"a.b","detail":"x"}`)}
	scenario(t,
		step{"nobody connected, or only the command line, or an app that did not opt in: not received", func(t *testing.T) {
			if s.BroadcastToApps(fault) {
				t.Fatal("received by nobody")
			}
			cli := dial(t, s, withBroadcasts())
			peers.willBeOurs()
			quiet := dial(t, s)
			if s.BroadcastToApps(fault) || cli.gotBroadcast(protocol.TypeFault) || quiet.gotBroadcast(protocol.TypeFault) || listening.Load() != 0 {
				t.Fatalf("the command line or an app not listening received it, or an app was announced (%d)", listening.Load())
			}
		}},
		step{"an app that opts in is announced, and receives it; the command line still does not", func(t *testing.T) {
			cli := dial(t, s, withBroadcasts())
			peers.willBeOurs()
			app := dial(t, s, withBroadcasts())
			if listening.Load() != 1 {
				t.Fatalf("announced %d times", listening.Load())
			}
			if !s.BroadcastToApps(fault) {
				t.Fatal("an app is listening and was not told")
			}
			wait.Until(t, "the app to be told", func() bool { return app.gotBroadcast(protocol.TypeFault) })
			if cli.gotBroadcast(protocol.TypeFault) {
				t.Fatal("the command line was told")
			}
		}},
	)
}
