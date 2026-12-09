// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"cmp"
	"errors"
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
	q       [][]byte
	size    int
	shut    bool
	wake    chan struct{}
}

func newOutbox(nc net.Conn, timeout time.Duration) *outbox {
	o := &outbox{nc: nc, timeout: cmp.Or(timeout, writeTimeout), wake: make(chan struct{}, 1)}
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
	if o.size+len(b) > maxQueued {
		o.shut = true
		o.mu.Unlock()
		_ = o.nc.Close()
		return 0, errDropped
	}
	o.q = append(o.q, append([]byte(nil), b...))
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
		b := o.q[0]
		o.q[0] = nil
		o.q = o.q[1:]
		o.size -= len(b)
		o.mu.Unlock()
		_ = o.nc.SetWriteDeadline(time.Now().Add(o.timeout))
		if _, err := o.nc.Write(b); err != nil {
			o.mu.Lock()
			o.shut, o.q, o.size = true, nil, 0
			o.mu.Unlock()
			_ = o.nc.Close()
			return
		}
	}
}
