// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import "github.com/outwright/outwright-engine/store"

// How the store holds its database open, per host. Measured on a copy of a real store and on the
// generated one of 250,000 messages, a larger cache and memory-mapped reads made no read faster
// beyond the noise; these keep each host's memory in bounds.
var (
	// DaemonStore is the daemon's (a Mac's, or any computer's).
	DaemonStore = store.OpenOptions{Conns: 8, CacheKiB: 16 << 10}
	// PhoneStore is an engine's linked in a phone app, which has less memory to spend.
	PhoneStore = store.OpenOptions{Conns: 4, CacheKiB: 4 << 10}
)
