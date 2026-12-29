// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package platform

import (
	"context"
	"errors"
)

// SetupService is the DNS-SD service type (RFC 6763) a device showing a setup's pairing code is
// advertised under, in the local domain (the setup file's format, "Finding the device").
const SetupService = "_outwright-setup._tcp"

// Neighbour is a device found on the local network: the instance name it is advertised under,
// resolved to a host and port to connect to.
type Neighbour struct {
	Name string
	Host string
	Port int
}

// Neighbours finds the other device of a direct setup move on the local network, and lets that one
// find this: DNS-SD under SetupService, with peer-to-peer links where the system has them. What it
// finds is hostile (anyone on the network may answer); the move's handshake is what proves the
// device holds the code.
type Neighbours interface {
	// Advertise announces this device under the instance name, listening on port, until ctx ends.
	// It returns once the announcement is up, or with why it is not.
	Advertise(ctx context.Context, name string, port int) error
	// Browse finds the devices announced under the instance name service, each as it is resolved,
	// until ctx ends; the channel is closed then.
	Browse(ctx context.Context, service string) (<-chan Neighbour, error)
}

// ErrNoNeighbours is a system with no local network discovery here: the direct move is not
// offered, and the setup file is the way.
var ErrNoNeighbours = errors.New("platform: no local network discovery")
