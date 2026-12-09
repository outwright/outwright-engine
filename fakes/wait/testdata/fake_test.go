// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package sample

func fake(s server) {
	s.DelayFetch(1)
	s.ThrottleBatch(2, "1")
	s.Throttle(3)
	_ = options{AcceptDelay: 1}
	s.AcceptDelay = 2
}
