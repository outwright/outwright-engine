// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"net/http"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
)

// dialTimeout bounds connecting and the TLS handshake; each request is bounded by its own wait.
const dialTimeout = 30 * time.Second

// NewHTTPClient is a client fit for a JMAP server (httpx.New): it goes to the server directly,
// gives up on a connection or TLS handshake that does not come, caps the answer's headers, and
// follows no redirect of its own (each request decides). It has no overall timeout, so the event
// source can stay open; every request carries its own deadline.
func NewHTTPClient() *http.Client {
	return httpx.New(httpx.Config{Protocol: "jmap", Dial: dialTimeout})
}

// defaultHTTP is the client a caller that names none is given.
var defaultHTTP = sync.OnceValue(NewHTTPClient)
