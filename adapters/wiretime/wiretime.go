// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package wiretime tells how long each request to a server took: an IMAP command to its tagged
// answer, an SMTP command to its reply, an HTTP request to its answer's headers. The protocol
// adapters observe each one; the composition sets the one observer, which logs it, so a slow step
// can be put down to the server and the network or to the engine. A request carries no mail: its
// protocol, its verb or method, the server it went to and its time, never an argument, a path, a
// folder's name or an address. IMAP's IDLE is not timed: it waits for the server to speak, and its
// time says nothing of how fast the server answers.
package wiretime

import (
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Request is one request to a server and how long it took.
type Request struct {
	// Protocol is "imap", "smtp" or "http".
	Protocol string
	// Op is the IMAP or SMTP command's verb, upper-cased, or the HTTP method.
	Op string
	// Server is the host and port the request went to.
	Server string
	// Started is when its first byte was written.
	Started time.Time
	// Took is how long until its answer: the tagged completion, the reply, the answer's headers.
	Took time.Duration
	// Failed is a request the server refused or that ended without an answer.
	Failed bool
	// Status is an HTTP answer's status code; 0 for IMAP and SMTP, and for a request without an answer.
	Status int
}

var observer atomic.Pointer[func(Request)]

// SetObserver sets the one observer of every request; nil observes nothing. The composition sets it
// once, before any request.
func SetObserver(f func(Request)) {
	if f == nil {
		observer.Store(nil)
		return
	}
	observer.Store(&f)
}

// Observe hands r to the observer, when one is set.
func Observe(r Request) {
	if f := observer.Load(); f != nil {
		(*f)(r)
	}
}

// On is whether an observer is set, so an adapter can skip timing what nobody reads.
func On() bool { return observer.Load() != nil }

// Server is host and port as a Request names them.
func Server(host string, port int) string { return net.JoinHostPort(host, strconv.Itoa(port)) }

// Verb is word upper-cased when it is a protocol verb (letters only, at most 16 of them), and
// "OTHER" when it is not, so nothing but a verb is ever told.
func Verb(word string) string {
	if word == "" || len(word) > 16 {
		return "OTHER"
	}
	for _, r := range word {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return "OTHER"
		}
	}
	return strings.ToUpper(word)
}
