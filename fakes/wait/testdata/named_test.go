// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package sample

import "time"

type pacing struct{ probeWait, retryDelay, pollInterval time.Duration }

func named(p *pacing, limit time.Duration) {
	p.probeWait = 200 * time.Millisecond
	p.retryDelay = time.Second
	_ = pacing{pollInterval: 50 * time.Millisecond}
	settleWait := 10 * time.Millisecond
	var idleTimeout = 2 * time.Second
	timeout := time.Second
	const flushDelay = 5 * time.Millisecond
	// What passes: from the wait limit, a long one, none, another name.
	p.probeWait = limit
	p.retryDelay = time.Hour
	_ = pacing{pollInterval: 0}
	waits := 3 * time.Second
	_, _, _, _, _ = settleWait, idleTimeout, timeout, flushDelay, waits
}

type rule struct{ Interval int }

// A count named so is no wait.
var _ = rule{Interval: 2}

type move struct{ FindWithin, CodeLife, Poll, Handshake time.Duration }

func moves(m *move) {
	m.FindWithin = 100 * time.Millisecond
	_ = move{CodeLife: 100 * time.Millisecond, Poll: 20 * time.Millisecond}
	m.Handshake = time.Second
	// What passes: a value a test compares against.
	want := move{Poll: 20 * time.Millisecond}
	var expected = move{CodeLife: time.Second}
	_, _ = want, expected
}
