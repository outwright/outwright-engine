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

// headersWait bounds the wait for a request's answer (its status and headers), counted from when
// its body is written (a server's pause waited out is not in it), whatever the
// request may take in all: a download whose headers never come gives its place back then, not at
// blobTimeout. Longer than the event source's own wait (eventHeadersWait), which ends a stream
// first.
const headersWait = apiTimeout

// headersTimer runs f once d has passed, unless the stop it gives is called first:
// time.AfterFunc. A test sets it to run the bound out by hand.
var headersTimer = func(d time.Duration, f func()) (stop func() bool) { return time.AfterFunc(d, f).Stop }

// NewHTTPClient is a client fit for a JMAP server (httpx.New): it goes to the server directly,
// gives up on a connection or TLS handshake that does not come, caps the answer's headers, and
// follows no redirect of its own (each request decides). It has no overall timeout, so the event
// source can stay open; every request carries its own deadline.
func NewHTTPClient() *http.Client {
	return httpx.New(httpx.Config{Protocol: "jmap", Dial: dialTimeout})
}

// defaultHTTP is the client a caller that names none is given.
var defaultHTTP = sync.OnceValue(NewHTTPClient)
