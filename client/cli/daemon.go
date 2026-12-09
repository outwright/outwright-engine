// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package cli

import (
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/outwright/outwright-engine/client"
)

// daemonArgs reads `daemon <what> [--force|--when-done]`; the flags only for stop and restart,
// at most one of them.
func daemonArgs(args []string) (what string, force, whenDone, ok bool) {
	if len(args) == 0 || !slices.Contains([]string{"status", "stop", "restart"}, args[0]) {
		return "", false, false, false
	}
	what = args[0]
	for _, a := range args[1:] {
		switch {
		case what != "stop" && what != "restart":
			return "", false, false, false
		case a == "--force" && !force:
			force = true
		case a == "--when-done" && !whenDone:
			whenDone = true
		default:
			return "", false, false, false
		}
	}
	return what, force, whenDone, !(force && whenDone)
}

// failedFor says why the daemon couldn't be used or stopped: the jobs running, and how to stop
// once they end, or the error.
func failedFor(err error, stdout, stderr io.Writer) {
	var running *client.JobsRunningError
	if !errors.As(err, &running) {
		fmt.Fprintln(stderr, "outwright:", err)
		return
	}
	fmt.Fprintln(stderr, "outwright: Outwright is busy with:")
	renderer{out: stdout, err: stderr}.jobs(running.Jobs)
	fmt.Fprintln(stderr, "Run it again with --when-done to wait until they are done, or --force to stop them now.")
}

// daemonUsage is how the daemon's own commands are written.
const daemonUsage = "usage: outwright daemon status | stop | restart [--when-done | --force] | jobs | attach <job> | cancel <job> | forget"
