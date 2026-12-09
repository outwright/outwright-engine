// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/protocol"
)

// fakeConn is one connection to a fake daemon: it ends (Done) when the daemon goes, and a call
// over an ended one fails as a broken pipe does.
type fakeConn struct {
	*fakeDaemon
	done   chan struct{}
	once   sync.Once
	closed bool
	// breakOn ends the connection while a call of this command runs, after the daemon saw it.
	breakOn string
	// gone is a daemon gone before its connection's end was seen: a call fails before it is sent.
	gone bool
}

var errGone = fmt.Errorf("%w: write unix ->daemon.sock: write: broken pipe", client.ErrNotSent)

func (c *fakeConn) Catalog(ctx context.Context) (protocol.Catalog, error) {
	if c.gone {
		return protocol.Catalog{}, errGone
	}
	return c.fakeDaemon.Catalog(ctx)
}

func (c *fakeConn) Settings(ctx context.Context, req protocol.SettingsRequest) (protocol.SettingsResponse, error) {
	if c.gone {
		return protocol.SettingsResponse{}, errGone
	}
	return c.fakeDaemon.Settings(ctx, req)
}

func newFakeConn(d *fakeDaemon) *fakeConn { return &fakeConn{fakeDaemon: d, done: make(chan struct{})} }

func (c *fakeConn) Done() <-chan struct{} { return c.done }

func (c *fakeConn) end() { c.once.Do(func() { close(c.done) }) }

func (c *fakeConn) Close() error { c.closed = true; c.end(); return nil }

func (c *fakeConn) Run(ctx context.Context, req protocol.CommandRequest, on func(protocol.Event)) (protocol.Event, error) {
	select {
	case <-c.done:
		return protocol.Event{}, errors.New("write unix ->daemon.sock: write: broken pipe")
	default:
	}
	if c.gone {
		return protocol.Event{}, errGone
	}
	if req.Command == c.breakOn {
		_, _ = c.fakeDaemon.Run(ctx, req, on)
		c.end()
		return protocol.Event{}, errors.New("peer disconnected before response")
	}
	return c.fakeDaemon.Run(ctx, req, on)
}

// dialer hands out connections to one fake daemon, counting the dials.
type dialer struct {
	d     *fakeDaemon
	mu    sync.Mutex
	conns []*fakeConn
	fail  error
	// breakOn is set on every connection it makes.
	breakOn string
}

func (x *dialer) dial(context.Context) (conn, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.fail != nil {
		return nil, x.fail
	}
	c := newFakeConn(x.d)
	c.breakOn = x.breakOn
	x.conns = append(x.conns, c)
	return c, nil
}

func (x *dialer) count() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return len(x.conns)
}

func found() *fakeDaemon {
	return &fakeDaemon{answer: func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Answer: "Found.", Payload: json.RawMessage(`{"messages":[]}`)}
	}}
}

// The daemon restarted between two calls: the next call goes over a new connection and is
// answered, and the old connection is closed.
func TestARestartedDaemonIsDialledAgain(t *testing.T) {
	x := &dialer{d: found()}
	r, err := newRedialer(context.Background(), x.dial)
	if err != nil {
		t.Fatal(err)
	}
	cs := connect(t, r)
	if res := call(t, cs, "mail_search", map[string]any{"query": "x"}); res.IsError {
		t.Fatalf("first call: %s", text(res))
	}
	x.conns[0].end()
	res := call(t, cs, "mail_search", map[string]any{"query": "x"})
	if res.IsError {
		t.Fatalf("after the restart: %s", text(res))
	}
	if x.count() != 2 || !x.conns[0].closed {
		t.Errorf("dials %d, old closed %v", x.count(), x.conns[0].closed)
	}
}

// The connection broke while a send ran, after the daemon had it: it may have been sent, so it
// is not run again, and the agent is told to check before trying again. The next call dials anew.
func TestABrokenCallAfterItWasSentIsNotRunAgain(t *testing.T) {
	d := found()
	x := &dialer{d: d, breakOn: "mail.write"}
	r, err := newRedialer(context.Background(), x.dial)
	if err != nil {
		t.Fatal(err)
	}
	cs := connect(t, r)
	res := call(t, cs, "mail_write", map[string]any{"to": "anna@example.org", "send": true})
	if !res.IsError || !strings.Contains(text(res), "not known") {
		t.Errorf("answer %s", text(res))
	}
	writes := 0
	for _, s := range d.sent {
		if s.Command == "mail.write" {
			writes++
		}
	}
	if writes != 1 {
		t.Errorf("mail.write ran %d times", writes)
	}
	x.mu.Lock()
	x.breakOn = ""
	x.mu.Unlock()
	if res := call(t, cs, "mail_search", map[string]any{"query": "x"}); res.IsError {
		t.Errorf("next call: %s", text(res))
	}
}

