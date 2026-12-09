// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"log/slog"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// What a command adds to its log line (ids, codes, durations) is on the line the daemon writes
// for it, beside its name, outcome and time.
func TestACommandsOwnFieldsAreOnItsLogLine(t *testing.T) {
	logs := &recorder{}
	read := commands.Spec{
		Command: protocol.Command{Name: "test.read", Title: "Read", Class: protocol.ClassRead, Read: true},
		Run: func(context.Context, commands.Request, commands.Sink) (commands.Result, error) {
			return commands.Result{Answer: "read", Log: []any{"account", "a1", "body", "fetched", "fetch_ms", int64(12)}}, nil
		},
	}
	cfg := testConfig(t, read)
	cfg.Log = slog.New(logs)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, end := dial(t, s).run(protocol.CommandRequest{Command: "test.read"}); end.Type != protocol.TypeResult {
		t.Fatalf("got %+v", end)
	}
	var line map[string]string
	for _, r := range logs.named("command") {
		if r["command"] == "test.read" {
			line = r
		}
	}
	if line == nil || line["account"] != "a1" || line["body"] != "fetched" || line["fetch_ms"] != "12" ||
		line["outcome"] != "done" || line["ms"] == "" {
		t.Fatalf("the command's line %v", line)
	}
}
