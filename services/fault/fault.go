// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package fault is where a service says that a fault of ours was found: one of our services, our
// registration with a provider, or a request our code builds is refused or broken, and nothing
// the owner or their server did. It is logged and told to the clients as the fault broadcast,
// once per kind per hour, so a renewal that retries for ever does not flood.
package fault

import (
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// MaxDetail bounds a fault's detail, in bytes.
const MaxDetail = 1000

// Every is how long a kind that was reported is quiet.
const Every = time.Hour

// Config is what a Reporter needs.
type Config struct {
	// Told is given each fault that is reported, its kind and its detail, and answers whether an
	// Outwright app received it; nil tells nobody (it is still logged, and counts as received).
	Told func(kind, detail string) bool
	// Log notes each fault; nil notes nothing.
	Log *slog.Logger
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// MaxHeld is the most kinds held at once for want of an app to tell them to.
const MaxHeld = 16

// Reporter reports faults. A nil Reporter does nothing.
type Reporter struct {
	cfg Config
	mu  sync.Mutex
	// last is when each kind was last received by an app; the hour runs from it.
	last map[string]time.Time
	// held is the latest fault of each kind no app has received yet, told to the next app that
	// connects.
	held map[string]string
}

// New is a Reporter on cfg.
func New(cfg Config) *Reporter {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Reporter{cfg: cfg, last: map[string]time.Time{}, held: map[string]string{}}
}

// Report says a fault of kind was found, with detail: the HTTP status, the protocol's error code
// and the provider's error text; never an address, a subject or a secret. The detail is cut to
// MaxDetail and stripped of control characters. A kind an app received within the hour is
// passed by. One no app received (none was connected, or only the command line) does not start
// the hour: it is held, the latest of its kind, until Connected.
func (r *Reporter) Report(kind, detail string) {
	if r == nil || kind == "" {
		return
	}
	now := r.cfg.Now()
	r.mu.Lock()
	if at, ok := r.last[kind]; ok && now.Sub(at) < Every && !now.Before(at) {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	detail = capped(clean(detail))
	if r.cfg.Log != nil {
		r.cfg.Log.Error("fault", "kind", kind, "detail", detail)
	}
	r.tell(kind, detail, now)
}

// Connected says an Outwright app connected and opted in to broadcasts: each fault held for want
// of one is told to it now, and the hour of each it receives begins.
func (r *Reporter) Connected() {
	if r == nil {
		return
	}
	r.mu.Lock()
	held := r.held
	r.held = map[string]string{}
	r.mu.Unlock()
	now := r.cfg.Now()
	for _, kind := range slices.Sorted(maps.Keys(held)) {
		r.tell(kind, held[kind], now)
	}
}

// tell gives a fault to Told and starts its kind's hour when an app received it, else holds it.
func (r *Reporter) tell(kind, detail string, now time.Time) {
	received := r.cfg.Told == nil || r.cfg.Told(kind, detail)
	r.mu.Lock()
	defer r.mu.Unlock()
	if received {
		r.last[kind] = now
		delete(r.held, kind)
		return
	}
	if _, ok := r.held[kind]; ok || len(r.held) < MaxHeld {
		r.held[kind] = detail
	}
}

// capped is s cut to MaxDetail bytes at a character boundary.
func capped(s string) string {
	if len(s) <= MaxDetail {
		return s
	}
	cut := MaxDetail
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// clean is s on one line: a control character is a space.
func clean(s string) string {
	return strings.Map(func(c rune) rune {
		if c < 0x20 || c == 0x7f {
			return ' '
		}
		return c
	}, s)
}
