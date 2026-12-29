// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import "github.com/outwright/outwright-engine/platform"

// DaemonService is the keychain service the daemon keeps its secrets under.
const DaemonService = "app.outwright.daemon"

// Services is the Mac's platform services; the daemon shows new mail itself (Announce). team is the release's Apple team id, the
// composition's and never the open code's; the open build passes none and verifies no app.
func Services(team string) platform.Services {
	notify := NewNotifier()
	return platform.Services{Alert: Alert{}, Peers: NewPeers(team), Secrets: Secrets(DaemonService),
		Notify: notify, Announce: notify, Browser: NewBrowser(), Neighbours: Neighbours{}, Locale: Locale{}, Backups: Backups{}}
}
