// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fake

import (
	"context"
	"sync"

	"github.com/outwright/outwright-engine/platform"
)

// Neighbours is a local network in memory: what is advertised is found by a browse for its name,
// on Host (127.0.0.1 when empty), as every device were on this computer. It is also what the
// systems without discovery of their own use, until they have one.
type Neighbours struct {
	mu   sync.Mutex
	ads  []platform.Neighbour
	wake chan struct{}
	// Host is where what is advertised is found; empty is 127.0.0.1.
	Host string
	// Planted is found by every browse for its name before anything advertised: another device
	// on the network answering first.
	Planted []platform.Neighbour
	// Err fails every call, as a network with no discovery.
	Err error
}

// signal wakes every browse; the caller holds mu.
func (n *Neighbours) signal() {
	if n.wake != nil {
		close(n.wake)
	}
	n.wake = make(chan struct{})
}

// Advertise announces name and port until ctx ends.
func (n *Neighbours) Advertise(ctx context.Context, name string, port int) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.Err != nil {
		return n.Err
	}
	host := n.Host
	if host == "" {
		host = "127.0.0.1"
	}
	ad := platform.Neighbour{Name: name, Host: host, Port: port}
	n.ads = append(n.ads, ad)
	n.signal()
	context.AfterFunc(ctx, func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		for i, a := range n.ads {
			if a == ad {
				n.ads = append(n.ads[:i], n.ads[i+1:]...)
				break
			}
		}
		n.signal()
	})
	return nil
}

// Advertised is true while something is announced under name.
func (n *Neighbours) Advertised(name string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, a := range n.ads {
		if a.Name == name {
			return true
		}
	}
	return false
}

// Browse finds what is planted and advertised under service, each once, until ctx ends.
func (n *Neighbours) Browse(ctx context.Context, service string) (<-chan platform.Neighbour, error) {
	n.mu.Lock()
	if n.Err != nil {
		defer n.mu.Unlock()
		return nil, n.Err
	}
	if n.wake == nil {
		n.wake = make(chan struct{})
	}
	n.mu.Unlock()
	found := make(chan platform.Neighbour)
	go func() {
		defer close(found)
		seen := map[platform.Neighbour]bool{}
		for {
			n.mu.Lock()
			fresh := []platform.Neighbour{}
			for _, a := range append(append([]platform.Neighbour(nil), n.Planted...), n.ads...) {
				if a.Name == service && !seen[a] {
					seen[a] = true
					fresh = append(fresh, a)
				}
			}
			wake := n.wake
			n.mu.Unlock()
			for _, a := range fresh {
				select {
				case found <- a:
				case <-ctx.Done():
					return
				}
			}
			select {
			case <-wake:
			case <-ctx.Done():
				return
			}
		}
	}()
	return found, nil
}
