// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package app is the open engine as the phone links it, bound with gomobile: lifecycle and bytes
// only. The app starts an engine on its home, opens the owner's pipe and speaks the protocol over
// it; no feature crosses here as a function of its own.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"time"

	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
)

// Build is the build's values the app reads from its Info.plist and passes at start, every one
// optional (the open build sets none).
type Build struct {
	Plan              string `json:"plan"`
	Microsoft         string `json:"microsoft"`
	OpenPGP           string `json:"openpgp"`
	SMIME             string `json:"smime"`
	Plus              string `json:"plus"`
	MicrosoftClientID string `json:"microsoft_client_id"`
	MicrosoftRedirect string `json:"microsoft_redirect"`
	// OAuthClientDocument is the https URL of the build's OAuth Client ID Metadata Document, the
	// client id an own server without dynamic registration knows the app by; none in the open build.
	OAuthClientDocument string `json:"oauth_client_document"`
	Relay               string `json:"relay"`
	APNsEnvironment     string `json:"apns_environment"`
	AppGroup            string `json:"app_group"`
	// PlusFeatures is the comma list of the features Plus holds (OUTWRIGHT_PLUS_FEATURES): "none"
	// for none, and the full build's list when it lists none; unused in the open build.
	PlusFeatures string `json:"plus_features"`
	// Version is the app's version, which the engine answers with as its own.
	Version string `json:"version"`
}

// readBuild reads the build values; empty is none.
func readBuild(raw []byte) (Build, error) {
	var b Build
	if len(raw) == 0 {
		return b, nil
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return Build{}, errors.New("app: the build values do not read")
	}
	return b, nil
}

// Engine is a started engine.
type Engine struct {
	e      *compose.Engine
	cancel context.CancelFunc
	// root is the engine's own context, which Close ends.
	root context.Context
	// refreshes is RefreshAccount's context, which Interrupt ends.
	refreshes context.Context
	interrupt context.CancelFunc
}

// Composition makes the engine's options from the build and the platform's services.
type Composition func(b Build, p platform.Services) compose.Options

// composition is the build's: the open one (the standard provider, no other) unless the
// full build's binding set its own at init.
var composition Composition = func(_ Build, p platform.Services) compose.Options { return compose.Open(p) }

// SetComposition is how the full build's binding puts its composition in place, from its init; the
// app never calls it (gomobile does not bind it).
func SetComposition(c Composition) { composition = c }

// Running is the error text Start and Open answer when another engine holds the home (the app's,
// for the notification extension): told apart from a failure by its text across gomobile.
const Running = "running"

// WrongPlan is the error text Start and Open answer when the build names a plan (the full build's
// "full") the engine was not composed for: a full app linked to the open engine.
const WrongPlan = "wrong plan"

// Start opens the engine on home and starts it syncing.
func Start(home string, build []byte, s *Services) (*Engine, error) {
	return start(home, build, s, true)
}

// Open opens the engine on home in the one-shot mode: commands served, nothing synced until
// RefreshAccount. Close lets every lock go.
func Open(home string, build []byte, s *Services) (*Engine, error) {
	return start(home, build, s, false)
}

func start(home string, build []byte, s *Services, syncing bool) (*Engine, error) {
	b, err := readBuild(build)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	open := compose.OpenOnce
	if syncing {
		open = compose.Start
	}
	// The build's relay, whichever the composition: push is offered with it.
	o := composition(b, s.platform()).WithRelay(b.Relay, b.APNsEnvironment).OnPhone()
	o.Version = b.Version
	o.ClientDocument = b.OAuthClientDocument
	if b.Plan != "" && b.Plan != o.Plan {
		// The app was linked to another build's engine: never run as the wrong build.
		cancel()
		return nil, errors.New(WrongPlan)
	}
	e, err := open(ctx, o, home)
	if err != nil {
		cancel()
		if errors.Is(err, compose.ErrRunning) {
			return nil, errors.New(Running)
		}
		return nil, err
	}
	refreshes, interrupt := context.WithCancel(ctx)
	return &Engine{e: e, root: ctx, cancel: cancel, refreshes: refreshes, interrupt: interrupt}, nil
}

