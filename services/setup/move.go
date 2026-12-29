// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"errors"
	"fmt"
	"time"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/platform"
)

// MoveOptions bounds a direct move; a zero field is the setup format's.
type MoveOptions struct {
	// ListenAddress is where the showing device listens: "" for every interface, "127.0.0.1:0"
	// for this computer only, as tests do.
	ListenAddress string
	// CodeLife is how long a code shown waits for the device that scans it: 5 minutes.
	CodeLife time.Duration
	// FindWithin is how long the scanning device looks for the other and connects: 30 seconds.
	FindWithin time.Duration
	// TypeCode bounds the sending side's wait for hello while the owner types the confirmation
	// code on the other device: 5 minutes.
	TypeCode time.Duration
	// Times bounds the handshake and the records.
	Times adapter.Times
	// dial connects to a device found: adapter.Dial; tests stand in for the network.
	dial dialFunc
	// step fires when StepAfter has passed on the address dialled last: time.After; tests fire it
	// by hand.
	step func() <-chan time.Time
	// after, when set (by tests), makes the move's other timers (the code's life, a silent
	// connection's, the handshake's, the look for the other device) in place of time.After: the
	// test runs them out by hand.
	after func(time.Duration) <-chan time.Time
}

func (o MoveOptions) withDefaults() MoveOptions {
	if o.CodeLife <= 0 {
		o.CodeLife = 5 * time.Minute
	}
	if o.FindWithin <= 0 {
		o.FindWithin = 30 * time.Second
	}
	if o.TypeCode <= 0 {
		o.TypeCode = 5 * time.Minute
	}
	if o.dial == nil {
		o.dial = adapter.Dial
	}
	if o.step == nil {
		o.step = func() <-chan time.Time { return time.After(StepAfter) }
	}
	if o.after != nil && o.Times.After == nil {
		o.Times.After = o.after
	}
	return o
}

// ErrSpent is a device that connected to the code shown and did not finish the handshake in
// time: the code is used up, though no device was shown to hold the wrong one.
var ErrSpent = errors.New("setup: a device connected and did not finish connecting; the code is used up")

// Show is the device that shows code: it listens, advertises the code's service through nb, takes
// the first device that connects and speaks, and shakes hands with it as the responder. A
// connection that closes or stays silent before it speaks (the other device looking the service
// up, a port scan) is passed over and the code stays shown (adapter.Listener.Accept). The
// advertisement ends at the first connection that speaks, or when the code runs out (ErrTimedOut)
// or ctx ends (ErrConnectionLost); a device that speaks but does not prove it holds the code uses
// it up (ErrHandshakeFailed), and one that does not finish the handshake in time too (ErrSpent).
// Without neighbours there is no move: platform.ErrNoNeighbours.
func Show(ctx context.Context, nb platform.Neighbours, code adapter.PairingCode, o MoveOptions) (*adapter.Channel, error) {
	if nb == nil {
		return nil, platform.ErrNoNeighbours
	}
	o = o.withDefaults()
	listener, err := adapter.Listen(o.ListenAddress)
	if err != nil {
		return nil, err
	}
	defer listener.Stop()
	if o.after != nil {
		listener.TimeWith(o.after)
	}
	advertising, stop := context.WithCancel(ctx)
	defer stop()
	if err := nb.Advertise(advertising, code.Service, listener.Port()); err != nil {
		return nil, fmt.Errorf("%w: %w", platform.ErrNoNeighbours, err)
	}
	stream, err := listener.Accept(ctx, o.CodeLife)
	stop()
	if err != nil {
		return nil, err
	}
	ch, err := adapter.Connect(ctx, stream, code, false, o.Times)
	if errors.Is(err, adapter.ErrTimedOut) {
		return nil, ErrSpent
	}
	return ch, err
}

