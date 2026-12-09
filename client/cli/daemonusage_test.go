// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/protocol"
)

// The daemon has no login item: a client starts it on demand, so only status, stop and restart
// are daemon actions.
func TestOnlyStatusStopAndRestartAreDaemonActions(t *testing.T) {
	for _, what := range []string{"install", "uninstall", "launch"} {
		var out, errOut bytes.Buffer
		e := env{}
		if code := e.main([]string{"daemon", what}, strings.NewReader(""), &out, &errOut); code != exitUsage {
			t.Errorf("daemon %s: exit %d", what, code)
		}
	}
}

// daemon forget is the daemon's command accounts.forget, sent to it as any command is; stop stays the
// CLI's own.
func TestDaemonForgetIsSentAsACommand(t *testing.T) {
	f := newFake()
	f.catalog.Commands = append(f.catalog.Commands, protocol.Command{Name: "accounts.forget", CLIPath: "daemon forget",
		Title: "Remove the passwords", Group: "Daemon", Class: protocol.ClassAccounts, Available: true})
	code, _, errOut, modes := runCLIModes(t, f, "daemon", "forget")
	if code != 0 || len(f.sent) != 1 || f.sent[0].Command != "accounts.forget" || len(modes) != 1 || modes[0] != dialCommand {
		t.Fatalf("exit %d (%s), sent %v, dialed %v", code, errOut, f.sent, modes)
	}
	stopped := false
	var out, errs bytes.Buffer
	e := env{dial: func(context.Context, dialMode) (Conn, error) { return newFake(), nil },
		stop: func(bool, bool) error { stopped = true; return nil }}
	if code := e.main([]string{"daemon", "stop"}, strings.NewReader(""), &out, &errs); code != 0 || !stopped {
		t.Fatalf("daemon stop: exit %d, stopped %v (%s)", code, stopped, errs.String())
	}
}