// A read that broke mid-way is safe to ask again, and is, on a new connection.
func TestABrokenReadIsAskedAgain(t *testing.T) {
	x := &dialer{d: found(), breakOn: "mail.search"}
	r, err := newRedialer(context.Background(), x.dial)
	if err != nil {
		t.Fatal(err)
	}
	cs := connect(t, r)
	x.mu.Lock()
	x.breakOn = ""
	x.mu.Unlock()
	if res := call(t, cs, "mail_search", map[string]any{"query": "x"}); res.IsError {
		t.Errorf("answer %s", text(res))
	}
	if x.count() != 2 {
		t.Errorf("dials %d", x.count())
	}
}

// The daemon is gone and does not come back: the call says so, with one dial for it, not a loop.
func TestADaemonThatStaysDownSaysSo(t *testing.T) {
	x := &dialer{d: found()}
	r, err := newRedialer(context.Background(), x.dial)
	if err != nil {
		t.Fatal(err)
	}
	cs := connect(t, r)
	x.conns[0].end()
	x.mu.Lock()
	x.fail = errors.New("no daemon")
	x.mu.Unlock()
	res := call(t, cs, "mail_search", map[string]any{"query": "x"})
	if !res.IsError || !strings.Contains(text(res), "no daemon") {
		t.Errorf("answer %s", text(res))
	}
}

// A restarted daemon may be a newer one: its catalog is read again, so a command whose class
// changed is not asked again as a read.
func TestARestartedDaemonsCatalogIsReadAgain(t *testing.T) {
	d := found()
	x := &dialer{d: d}
	r, err := newRedialer(context.Background(), x.dial)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Catalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	newer := testCatalog
	newer.Commands = slices.Clone(newer.Commands)
	for i := range newer.Commands {
		if newer.Commands[i].Name == "mail.search" {
			newer.Commands[i].Class = protocol.ClassChange
		}
	}
	d.mu.Lock()
	d.catalog = &newer
	d.mu.Unlock()
	x.conns[0].end()
	x.mu.Lock()
	x.breakOn = "mail.search"
	x.mu.Unlock()
	// The first call after the restart dials anew and reads the catalog; the search breaks on it.
	if _, err := r.Run(context.Background(), protocol.CommandRequest{Command: "mail.search"}, nil); !errors.Is(err, errUnknownOutcome) {
		t.Errorf("a change asked again after a restart: %v", err)
	}
}

// The server answers by the catalog of the daemon it reaches: after a restart into a build whose
// command trusts another field, the answer follows that build's.
func TestTheServerAnswersByARestartedDaemonsCatalog(t *testing.T) {
	d := &fakeDaemon{answer: func(protocol.CommandRequest) protocol.Event {
		return protocol.Event{Type: protocol.TypeResult, JobID: "j1", Payload: json.RawMessage(`{"messages":[{"id":"m1","subject":"Hi"}]}`)}
	}}
	x := &dialer{d: d}
	r, err := newRedialer(context.Background(), x.dial)
	if err != nil {
		t.Fatal(err)
	}
	cs := connect(t, r)
	newer := testCatalog
	newer.Commands = slices.Clone(newer.Commands)
	for i := range newer.Commands {
		if newer.Commands[i].Name == "mail.search" {
			newer.Commands[i].Trusted = []string{"id", "subject"}
		}
	}
	d.mu.Lock()
	d.catalog = &newer
	d.mu.Unlock()
	x.conns[0].end()
	res := call(t, cs, "mail_search", map[string]any{"query": "x"})
	if !strings.Contains(text(res), `"subject": "Hi"`) {
		t.Errorf("answer %s", text(res))
	}
}

