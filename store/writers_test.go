// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"errors"
	"testing"

	"modernc.org/sqlite"
)

// shortBusyTimeout stands SQLite's busy timeout down to ms for the test, so a wait the size of a
// big store's writes is a wait the size of a test's.
func shortBusyTimeout(t *testing.T, ms int) {
	t.Helper()
	was := busyTimeoutMS
	busyTimeoutMS = ms
	t.Cleanup(func() { busyTimeoutMS = was })
}

// sqliteCode is err's SQLite result code (extended), 0 for none.
func sqliteCode(err error) int {
	var se *sqlite.Error
	if errors.As(err, &se) {
		return se.Code()
	}
	return 0
}

// manyMsgs is n messages from uid on.
func manyMsgs(uid uint32, n int) []msg {
	out := make([]msg, n)
	for i := range out {
		out[i] = msg{uid: uid + uint32(i), minutes: float64(i)}
	}
	return out
}
