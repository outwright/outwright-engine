// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package app

import (
	"context"
	"sync"

	"github.com/outwright/outwright-engine/platform"
)

// Neighbours is the phone's Bonjour (Network.framework) for a direct setup move: advertise this
// device under a name until StopAdvertising, and browse a service, reporting each device resolved
// to sink, until StopBrowsing. Calls may come from any thread.
type Neighbours interface {
	Advertise(name string, port int64) error
	StopAdvertising(name string)
	Browse(service string, sink NeighbourSink) error
	StopBrowsing(service string)
}

// NeighbourSink takes the devices a browse finds, as each is resolved.
type NeighbourSink interface {
	Found(name, host string, port int64)
}

// neighbours is the phone's Bonjour as the engine's platform.Neighbours: a context's end stops it.
type neighbours struct{ n Neighbours }

func (a neighbours) Advertise(ctx context.Context, name string, port int) error {
	if err := a.n.Advertise(name, int64(port)); err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		a.n.StopAdvertising(name)
	}()
	return nil
}

func (a neighbours) Browse(ctx context.Context, service string) (<-chan platform.Neighbour, error) {
	s := &sink{ch: make(chan platform.Neighbour, 16), done: ctx.Done()}
	if err := a.n.Browse(service, s); err != nil {
		return nil, err
	}
	go func() {
		<-ctx.Done()
		a.n.StopBrowsing(service)
		s.close()
	}()
	return s.ch, nil
}

// sink passes found devices on until the browse ends; a find after that is dropped.
type sink struct {
	mu     sync.Mutex
	ch     chan platform.Neighbour
	done   <-chan struct{}
	closed bool
}

func (s *sink) Found(name, host string, port int64) {
	if port <= 0 || port > 65535 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.ch <- platform.Neighbour{Name: name, Host: host, Port: int(port)}:
	case <-s.done:
	default:
		// The engine reads them as they come; a full buffer drops the find rather than wait.
	}
}

func (s *sink) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.ch)
	}
}
