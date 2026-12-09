// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"context"
	"errors"
	"sync"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/protocol"
)

// conn is one connection to the daemon: Done is closed once it has ended.
type conn interface {
	Daemon
	Done() <-chan struct{}
	Close() error
}

// errUnknownOutcome is a call whose connection broke after the daemon had it: it may have been
// done, so it is not run again.
var errUnknownOutcome = errors.New("the connection to Outwright broke while this ran, so whether it was done is not known; " +
	"check with a read tool before trying again")

// redialer is the daemon over a connection that is dialled again when it has ended, as when the
// daemon restarted: a call never fails for a connection that was already gone before it.
type redialer struct {
	dial func(context.Context) (conn, error)

	mu  sync.Mutex
	cur conn
	// reads are the commands of class read, safe to ask again when a connection broke under them.
	reads map[string]bool
	// fresh is a catalog read from a daemon dialled anew, for the server to take (catalogs);
	// stale is a connection ended whose daemon's catalog is not read yet.
	fresh *protocol.Catalog
	stale bool
}

func newRedialer(ctx context.Context, dial func(context.Context) (conn, error)) (*redialer, error) {
	r := &redialer{dial: dial, reads: map[string]bool{protocol.CommandCatalog: true}}
	if _, err := r.current(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

// current is the connection, dialled anew when the one held has ended. The daemon reached after
// one ended may be a newer build, so its catalog is read before the connection is used, and read
// again on a later call while it could not be (stale): until then nothing from it is trusted.
func (r *redialer) current(ctx context.Context) (conn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil {
		select {
		case <-r.cur.Done():
			_ = r.cur.Close()
			// Until the new daemon's catalog is read, nothing is taken for a read, so nothing
			// broken under it is asked again on the old build's word.
			r.cur, r.stale, r.reads = nil, true, readsOf(protocol.Catalog{})
		default:
			return r.cur, nil
		}
	}
	if r.cur == nil {
		c, err := r.dial(ctx)
		if err != nil {
			return nil, err
		}
		r.cur = c
	}
	if r.stale {
		cat, err := r.cur.Catalog(ctx)
		if err != nil {
			// The next call reads it again; meanwhile no command is asked again.
			return r.cur, nil
		}
		r.reads, r.fresh, r.stale = readsOf(cat), &cat, false
	}
	return r.cur, nil
}

// readsOf are the commands a catalog says are reads.
func readsOf(cat protocol.Catalog) map[string]bool {
	reads := map[string]bool{protocol.CommandCatalog: true}
	for _, cmd := range cat.Commands {
		if cmd.Class == protocol.ClassRead {
			reads[cmd.Name] = true
		}
	}
	return reads
}

// learn takes which commands are reads from a catalog, in place of what an earlier one said.
func (r *redialer) learn(cat protocol.Catalog) {
	r.mu.Lock()
	r.reads = readsOf(cat)
	r.mu.Unlock()
}

// redialled is the catalog of a daemon dialled anew since it was last asked, nil for none.
func (r *redialer) redialled() *protocol.Catalog {
	r.mu.Lock()
	defer r.mu.Unlock()
	cat := r.fresh
	r.fresh = nil
	return cat
}

// unsent is a call that never reached the daemon: its connection is closed, as the daemon behind
// it has gone though its end was not seen yet, so the next current dials anew. Sending it again
// there is safe whatever its class, and dialling anew checks the daemon's version.
func (r *redialer) unsent(c conn, err error) bool {
	if !errors.Is(err, client.ErrNotSent) {
		return false
	}
	_ = c.Close()
	return true
}

func (r *redialer) ended(c conn) bool {
	select {
	case <-c.Done():
		return true
	default:
		return false
	}
}

func (r *redialer) Catalog(ctx context.Context) (protocol.Catalog, error) {
	c, err := r.current(ctx)
	if err != nil {
		return protocol.Catalog{}, err
	}
	cat, err := c.Catalog(ctx)
	if err != nil && (r.unsent(c, err) || r.ended(c)) {
		// Asking again is safe: the catalog changes nothing.
		if c, err = r.current(ctx); err == nil {
			cat, err = c.Catalog(ctx)
		}
	}
	if err != nil {
		return protocol.Catalog{}, err
	}
	r.learn(cat)
	return cat, nil
}

func (r *redialer) Run(ctx context.Context, req protocol.CommandRequest, on func(protocol.Event)) (protocol.Event, error) {
	// A second try, over a new connection, for a call that never reached the daemon or a read
	// broken under it; the second is held to the same rules, and is the last.
	for tries := 0; ; tries++ {
		last := tries > 0
		c, err := r.current(ctx)
		if err != nil {
			return protocol.Event{}, err
		}
		ev, err := c.Run(ctx, req, on)
		if r.unsent(c, err) {
			if last {
				return ev, err
			}
			continue
		}
		if err == nil || !r.ended(c) {
			return ev, err
		}
		r.mu.Lock()
		again := r.reads[req.Command]
		r.mu.Unlock()
		if !again {
			return protocol.Event{}, errUnknownOutcome
		}
		if last {
			return ev, err
		}
	}
}

func (r *redialer) DaemonVersion() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur == nil {
		return ""
	}
	return r.cur.DaemonVersion()
}

// Close ends the connection held.
func (r *redialer) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur == nil {
		return nil
	}
	return r.cur.Close()
}

// Settings reads the settings over the connection, dialled anew when it has ended; asking again
// is safe, as reading changes nothing.
func (r *redialer) Settings(ctx context.Context, req protocol.SettingsRequest) (protocol.SettingsResponse, error) {
	if req.Operation != protocol.SettingsGet {
		return protocol.SettingsResponse{}, errNoSettings
	}
	for range 2 {
		c, err := r.current(ctx)
		if err != nil {
			return protocol.SettingsResponse{}, err
		}
		s, ok := c.(settingsReader)
		if !ok {
			return protocol.SettingsResponse{}, errNoSettings
		}
		resp, err := s.Settings(ctx, req)
		if err == nil || !r.unsent(c, err) && !r.ended(c) {
			return resp, err
		}
	}
	return protocol.SettingsResponse{}, errUnknownOutcome
}
