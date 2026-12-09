// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// answering is a read that answers text as its payload.
func answeringText(name, text string) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{Name: name, Title: "Answer", Group: "Test", Class: protocol.ClassRead, Read: true},
		Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			return commands.Result{Payload: map[string]string{"text": text}}, nil
		},
	}
}

// An answer a line carries comes whole, a large one too; one larger than a line carries fails its
// command as too_large, and the connection goes on.
func TestAnAnswerTooLargeForALineFailsTheCommandNotTheConnection(t *testing.T) {
	large := strings.Repeat("a", 5<<20)
	huge := strings.Repeat("<b>", 1<<20)
	c := dial(t, newTestServer(t, answeringText("test.large", large), answeringText("test.huge", huge)))
	if _, end := c.run(protocol.CommandRequest{Command: "test.large"}); end.Type != protocol.TypeResult ||
		!strings.Contains(string(end.Payload), large) {
		t.Fatalf("a large answer: %s %s", end.Type, end.Code)
	}
	if _, end := c.run(protocol.CommandRequest{Command: "test.huge"}); end.Type != protocol.TypeError || end.Code != protocol.CodeTooLarge {
		t.Fatalf("a huge answer: %s %s", end.Type, end.Code)
	}
	if _, end := c.run(protocol.CommandRequest{Command: "about"}); end.Type != protocol.TypeResult {
		t.Fatalf("after it: %+v", end)
	}
}
