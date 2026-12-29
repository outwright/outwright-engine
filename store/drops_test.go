// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

// manyFrom is n messages from bo, numbered from uid 1.
func manyFrom(n int) []msg {
	out := make([]msg, n)
	for i := range out {
		out[i] = msg{uid: uint32(i + 1), from: "bo@example.org"}
	}
	return out
}

// count is the answer of a count query.
func (f *fixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	f.must(f.s.db.QueryRowContext(ctx, query, args...).Scan(&n))
	return n
}
