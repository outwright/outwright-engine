// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build perf

package compose

import "testing"

// SmallPerfStore is the generated store of the small perf mailbox (2,500 messages), kept in
// .build/perf/ between runs, for the timed suite of the user's actions.
func SmallPerfStore(t *testing.T) string { return cachedStore(t, smallStore) }
