// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package darwin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net"
	"strconv"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform"
)

var _ platform.Neighbours = Neighbours{}

// Through the Mac's own mDNSResponder: a device advertised under a random name is found by a
// browse for that name, resolved to a host and port this computer can connect to.
func TestNeighboursFindAnAdvertisedDevice(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := hex.EncodeToString(b)

	ctx := wait.Context(t)
	if err := (Neighbours{}).Advertise(ctx, name, port); err != nil {
		t.Fatal(err)
	}
	found, err := (Neighbours{}).Browse(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case n, ok := <-found:
		if !ok {
			t.Fatal("the browse ended without finding")
		}
		if n.Name != name || n.Port != port || n.Host == "" {
			t.Fatalf("found %+v", n)
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(n.Host, strconv.Itoa(n.Port)), wait.Limit)
		if err != nil {
			t.Fatalf("connecting to %s: %v", n.Host, err)
		}
		conn.Close()
	case <-ctx.Done():
		t.Fatalf("nothing found after %v", wait.Limit)
	}
}

// A browse for another name finds nothing, and its channel closes when its context ends.
func TestNeighboursBrowseEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var mu sync.Mutex
	decided := map[string]bool{}
	found, err := browse(ctx, "000000000000", func(name string, taken bool) {
		mu.Lock()
		defer mu.Unlock()
		decided[name] = taken
	})
	if err != nil {
		t.Fatal(err)
	}
	// A device advertised under another name: the browse is told of it, and leaves it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := hex.EncodeToString(b)
	if err := (Neighbours{}).Advertise(ctx, name, ln.Addr().(*net.TCPAddr).Port); err != nil {
		t.Fatal(err)
	}
	var taken, told bool
	wait.Until(t, "the browse to be told of the device advertised under another name", func() bool {
		mu.Lock()
		defer mu.Unlock()
		taken, told = decided[name]
		return told
	})
	if taken {
		t.Fatalf("the browse for 000000000000 took %s", name)
	}
	cancel()
	wait.Returns(t, "the browse's channel to close once its context ended", func() {
		for n := range found {
			t.Errorf("found %+v", n)
		}
	})
}

func TestNeighboursRefuseABadNameOrPort(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		port int
	}{{"", 1}, {"x", 0}, {"x", 70000}, {string(make([]byte, 64)), 1}} {
		if err := (Neighbours{}).Advertise(ctx, c.name, c.port); err == nil {
			t.Errorf("advertised %q on %d", c.name, c.port)
		}
	}
}
