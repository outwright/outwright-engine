// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/protocol"
)

// reporter is a command that tells what it found so far before its result, the secret param's
// value among it.
func reporter(name string, class protocol.Class) commands.Spec {
	return commands.Spec{
		Command: protocol.Command{Name: name, Title: "Report", Group: "Test", Class: class, Read: class == protocol.ClassRead,
			Params: []protocol.Param{{Name: "password", Kind: protocol.KindString, Secret: true}}},
		Run: func(_ context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
			r, ok := sink.(commands.Reporter)
			if !ok {
				return commands.Result{}, commands.Fail(protocol.CodeOwnerNeeded, "nothing can be told here")
			}
			r.Report("found one", map[string]any{"found": []string{"m1"}, "seen": req.Params["password"]})
			return commands.Result{Answer: "done"}, nil
		},
	}
}

// #170: what a command reports reaches its client before its result, as a progress event with
// the payload, whether it runs as a read on the connection or as a job, a secret kept out of it.
func TestAReportReachesTheClientBeforeTheResult(t *testing.T) {
	const secret = "s3cr3t-Zq9!"
	c := dial(t, newTestServer(t, reporter("test.report_read", protocol.ClassRead), reporter("test.report_job", protocol.ClassChange)))
	for _, name := range []string{"test.report_read", "test.report_job"} {
		events, end := c.run(protocol.CommandRequest{Command: name, Params: map[string]string{"password": secret}})
		if end.Type != protocol.TypeResult {
			t.Fatalf("%s ended %+v", name, end)
		}
		var told []protocol.Event
		for _, e := range events[:len(events)-1] {
			if e.Type == protocol.TypeProgress && e.Payload != nil {
				told = append(told, e)
			}
		}
		if len(told) != 1 || told[0].JobID != end.JobID {
			t.Fatalf("%s told %+v before %+v", name, told, end)
		}
		var p struct {
			Found []string `json:"found"`
		}
		if err := json.Unmarshal(told[0].Payload, &p); err != nil || len(p.Found) != 1 || p.Found[0] != "m1" {
			t.Errorf("%s told %s", name, told[0].Payload)
		}
		if strings.Contains(string(told[0].Payload), secret) {
			t.Errorf("%s told the secret: %s", name, told[0].Payload)
		}
	}
}
