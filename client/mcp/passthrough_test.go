// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"context"
	"slices"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/outwright/outwright-engine/protocol"
)

// passThrough is, for a test of how answers are shaped, one tool per command of a catalog that
// runs that command with the arguments as given: no build offers such tools.
func passThrough(cat protocol.Catalog) []Tool {
	var out []Tool
	for _, c := range cat.Commands {
		if !c.Available || c.NotForAgents || c.Name == protocol.CommandCatalog || strings.HasPrefix(c.Name, protocol.ControlPrefix) {
			continue
		}
		name := c.Name
		out = append(out, Tool{Name: strings.ReplaceAll(name, ".", "_"), Title: c.Title, Summary: c.Summary, Class: c.Class,
			Destructive: c.Destructive, Params: c.Params, Uses: []string{name},
			Call: func(ctx context.Context, call *Call) *sdk.CallToolResult { return call.Answer(ctx, name, call.Args()) }})
	}
	return out
}

// passThroughOf is passThrough for the commands named only.
func passThroughOf(t *testing.T, d Daemon, commands ...string) []Tool {
	t.Helper()
	cat, err := d.Catalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(passThrough(cat), func(tl Tool) bool { return !slices.Contains(commands, tl.Uses[0]) })
}
