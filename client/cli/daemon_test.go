// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/protocol"
)

type stopCall struct{ force, whenDone bool }

// runDaemon runs `outwright daemon …` with stop answering stopErr, and says how stop was called
// and what was dialed.
func runDaemon(t *testing.T, stopErr error, args ...string) (int, []stopCall, []dialMode) {
	t.Helper()
	var stops []stopCall
	var modes []dialMode
	e := env{
		dial: func(_ context.Context, m dialMode) (Conn, error) { modes = append(modes, m); return newFake(), nil },
		stop: func(force, whenDone bool) error { stops = append(stops, stopCall{force, whenDone}); return stopErr },
	}
	var out, errOut bytes.Buffer
	code := e.main(append([]string{"daemon"}, args...), strings.NewReader(""), &out, &errOut)
	return code, stops, modes
}

func TestStopTakesForceOrWhenDone(t *testing.T) {
	for flag, want := range map[string]stopCall{"": {}, "--force": {force: true}, "--when-done": {whenDone: true}} {
		args := []string{"stop"}
		if flag != "" {
			args = append(args, flag)
		}
		code, stops, _ := runDaemon(t, nil, args...)
		if code != exitDone || len(stops) != 1 || stops[0] != want {
			t.Errorf("stop %q: exit %d, stops %+v", flag, code, stops)
		}
	}
	if code, stops, _ := runDaemon(t, nil, "stop", "--force", "--when-done"); code != exitUsage || len(stops) != 0 {
		t.Errorf("both: exit %d, stops %+v", code, stops)
	}
}

func TestRestartStartsANewDaemon(t *testing.T) {
	code, stops, modes := runDaemon(t, nil, "restart")
	if code != exitDone || len(stops) != 1 || stops[0] != (stopCall{}) || len(modes) != 1 || modes[0] != dialCommand {
		t.Fatalf("exit %d, stops %+v, dialed %v", code, stops, modes)
	}
}

func TestAStopRefusedForJobsStartsNothing(t *testing.T) {
	refused := &client.JobsRunningError{Jobs: []protocol.JobSnapshot{{ID: "j1", Command: "mail.write", State: protocol.JobState("running")}}}
	for _, what := range []string{"stop", "restart"} {
		code, _, modes := runDaemon(t, refused, what)
		if code != exitFailed || len(modes) != 0 {
			t.Errorf("%s: exit %d, dialed %v", what, code, modes)
		}
	}
}
