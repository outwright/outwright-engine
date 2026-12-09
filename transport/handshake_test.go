// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"strings"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// writerSpec answers whether its request came from an agent.
var writerSpec = commands.Spec{
	Command: protocol.Command{Name: "test.writer", Title: "Writer", Group: "Test", Class: protocol.ClassChange},
	Run: func(_ context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
		return commands.Result{Payload: map[string]bool{"agent": req.Writer.Agent}}, nil
	},
}

func named(name string) clientOpt {
	return func(_ *testClient, r *acp.InitializeRequest) {
		r.ClientInfo = &acp.Implementation{Name: name, Version: "1"}
	}
}

func agentOf(t *testing.T, opts ...clientOpt) bool {
	t.Helper()
	cfg := testConfig(t, writerSpec)
	listen(t, cfg)
	waitForSocket(t, cfg.Home)
	c := dialSocket(t, cfg.Home, opts...)
	_, end := c.run(protocol.CommandRequest{Command: "test.writer"})
	if end.Type != protocol.TypeResult {
		t.Fatalf("test.writer: %+v", end)
	}
	return strings.Contains(string(end.Payload), `"agent":true`)
}

func TestTheMCPServersConnectionWritesAsAnAgent(t *testing.T) {
	if !agentOf(t, named(protocol.ClientMCP)) {
		t.Error("the MCP server's command is not an agent's")
	}
	if agentOf(t, named("outwright")) || agentOf(t) {
		t.Error("another client's command is an agent's")
	}
}
