// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package retry is how the protocol clients wait out a server that asks them to wait (an IMAP NO
// [UNAVAILABLE], [LIMIT] or [INUSE], an HTTP 429 or 503): one pause per name the client gives (an
// IMAP server; an HTTP server and credential), shared by every connection under it, the server's
// own Retry-After when it gives one (at most an hour), else a backoff of 1 s doubling by round to
// 30 s with jitter, started over by an answer that is not an ask to wait.
package retry

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"
)

const (
	// first is the backoff after a server's first ask to wait in a row without a Retry-After,
	// doubled for each ask after it up to longest.
	first   = time.Second
	longest = 30 * time.Second
	// shortest is the least a Retry-After is waited for.
	shortest = time.Second
	// farthest bounds any pause (a Retry-After far ahead): what a server asks for is followed up
	// to an hour, so one answer cannot hold an account back for longer.
	farthest = time.Hour
)

// Tries is how many times a client sends a command again that its server asked to wait: about a
// minute of backoff, past which the server's answer is the caller's (a limit that lasts, a folder
// another session holds, a server down for longer).
const Tries = 6

// server is one server's pause: until when, and how many rounds of asks to wait in a row. It is
// forgotten once over and answered, or an hour after it ended.
type server struct {
	until time.Time
	asks  int
}

// Note is one ask to wait, for the log: the server, the command it answered, its code and the
// wait. It carries no message text.
type Note struct {
	Protocol, Server, Command, Code string
	Pause                           time.Duration
}

// Waits is the pauses of the servers that asked to wait. The zero value is ready.
type Waits struct {
	// After, when set (by tests), starts a wait's timer in place of time.AfterFunc.
	After func(d time.Duration, f func()) (stop func() bool)
	// Jitter, when set (by tests), picks a number in [0, n) in place of rand.Int64N.
	Jitter func(n int64) int64
	// Now, when set (by tests), is the clock in place of time.Now.
	Now func() time.Time
	// Noted, when set, is told each ask to wait.
	Noted func(Note)

	mu sync.Mutex
	// notedSet counts the hooks SetNoted set, so an undo takes away only its own.
	notedSet uint64
	servers  map[string]*server
}

// Shared is the process's pauses, used by every client not given its own.
var Shared = &Waits{}

// Busy notes that server asked to wait, answering command with code (asked: its Retry-After, zero
// for none), and answers how long it is waited for.
func (w *Waits) Busy(protocol, name, command, code string, asked time.Duration) time.Duration {
	w.mu.Lock()
	if w.servers == nil {
		w.servers = map[string]*server{}
	}
	now := w.now()
	for n, s := range w.servers {
		// Over for an hour and not asked again: a credential since renewed, an account gone.
		if now.Sub(s.until) > farthest {
			delete(w.servers, n)
		}
	}
	s := w.servers[name]
	if s == nil {
		s = &server{}
		w.servers[name] = s
	}
	var wait time.Duration
	if asked > 0 {
		wait = min(max(asked, shortest), farthest)
	} else {
		if !now.Before(s.until) {
			// A new round: asks while the pause runs (requests refused at once) are one, each
			// waiting as the round's first did.
			s.asks++
		}
		wait = w.jittered(min(first<<min(max(s.asks-1, 0), 16), longest))
	}
	if until := now.Add(wait); until.After(s.until) {
		s.until = until
	}
	noted := w.Noted
	w.mu.Unlock()
	if noted != nil {
		noted(Note{Protocol: protocol, Server: name, Command: command, Code: code, Pause: wait})
	}
	return wait
}

// SetNoted has f told each ask to wait from now on (the log); safe while the clients run. undo
// takes f away again, while it is still the one set.
func (w *Waits) SetNoted(f func(Note)) (undo func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.Noted = f
	w.notedSet++
	set := w.notedSet
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.notedSet == set {
			w.Noted = nil
		}
	}
}

// Backoff is the wait after n asks in a row without a Retry-After: 1 s doubled for each up to
// 30 s, jittered, for a caller that counts its own asks (one whose other answers are good while
// parts of them ask to wait, as a Graph $batch's sub-requests).
func (w *Waits) Backoff(n int) time.Duration {
	return w.jittered(min(first<<min(max(n, 0), 16), longest))
}

// Left is how long server's pause still has to run; zero when it has none.
func (w *Waits) Left(name string) time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s := w.servers[name]; s != nil {
		return max(s.until.Sub(w.now()), 0)
	}
	return 0
}

// Answered notes an answer of server that was no ask to wait: its next pause starts over.
func (w *Waits) Answered(name string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s := w.servers[name]; s != nil {
		s.asks = 0
		if !w.now().Before(s.until) {
			// Over and answered: nothing of it is left to keep.
			delete(w.servers, name)
		}
	}
}

// Wait waits until server's pause is over; ctx's error when it ends first.
func (w *Waits) Wait(ctx context.Context, name string) error {
	for {
		w.mu.Lock()
		var left time.Duration
		if s := w.servers[name]; s != nil {
			left = s.until.Sub(w.now())
		}
		w.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if left <= 0 {
			return nil
		}
		over := make(chan struct{})
		stop := w.after(left, func() { close(over) })
		select {
		case <-over:
		case <-ctx.Done():
			stop()
			return ctx.Err()
		}
	}
}

// jittered is a random point between half of backoff and all of it.
func (w *Waits) jittered(backoff time.Duration) time.Duration {
	half := backoff / 2
	n := int64(backoff-half) + 1
	pick := rand.Int64N
	if w.Jitter != nil {
		pick = w.Jitter
	}
	return half + time.Duration(min(max(pick(n), 0), n-1))
}

func (w *Waits) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Waits) after(d time.Duration, f func()) (stop func() bool) {
	if w.After != nil {
		return w.After(d, f)
	}
	return time.AfterFunc(d, f).Stop
}
