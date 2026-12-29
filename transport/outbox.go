// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"cmp"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/protocol"
)

const (
	// maxQueued is how much a connection may fall behind before it is dropped: a client that
	// stopped reading never holds up the daemon or anyone else. It holds the longest line and
	// 4 MiB more.
	maxQueued = protocol.MaxLine + 4<<20
	// writeTimeout is how long one write may take before the connection is dropped.
	writeTimeout = 10 * time.Second
)

var errDropped = errors.New("transport: the client fell too far behind and was dropped")

// outbox is a connection's outgoing bytes: every write is queued at once and written by one
// goroutine of the connection's own, in order.
type outbox struct {
	nc net.Conn
	// timeout is how long one write may take before the connection is dropped.
	timeout time.Duration
	mu      sync.Mutex
	q       []queued
	size    int
	shut    bool
	wake    chan struct{}
	// limit is how much may be queued; the zero value is maxQueued.
	limit int
	// log hears of a line that waited long in the queue (slowQueued); nil hears of none.
	log *slog.Logger
}

// queued is a line waiting, and since when.
type queued struct {
	b  []byte
	at time.Time
}

// slowQueued is how long a line may wait in the queue before its wait is logged: a reply held
// behind the broadcasts before it reaches the client late, which the command's own times miss.
const slowQueued = 100 * time.Millisecond

func newOutbox(nc net.Conn, timeout time.Duration, limit int, log *slog.Logger) *outbox {
	o := &outbox{nc: nc, timeout: cmp.Or(timeout, writeTimeout), wake: make(chan struct{}, 1), limit: cmp.Or(limit, maxQueued), log: log}
	go o.run()
	return o
}

// Write queues b and never blocks. A connection over maxQueued is closed.
func (o *outbox) Write(b []byte) (int, error) {
	o.mu.Lock()
	if o.shut {
		o.mu.Unlock()
		return 0, errDropped
	}
	if o.size+len(b) > o.limit {
		o.shut = true
		o.mu.Unlock()
		_ = o.nc.Close()
		return 0, errDropped
	}
	o.q = append(o.q, queued{b: append([]byte(nil), b...), at: time.Now()})
	o.size += len(b)
	o.mu.Unlock()
	select {
	case o.wake <- struct{}{}:
	default:
	}
	return len(b), nil
}

// close stops the writer once the connection has ended.
func (o *outbox) close() {
	o.mu.Lock()
	o.shut = true
	o.mu.Unlock()
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

func (o *outbox) run() {
	// A slow episode: the lines behind a slow one waited too, so its first line is logged, then one
	// line once the queue has caught up, never a line each.
	slow, longest := 0, time.Duration(0)
	for {
		o.mu.Lock()
		if len(o.q) == 0 {
			shut := o.shut
			o.mu.Unlock()
			if shut {
				return
			}
			<-o.wake
			continue
		}
		next := o.q[0]
		b := next.b
		o.q[0] = queued{}
		o.q = o.q[1:]
		o.size -= len(b)
		behind, behindBytes := len(o.q), o.size
		o.mu.Unlock()
		waited := time.Since(next.at)
		_ = o.nc.SetWriteDeadline(time.Now().Add(o.timeout))
		writing := time.Now()
		_, err := o.nc.Write(b)
		// The time in the queue, and the write's own: a client reading slowly shows in the write.
		if wrote := time.Since(writing); (waited >= slowQueued || wrote >= slowQueued) && o.log != nil {
			if slow == 0 {
				o.log.Info("outbox slow", "waited_ms", waited.Milliseconds(), "write_ms", wrote.Milliseconds(), "bytes", len(b),
					"behind", behind, "behind_bytes", behindBytes)
			}
			slow++
			longest = max(longest, waited, wrote)
		}
		if slow > 0 && behind == 0 && o.log != nil {
			o.log.Info("outbox caught up", "slow_lines", slow, "longest_ms", longest.Milliseconds())
			slow, longest = 0, 0
		}
		if err != nil {
			o.mu.Lock()
			o.shut, o.q, o.size = true, nil, 0
			o.mu.Unlock()
			_ = o.nc.Close()
			return
		}
	}
}
