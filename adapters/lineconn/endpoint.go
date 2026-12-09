// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"strings"

	"github.com/outwright/outwright-engine/adapters/httpx"
)

// Security is how a connection is protected.
type Security string

const (
	// TLS is encrypted from the first byte.
	TLS Security = "tls"
	// StartTLS is plain until the protocol's STARTTLS, which is required: no credential is sent
	// before it.
	StartTLS Security = "starttls"
	// PlainLoopbackOnly is no encryption, and only to this computer (tests against the fakes).
	PlainLoopbackOnly Security = "plain-loopback"
)

// Endpoint is where a server is and how to reach it.
type Endpoint struct {
	Host     string   `json:"host"`
	Port     uint16   `json:"port"`
	Security Security `json:"security"`
}

// IsLoopback is whether Host names this computer (httpx.IsLoopback).
func (e Endpoint) IsLoopback() bool { return httpx.IsLoopback(e.Host) }

// dialHost is Host without the brackets of an IPv6 literal, and localhost without a final dot.
func (e Endpoint) dialHost() string {
	host := strings.TrimSuffix(strings.TrimPrefix(e.Host, "["), "]")
	if strings.ToLower(host) == "localhost." {
		// Dialed as the name every system keeps for this computer.
		return host[:len(host)-1]
	}
	return host
}
