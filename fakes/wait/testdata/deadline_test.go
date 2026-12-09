// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package sample

import (
	"context"
	"net/http"
	"time"
)

type options struct{ Timeout, IdleTimeout time.Duration }

func deadlines(ctx context.Context, start time.Time, limit time.Duration, refresh func(time.Time), o *options) {
	context.WithDeadline(ctx, time.Now().Add(time.Second))
	refresh(time.Now().Add(10 * time.Second))
	refresh(time.Now().Add(time.Duration(500) * time.Millisecond))
	_ = time.Now().Sub(start)
	_ = &http.Client{Timeout: 50 * time.Millisecond}
	_ = options{IdleTimeout: 200 * time.Millisecond}
	o.IdleTimeout = 100 * time.Millisecond
	_ = time.Until(start)
	// What passes: a deadline already past, one in the past, one from the wait limit, a long one.
	context.WithDeadline(ctx, time.Now())
	refresh(time.Now().Add(-time.Second))
	refresh(time.Now().Add(limit))
	refresh(time.Now().Add(2 * limit))
	refresh(time.Now().Add(time.Hour))
	_ = http.Client{Timeout: limit}
	_ = http.Client{Timeout: time.Minute}
	_ = options{Timeout: time.Nanosecond}
	o.Timeout = 2 * limit
	_ = start.Sub(start)
}
