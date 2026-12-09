// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package app

import (
	"context"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// fakeBonjour is the phone's Bonjour: what it browses it reports to the sink, from another thread.
type fakeBonjour struct {
	mu          sync.Mutex
	advertised  []string
	stopped     []string
	browseStops int
	sink        NeighbourSink
}

func (f *fakeBonjour) Advertise(name string, port int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.advertised = append(f.advertised, name)
	return nil
}

func (f *fakeBonjour) StopAdvertising(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = append(f.stopped, name)
}

func (f *fakeBonjour) Browse(service string, sink NeighbourSink) error {
	f.mu.Lock()
	f.sink = sink
	f.mu.Unlock()
	go sink.Found("phone", "10.0.0.2", 7000)
	return nil
}

func (f *fakeBonjour) StopBrowsing(string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.browseStops++
}

func TestBrowseDeliversAndStopsWithTheContext(t *testing.T) {
	f := &fakeBonjour{}
	n := neighbours{f}
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := n.Browse(ctx, "_outwright-setup._tcp")
	if err != nil {
		t.Fatal(err)
	}
	if got := wait.Recv(t, "a find", ch); got.Name != "phone" || got.Host != "10.0.0.2" || got.Port != 7000 {
		t.Fatalf("got %+v", got)
	}
	cancel()
	for range ch {
	}
	// A late find after the end is dropped, never a send on a closed channel.
	f.sink.Found("late", "10.0.0.3", 1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.browseStops != 1 {
		t.Fatalf("stopped %d times", f.browseStops)
	}
}

func TestAdvertiseStopsWithTheContext(t *testing.T) {
	f := &fakeBonjour{}
	n := neighbours{f}
	ctx, cancel := context.WithCancel(context.Background())
	if err := n.Advertise(ctx, "Göran's iPhone", 7000); err != nil {
		t.Fatal(err)
	}
	cancel()
	wait.Until(t, "the advertising to stop", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.stopped) == 1
	})
}
