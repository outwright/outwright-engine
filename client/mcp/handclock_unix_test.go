// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package mcp

import (
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// lookSignal moves the stand-in's clock: SIGWINCH, whose default is to be ignored, so one that
// reaches a process between an exec and its handler does no harm.
var lookSignal os.Signal = syscall.SIGWINCH

// handClock puts the stand-in's switcher on a clock the test moves (lookSignal): each signal ends
// the session's wait for input, one look at the executable, and moves the clock an hour on, past
// any settle or retry.
func handClock(sw *switcher) {
	looks := make(chan os.Signal, 1)
	signal.Notify(looks, lookSignal)
	var mu sync.Mutex
	now := time.Unix(1_900_000_000, 0)
	var waiting chan time.Time
	sw.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	sw.after = func(time.Duration) <-chan time.Time {
		fire := make(chan time.Time, 1)
		mu.Lock()
		waiting = fire
		mu.Unlock()
		return fire
	}
	go func() {
		for range looks {
			mu.Lock()
			now = now.Add(time.Hour)
			fire := waiting
			waiting = nil
			mu.Unlock()
			if fire != nil {
				fire <- time.Time{}
			}
		}
	}()
}
