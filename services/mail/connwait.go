// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"sync/atomic"
	"time"
)

// connWaits is how long an owner's action waited for the account's connection, so its log line says
// how much of its time was the wait and how much the server's (the spec's figures for speed).
type connWaits struct{ total atomic.Int64 }

type connWaitsKey struct{}

// metered is ctx carrying a fresh connWaits, which every wait for the account's connection under it
// adds to.
func metered(ctx context.Context) (context.Context, *connWaits) {
	w := &connWaits{}
	return context.WithValue(ctx, connWaitsKey{}, w), w
}

// waited adds the time since started to ctx's connWaits, if it carries any.
func waited(ctx context.Context, started time.Time) {
	if w, ok := ctx.Value(connWaitsKey{}).(*connWaits); ok {
		w.total.Add(int64(time.Since(started)))
	}
}

func (w *connWaits) took() time.Duration { return time.Duration(w.total.Load()) }
