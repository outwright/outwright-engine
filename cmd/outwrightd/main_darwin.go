// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Command outwrightd is the open build's daemon, on the Mac; on any other system it refuses to
// start (main_other.go).
package main

import (
	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/platform/darwin"
)

// team is the Apple team whose Outwright apps the daemon verifies as the owner's, set by whoever
// builds it (make daemon-open with OUTWRIGHT_TEAM, through -ldflags -X main.team=…) to the team
// they sign the Mac app with. Empty, as the published build is, it verifies no app: every confirm
// is the system alert, and the app's own commands are refused to the app.
var team string

// clientDocument is the https URL of the build's OAuth Client ID Metadata Document, set by whoever
// builds it (-ldflags -X main.clientDocument=…); empty, as the published build is, names none.
var clientDocument string

func main() {
	darwin.OwnBundle()
	darwin.Main(func() int {
		o := compose.Open(darwin.Services(team))
		o.ClientDocument = clientDocument
		return compose.Daemon(o)
	})
}