// The first dial after a restart may fail (the daemon not up yet): the catalog of the daemon
// reached on a later call is still read.
func TestARestartedDaemonsCatalogIsReadAfterAFailedDial(t *testing.T) {
	d := found()
	x := &dialer{d: d}
	r, err := newRedialer(context.Background(), x.dial)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Catalog(context.Background()); err != nil {
		t.Fatal(err)
	}
	newer := testCatalog
	newer.Commands = slices.Clone(newer.Commands)
	for i := range newer.Commands {
		if newer.Commands[i].Name == "mail.search" {
			newer.Commands[i].Class = protocol.ClassChange
		}
	}
	d.mu.Lock()
	d.catalog = &newer
	d.mu.Unlock()
	x.conns[0].end()
	x.mu.Lock()
	x.fail = errors.New("not up yet")
	x.mu.Unlock()
	if _, err := r.Run(context.Background(), protocol.CommandRequest{Command: "mail.search"}, nil); err == nil {
		t.Fatal("a call reached a daemon that is down")
	}
	x.mu.Lock()
	x.fail, x.breakOn = nil, "mail.search"
	x.mu.Unlock()
	if _, err := r.Run(context.Background(), protocol.CommandRequest{Command: "mail.search"}, nil); !errors.Is(err, errUnknownOutcome) {
		t.Errorf("a change asked again: the new catalog was not read (%v)", err)
	}
	if r.redialled() == nil {
		t.Error("the server is not given the new catalog")
	}
}

// The daemon went before its connection's end was seen: a call that never reached it, even a
// send, goes over a new connection, once (#158).
func TestACallThatNeverReachedTheDaemonIsSentOverANewConnection(t *testing.T) {
	d := found()
	x := &dialer{d: d}
	r, err := newRedialer(context.Background(), x.dial)
	if err != nil {
		t.Fatal(err)
	}
	cs := connect(t, r)
	x.conns[0].gone = true
	if res := call(t, cs, "mail_write", map[string]any{"to": "anna@example.org", "send": true}); res.IsError {
		t.Fatalf("answer %s", text(res))
	}
	writes := 0
	for _, s := range d.sent {
		if s.Command == "mail.write" {
			writes++
		}
	}
	if writes != 1 || x.count() != 2 || !x.conns[0].closed {
		t.Errorf("mail.write ran %d times, dials %d, old closed %v", writes, x.count(), x.conns[0].closed)
	}
	x.conns[1].gone = true
	if _, err := r.Catalog(context.Background()); err != nil || x.count() != 3 {
		t.Errorf("catalog: %v, dials %d", err, x.count())
	}
	x.conns[2].gone = true
	if _, err := r.Settings(context.Background(), protocol.SettingsRequest{Operation: protocol.SettingsGet}); err != nil || x.count() != 4 {
		t.Errorf("settings: %v, dials %d", err, x.count())
	}
}

// The daemon dialled anew is one this server cannot use: the call fails with the mismatch, not
// with the broken pipe of the daemon gone (#158).
func TestADaemonOfAnotherVersionIsNamed(t *testing.T) {
	x := &dialer{d: found()}
	r, err := newRedialer(context.Background(), x.dial)
	if err != nil {
		t.Fatal(err)
	}
	x.conns[0].gone = true
	x.mu.Lock()
	x.fail = fmt.Errorf("%w: client 0.3.0, daemon 0.2.3", client.ErrMismatch)
	x.mu.Unlock()
	if _, err := r.Run(context.Background(), protocol.CommandRequest{Command: "mail.search"}, nil); !errors.Is(err, client.ErrMismatch) {
		t.Errorf("run: %v", err)
	}
}

// A send that never reached a gone daemon, sent over the new connection and broken there after
// that daemon had it, is not known to be done or not, and is not sent a third time (#158).
func TestASendSentAgainAndBrokenAfterItWasSentIsNotKnown(t *testing.T) {
	d := found()
	x := &dialer{d: d}
	r, err := newRedialer(context.Background(), x.dial)
	if err != nil {
		t.Fatal(err)
	}
	x.conns[0].gone = true
	x.mu.Lock()
	x.breakOn = "mail.write"
	x.mu.Unlock()
	if _, err := r.Run(context.Background(), protocol.CommandRequest{Command: "mail.write"}, nil); !errors.Is(err, errUnknownOutcome) {
		t.Errorf("run: %v", err)
	}
	if len(d.sentTo("mail.write")) != 1 {
		t.Errorf("mail.write ran %d times", len(d.sentTo("mail.write")))
	}
}