// Pipe opens the owner's own connection to the engine.
func (e *Engine) Pipe() (*Pipe, error) {
	if !e.started() {
		return nil, errNoEngine
	}
	ctx, cancel := context.WithCancel(e.root)
	return &Pipe{c: e.e.OwnerPipe(ctx), cancel: cancel}, nil
}

// errNoEngine is a call on an engine the app holds no started one in.
var errNoEngine = errors.New("app: no engine")

// started is whether e holds a started engine.
func (e *Engine) started() bool { return e != nil && e.e != nil }

// Suspend readies the engine for iOS to suspend the app, giving what runs graceMillis to end.
func (e *Engine) Suspend(graceMillis int64) error {
	if !e.started() {
		return errNoEngine
	}
	ctx, cancel := context.WithTimeout(context.Background(), graceOf(graceMillis))
	defer cancel()
	return e.e.Suspend(ctx)
}

// longestGrace is the most Suspend counts of its grace: more would overflow time.Duration.
const longestGrace = time.Hour

// graceOf is Suspend's grace as a duration, between none and longestGrace.
func graceOf(millis int64) time.Duration {
	return time.Duration(min(max(millis, 0), int64(longestGrace/time.Millisecond))) * time.Millisecond
}

// Resume undoes Suspend. A home another engine took meanwhile (the extension's) is Running: the
// engine stays suspended, and a later Resume tries again.
func (e *Engine) Resume() error {
	if !e.started() {
		return errNoEngine
	}
	err := e.e.Resume(e.root)
	if errors.Is(err, compose.ErrRunning) {
		return errors.New(Running)
	}
	return err
}

// RefreshAccount brings one account in step until deadline (Unix milliseconds) and answers what
// came, as JSON: {"NewMail", "Failed", "Code", "Incomplete"}.
func (e *Engine) RefreshAccount(account string, deadlineMillis int64) ([]byte, error) {
	if !e.started() {
		return nil, errNoEngine
	}
	r, err := e.e.RefreshAccount(e.refreshes, model.AccountID(account), time.UnixMilli(deadlineMillis))
	if err != nil {
		return nil, err
	}
	return json.Marshal(r)
}

// Interrupt ends the refresh under way at once, and any after it, as iOS ending the app's
// background work needs; Close follows it.
func (e *Engine) Interrupt() {
	if !e.started() {
		return
	}
	e.interrupt()
}

// Close stops the engine and lets its locks go.
func (e *Engine) Close() {
	if !e.started() {
		return
	}
	e.e.Close()
	e.cancel()
	e.interrupt()
}

// Pipe is the owner's connection: the protocol's bytes, newline-delimited JSON-RPC.
type Pipe struct {
	c      net.Conn
	cancel context.CancelFunc
}

// EOF is the error text a read answers once the engine has ended the connection.
const EOF = "eof"

// maxRead is the most one Read answers, whatever the app asks for.
const maxRead = 1 << 20

// errNoPipe is a call on a pipe never opened.
var errNoPipe = errors.New("app: no pipe")

// Read answers the next bytes the engine sent, at most max (64 KiB when max is not above 0, and
// never over 1 MiB); it waits for some.
func (p *Pipe) Read(max int) ([]byte, error) {
	if p == nil || p.c == nil {
		return nil, errNoPipe
	}
	if max <= 0 {
		max = 1 << 16
	}
	buf := make([]byte, min(max, maxRead))
	n, err := p.c.Read(buf)
	if n > 0 {
		return buf[:n], nil
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) {
		return nil, errors.New(EOF)
	}
	return nil, err
}

// Write sends bytes to the engine.
func (p *Pipe) Write(b []byte) error {
	if p == nil || p.c == nil {
		return errNoPipe
	}
	_, err := p.c.Write(b)
	return err
}

// Close ends the connection.
func (p *Pipe) Close() {
	if p == nil || p.c == nil {
		return
	}
	_ = p.c.Close()
	p.cancel()
}
