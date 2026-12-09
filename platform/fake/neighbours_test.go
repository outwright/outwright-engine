// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fake

import (
	"context"
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform"
)

var _ platform.Neighbours = (*Neighbours)(nil)

func next(t *testing.T, found <-chan platform.Neighbour) (platform.Neighbour, bool) {
	t.Helper()
	select {
	case n, ok := <-found:
		return n, ok
	case <-wait.Timeout():
		t.Fatalf("nothing found after %v", wait.Limit)
		return platform.Neighbour{}, false
	}
}

// A browse finds what is advertised under its name, before or after it began, and nothing else.
func TestNeighboursFindWhatIsAdvertised(t *testing.T) {
	n := &Neighbours{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := n.Advertise(ctx, "0123456789ab", 4242); err != nil {
		t.Fatal(err)
	}
	if err := n.Advertise(ctx, "other0000000", 4343); err != nil {
		t.Fatal(err)
	}
	found, err := n.Browse(ctx, "0123456789ab")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := next(t, found); got != (platform.Neighbour{Name: "0123456789ab", Host: "127.0.0.1", Port: 4242}) {
		t.Errorf("found %+v", got)
	}
	later, err := n.Browse(ctx, "abcdefabcdef")
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Advertise(ctx, "abcdefabcdef", 4444); err != nil {
		t.Fatal(err)
	}
	if got, _ := next(t, later); got.Port != 4444 {
		t.Errorf("found %+v", got)
	}
}

// What was planted is found first, as an attacker on the network answering before the device.
func TestNeighboursFindWhatWasPlantedFirst(t *testing.T) {
	n := &Neighbours{Planted: []platform.Neighbour{{Name: "0123456789ab", Host: "127.0.0.1", Port: 9}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = n.Advertise(ctx, "0123456789ab", 4242)
	found, _ := n.Browse(ctx, "0123456789ab")
	if first, _ := next(t, found); first.Port != 9 {
		t.Errorf("first %+v", first)
	}
	if second, _ := next(t, found); second.Port != 4242 {
		t.Errorf("second %+v", second)
	}
}

// An advertisement ends with its context, and a browse's channel closes with its own.
func TestNeighboursEndWithTheirContext(t *testing.T) {
	n := &Neighbours{}
	adCtx, endAd := context.WithCancel(context.Background())
	_ = n.Advertise(adCtx, "0123456789ab", 4242)
	endAd()
	wait.Until(t, "the advertisement to end with its context", func() bool { return !n.Advertised("0123456789ab") })
	ctx, cancel := context.WithCancel(context.Background())
	found, _ := n.Browse(ctx, "0123456789ab")
	cancel()
	if _, ok := next(t, found); ok {
		t.Error("found after its context ended")
	}
}

func TestNeighboursFailAsScripted(t *testing.T) {
	boom := errors.New("no network")
	n := &Neighbours{Err: boom}
	if err := n.Advertise(context.Background(), "x", 1); !errors.Is(err, boom) {
		t.Errorf("advertise %v", err)
	}
	if _, err := n.Browse(context.Background(), "x"); !errors.Is(err, boom) {
		t.Errorf("browse %v", err)
	}
}
