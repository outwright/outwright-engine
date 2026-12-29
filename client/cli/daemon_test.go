// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"syscall"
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

// The daemon's own commands at the command line: only status, stop and restart act on it, stop
// takes one of --force and --when-done, a restart starts a new daemon, a stop refused for running
// jobs starts nothing, and forget goes to the daemon as any command does.
func TestTheCommandLinesDaemonCommands(t *testing.T) {
	if !t.Run("stop takes --force or --when-done, never both, and install, uninstall and launch are not daemon actions", func(t *testing.T) {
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
		for _, what := range []string{"install", "uninstall", "launch"} {
			if code, stops, modes := runDaemon(t, nil, what); code != exitUsage || len(stops) != 0 || len(modes) != 0 {
				t.Errorf("daemon %s: exit %d", what, code)
			}
		}
	}) {
		return
	}
	if !t.Run("a restart stops and starts a new daemon, and a stop or restart refused for running jobs starts nothing", func(t *testing.T) {
		code, stops, modes := runDaemon(t, nil, "restart")
		if code != exitDone || len(stops) != 1 || stops[0] != (stopCall{}) || len(modes) != 1 || modes[0] != dialCommand {
			t.Fatalf("exit %d, stops %+v, dialed %v", code, stops, modes)
		}
		refused := &client.JobsRunningError{Jobs: []protocol.JobSnapshot{{ID: "j1", Command: "mail.write", State: protocol.JobState("running")}}}
		for _, what := range []string{"stop", "restart"} {
			code, _, modes := runDaemon(t, refused, what)
			if code != exitFailed || len(modes) != 0 {
				t.Errorf("%s: exit %d, dialed %v", what, code, modes)
			}
		}
	}) {
		return
	}
	if !t.Run("daemon forget goes to the daemon as a command", func(t *testing.T) {
		f := newFake()
		f.catalog.Commands = append(f.catalog.Commands, protocol.Command{Name: "accounts.forget", CLIPath: "daemon forget",
			Title: "Remove the passwords", Group: "Daemon", Class: protocol.ClassAccounts, Available: true})
		code, _, errOut, modes := runCLIModes(t, f, "daemon", "forget")
		if code != 0 || len(f.sent) != 1 || f.sent[0].Command != "accounts.forget" || len(modes) != 1 || modes[0] != dialCommand {
			t.Fatalf("exit %d (%s), sent %v, dialed %v", code, errOut, f.sent, modes)
		}
	}) {
		return
	}
	if !t.Run("daemon jobs lists what is being done now by the commands a person runs, and job control never replaces the daemon", func(t *testing.T) {
		f := presenting()
		f.jobs = []protocol.JobSnapshot{{ID: "j1", Command: "mail.write", State: protocol.JobRunning},
			{ID: "j2", Command: "mail.mark", State: protocol.JobDone}, {ID: "j3", Command: "mail.search", State: protocol.JobWaiting}}
		_, out, _ := runCLI(t, f, "daemon", "jobs")
		if !strings.Contains(out, "j1") || !strings.Contains(out, "write") || !strings.Contains(out, "j3") || strings.Contains(out, "j2") || strings.Contains(out, "mail.write") {
			t.Errorf("jobs:\n%s", out)
		}
		for _, args := range [][]string{{"daemon", "jobs"}, {"daemon", "attach", "j1"}, {"daemon", "cancel", "j1"}} {
			if _, _, _, modes := runCLIModes(t, newFake(), args...); len(modes) != 1 || modes[0] != dialJobControl {
				t.Errorf("%v dialed %v", args, modes)
			}
		}
		for _, args := range [][]string{{"jobs"}, {"attach", "j1"}, {"cancel", "j1"}} {
			if code, _, _ := runCLI(t, newFake(), args...); code != exitUsage {
				t.Errorf("%v: exit %d", args, code)
			}
		}
		if _, _, _, modes := runCLIModes(t, newFake(), "about"); len(modes) != 1 || modes[0] != dialCommand {
			t.Errorf("about dialed %v", modes)
		}
		var listed []protocol.JobSnapshot
		if code, out, _ := runCLI(t, newFake(), "--json", "daemon", "jobs"); code != 0 || json.Unmarshal([]byte(out), &listed) != nil || len(listed) != 1 || listed[0].ID != "j9" {
			t.Errorf("--json jobs: exit %d, %q", code, out)
		}
		if code, _, _ := runCLI(t, newFake(), "daemon", "cancel", "nope"); code != 1 {
			t.Errorf("cancel of an unknown job: exit %d", code)
		}
	}) {
		return
	}
	if !t.Run("status asks only a running daemon, and a stop or restart once the jobs are done dials nothing", func(t *testing.T) {
		for name, dialErr := range map[string]error{"running": nil, "not running": syscall.ENOENT, "refused": syscall.ECONNREFUSED, "other": errors.New("x")} {
			var modes []dialMode
			e := env{
				dial: func(_ context.Context, m dialMode) (Conn, error) {
					modes = append(modes, m)
					if dialErr != nil {
						return nil, dialErr
					}
					return newFake(), nil
				},
				stop: func(bool, bool) error { t.Error("status stopped the daemon"); return nil },
			}
			var out, errOut bytes.Buffer
			code := e.main([]string{"daemon", "status"}, strings.NewReader(""), &out, &errOut)
			want := exitDone
			if dialErr != nil {
				want = exitFailed
			}
			if code != want || len(modes) != 1 || modes[0] != dialStatus {
				t.Errorf("%s: exit %d, dialed %v", name, code, modes)
			}
		}
		for _, what := range []string{"stop", "restart"} {
			code, stops, modes := runDaemon(t, nil, what, "--when-done")
			if code != exitDone || len(stops) != 1 || !stops[0].whenDone || len(modes) != 0 {
				t.Errorf("%s --when-done: exit %d, stops %v, dialed %v", what, code, stops, modes)
			}
		}
		if code, _, _ := runDaemon(t, errors.New("gone"), "stop"); code != exitFailed {
			t.Errorf("a failed stop: exit %d", code)
		}
	}) {
		return
	}
}
