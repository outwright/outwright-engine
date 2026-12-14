// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package pauses gives tests a retry.Waits that waits no real time: its clock is a day on each
// time it is read, so every pause a server asks for is over by the time it is waited for. A test
// whose server asks to wait then sees the client send again, and the server's answer after the
// last try, without a clock deciding it.
package pauses

import (
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/retry"
)

// Skipped is a retry.Waits whose pauses are over as soon as they are set.
func Skipped() *retry.Waits {
	c := &clock{now: time.Unix(1e9, 0)}
	return &retry.Waits{Now: c.read, After: c.after}
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

// read is a day after the last read: longer than any pause (retry's longest is an hour).
func (c *clock) read() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(24*time.Hour + time.Second)
	return c.now
}

// after fires at once, should a wait start at all.
func (c *clock) after(_ time.Duration, f func()) func() bool {
	go f()
	return func() bool { return false }
}