// Scan is the device that scanned code: it looks for the code's service through nb, connects to
// the first device found that answers, and shakes hands with it as the initiator. Every address
// found for the code's name is dialled as it comes, in order (connectFirst): one that refuses is
// passed at once, and one that does not answer within StepAfter has the next dialled beside it, so
// an address that drops the connection attempt never holds the others up. Nothing found and
// connected within FindWithin is ErrTimedOut. A device that answers but does not hold the code
// (another on the network answering first among them) ends the move with ErrHandshakeFailed: the
// code is used up, and no other is tried.
func Scan(ctx context.Context, nb platform.Neighbours, code adapter.PairingCode, o MoveOptions) (*adapter.Channel, error) {
	if nb == nil {
		return nil, platform.ErrNoNeighbours
	}
	o = o.withDefaults()
	finding, stop := context.WithTimeout(ctx, o.FindWithin)
	defer stop()
	// The look ends when its timer fires: the deadline above bounds each dial too.
	after := o.after
	if after == nil {
		after = time.After
	}
	passed := after(o.FindWithin)
	go func() {
		select {
		case <-passed:
			stop()
		case <-finding.Done():
		}
	}()
	found, err := nb.Browse(finding, code.Service)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", platform.ErrNoNeighbours, err)
	}
	stream := connectFirst(finding, found, code.Service, o.dial, o.step)
	stop()
	if stream == nil {
		if ctx.Err() != nil {
			return nil, adapter.ErrConnectionLost
		}
		return nil, adapter.ErrTimedOut
	}
	return adapter.Connect(ctx, stream, code, true, o.Times)
}

// StepAfter is how long the scanning device waits on an address that has not answered before it
// dials the next one found beside it.
const StepAfter = time.Second

// maxAddresses bounds the addresses a scan dials: what a browse finds is hostile.
const maxAddresses = 32

type dialFunc func(ctx context.Context, host string, port int, within time.Duration) (adapter.Stream, error)

// connectFirst is the first connection made to an address found under name, nil when none is made
// before ctx ends or the browse does. Addresses are dialled in the order found: the next as soon as
// the one dialled last has failed or StepAfter has passed, so several may be under way at once;
// each dial has the time left. Only the first to connect is kept: any other is closed unused, so
// the code is tried against one device.
func connectFirst(ctx context.Context, found <-chan platform.Neighbour, name string, dial dialFunc,
	after func() <-chan time.Time) adapter.Stream {
	racing, cancel := context.WithCancel(ctx)
	defer cancel()
	type dialled struct {
		turn   int
		stream adapter.Stream
	}
	results := make(chan dialled)
	var queue []platform.Neighbour
	seen := map[platform.Neighbour]bool{}
	turn, pending := 0, 0
	// waiting is true while the address dialled last has neither failed nor had StepAfter.
	waiting := false
	var step <-chan time.Time
	for {
		if len(queue) > 0 && !waiting {
			n := queue[0]
			queue = queue[1:]
			turn++
			pending++
			waiting = true
			step = after()
			go func(n platform.Neighbour, turn int) {
				stream, err := dial(racing, n.Host, n.Port, time.Until(deadlineOf(racing)))
				if err != nil {
					stream = nil
				}
				select {
				case results <- dialled{turn, stream}:
				case <-racing.Done():
					if stream != nil {
						_ = stream.Close()
					}
				}
			}(n, turn)
		}
		if found == nil && pending == 0 && len(queue) == 0 {
			return nil
		}
		select {
		case n, ok := <-found:
			switch {
			case !ok:
				found = nil
			case n.Name == name && !seen[n] && len(seen) < maxAddresses:
				seen[n] = true
				queue = append(queue, n)
			}
		case r := <-results:
			pending--
			if r.stream != nil {
				return r.stream
			}
			if r.turn == turn {
				waiting = false
			}
		case <-step:
			waiting = false
		case <-racing.Done():
			return nil
		}
	}
}

func deadlineOf(ctx context.Context) time.Time {
	d, ok := ctx.Deadline()
	if !ok {
		return time.Now().Add(time.Hour)
	}
	return d
}
