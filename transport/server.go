// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/protocol"
)

// Config is what a composition gives the daemon's server.
type Config struct {
	// Home is where the daemon keeps its socket, lock, log and store.
	Home string
	// Version is the build's version, sent at the handshake; Plan the installation's plan.
	Version, Plan string
	Registry      *commands.Registry
	Platform      platform.Services
	// Rules is the gate's standing rules; nil asks the owner about every send and delete.
	Rules Rules
	// Grants is the owner's timed leave for agents beside the rules (in memory only); nil is a
	// Grants of the server's own.
	Grants *commands.Grants
	// Settings is the daemon's settings, read and changed by the settings control beside the
	// gate's rules; nil has only the rules.
	Settings Settings
	// AskTimeout is how long a question waits for the owner; zero is AskTimeout.
	AskTimeout time.Duration
	// AliveEvery is how often a running command's session hears that the engine is at work on it
	// (protocol.TypeAlive); zero is protocol.AliveEvery.
	AliveEvery time.Duration
	// Lock is the home's lock when the composition took it first (to open the store only as the
	// one daemon); Listen then takes no lock of its own and lets this one go when it ends.
	Lock *HomeLock
	// Log takes the daemon's own lines: ids, codes, counts and durations, never mail content.
	Log *slog.Logger
	// Active, when set, is told each command as it starts, a read as well as a change: the owner
	// is using the engine now (the store's upkeep waits while they do).
	Active func()
	// BeforeAccept, when set, runs once the socket is bound and before any connection on it is
	// served (the daemon re-entering its queue); a client that connects meanwhile waits. An error
	// stops the daemon with it.
	BeforeAccept func(ctx context.Context) error
	// AppListening, when set, is called each time an Outwright app (as BroadcastToApps means one)
	// opts in to broadcasts, once it receives them (the faults held for want of one are told).
	AppListening func()
}

// ErrRunning is answered by Serve when another daemon already serves this home.
var ErrRunning = errors.New("transport: a daemon is already running for this home")

// SocketPath is the daemon's socket in home.
func SocketPath(home string) string { return protocol.SocketPath(home) }

// LockPath is the file whose lock decides the one daemon per home.
func LockPath(home string) string { return protocol.LockPath(home) }

// DefaultHome is where the daemon keeps its data; see protocol.DefaultHome.
func DefaultHome() (string, error) { return protocol.DefaultHome() }

// HomeLock is the lock that makes a process the one daemon of its home.
type HomeLock struct {
	mu      sync.Mutex
	path    string
	release func()
}

// LockHome takes the home's lock, or answers ErrRunning when another daemon holds it. The lock
// dies with the process, so a crashed daemon never keeps it.
func LockHome(home string) (*HomeLock, error) {
	path := LockPath(home)
	release, err := lockHome(path)
	if err != nil {
		return nil, err
	}
	return &HomeLock{path: path, release: release}, nil
}

// Release lets the lock go (its file closed, as a suspension needs); a second call does nothing.
func (l *HomeLock) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.release != nil {
		l.release()
		l.release = nil
	}
}

// Retake takes the lock again after Release, or answers ErrRunning when another daemon took it
// meanwhile; held, it does nothing.
func (l *HomeLock) Retake() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.release != nil {
		return nil
	}
	release, err := lockHome(l.path)
	if err != nil {
		return err
	}
	l.release = release
	return nil
}

// Server is the daemon's protocol server: every connection, the catalog and the jobs.
type Server struct {
	cfg Config
	log *slog.Logger

	jobs       *table
	feed       *logFeed
	askTimeout time.Duration

	mu    sync.Mutex
	conns map[*conn]struct{}
	// accepting is set once the socket's connections are accepted (after BeforeAccept returned).
	accepting atomic.Bool

	// stickyMu orders a sticky broadcast against a subscription, so a new listener gets each
	// key's last event exactly once and never an older one after a newer.
	stickyMu sync.Mutex
	sticky   map[string]protocol.Event

	// held is closed by Release; while it is set, commands wait (Hold).
	holdMu sync.Mutex
	held   chan struct{}
	// flights are the commands admitted and not yet answered or jobs (admit), under holdMu.
	flights map[*flight]struct{}
	// releaseWaiters is how many commands (admit) and jobs going on (waitReleased) wait for a
	// held server's release, under holdMu.
	releaseWaiters int

	// aliveTicks makes the ticker a running command's alive events go by (keepAlive), and its
	// stop; nil is a time.Ticker every d. A test sets it to fire the ticks by hand.
	aliveTicks func(d time.Duration) (<-chan time.Time, func())
	// writeTimeout is how long one write to a client may take before it is dropped; zero is
	// the outbox's writeTimeout. A test sets it past its own limit, so only maxQueued drops.
	writeTimeout time.Duration
	// maxQueued is how much a connection may fall behind before it is dropped; zero is the
	// outbox's maxQueued.
	maxQueued int
	// maxLine is the longest event a line carries before its command fails; zero is
	// protocol.MaxLine.
	maxLine int
	// graceOver, when set (by tests), ends the time a stopping daemon gives its clients to go, in
	// place of stopGrace: the test ends it by hand, once it has its answers.
	graceOver chan struct{}
	// pause is how a stop and a wait for running jobs rest before they look again; nil rests 10 ms.
	// A test gives it a yield, so nothing waits on a short duration.
	pause func()
	// askTimer makes the timer a question waits on before it is declined, and its stop; nil is a
	// time.Timer of d. A test sets it to fire by hand.
	askTimer func(d time.Duration) (<-chan time.Time, func())

	// stopping is set by daemon.stop when_done; stop is closed when the daemon is to stop.
	stopping atomic.Bool
	stopOnce sync.Once
	stop     chan struct{}
}

// AskTimeout is how long a question waits for the owner before it is declined.
const AskTimeout = 2 * time.Minute

// New makes a server from a composition's config.
func New(cfg Config) (*Server, error) {
	if cfg.Grants == nil {
		cfg.Grants = commands.NewGrants(nil)
	}
	if cfg.Registry == nil {
		return nil, errors.New("transport: no registry")
	}
	base := cfg.Log
	if base == nil {
		base = slog.New(slog.DiscardHandler)
	}
	s := &Server{cfg: cfg, jobs: newTable(), askTimeout: cmp.Or(cfg.AskTimeout, AskTimeout), conns: map[*conn]struct{}{},
		sticky: map[string]protocol.Event{}, stop: make(chan struct{})}
	s.feed = &logFeed{s: s}
	s.log = slog.New(&feedHandler{next: base.Handler(), feed: s.feed})
	return s, nil
}

// Serve listens on cfg.Home's socket until ctx ends.
func Serve(ctx context.Context, cfg Config) error {
	s, err := New(cfg)
	if err != nil {
		return err
	}
	return s.Listen(ctx)
}

// Pipe serves one in-process connection on a fresh server, with real marshaling, and answers
// the client's end.
func Pipe(ctx context.Context, cfg Config) (net.Conn, error) {
	s, err := New(cfg)
	if err != nil {
		return nil, err
	}
	return s.Pipe(ctx), nil
}

// Pipe serves one in-process connection on this server and answers the client's end.
func (s *Server) Pipe(ctx context.Context) net.Conn {
	client, server := net.Pipe()
	go s.serveConn(ctx, server, false)
	return client
}

// OwnerPipe serves the owner's own in-process connection: the app that links the engine. Nothing
// on it is gated; what the gate must ask for its own reasons is answered as owner_choice.
func (s *Server) OwnerPipe(ctx context.Context) net.Conn {
	client, server := net.Pipe()
	go s.serveConn(ctx, server, true)
	return client
}

// Listen takes the home's lock, replaces a socket a dead daemon left, and serves the socket
// until ctx ends. Another live daemon's lock is ErrRunning, and its socket is left alone.
func (s *Server) Listen(ctx context.Context) error {
	home := s.cfg.Home
	if err := os.MkdirAll(home, 0o700); err != nil {
		return fmt.Errorf("transport: home: %w", err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		return fmt.Errorf("transport: home: %w", err)
	}
	lock := s.cfg.Lock
	if lock == nil {
		l, err := LockHome(home)
		if err != nil {
			return err
		}
		lock = l
	}
	defer lock.Release()
	sock := SocketPath(home)
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("transport: stale socket: %w", err)
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		return fmt.Errorf("transport: listen: %w", err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = l.Close()
		return fmt.Errorf("transport: socket: %w", err)
	}
	s.log.Info("listening", "version", s.cfg.Version, "plan", s.cfg.Plan)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-ctx.Done():
		case <-s.stop:
			// The answer to the stop, and to a command in flight, reaches its client first.
			_ = l.Close()
			s.awaitConns(ctx, stopGrace)
			cancel()
		}
		_ = l.Close()
	}()
	if s.cfg.BeforeAccept != nil {
		if err := s.cfg.BeforeAccept(ctx); err != nil {
			return fmt.Errorf("transport: before accepting: %w", err)
		}
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	s.accepting.Store(true)
	for {
		nc, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil || s.stopped() {
				return nil
			}
			return fmt.Errorf("transport: accept: %w", err)
		}
		wg.Go(func() { s.serveConn(ctx, nc, false) })
	}
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) addConn(c *conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conns[c] = struct{}{}
}

// removeConn forgets a connection that went, cancels the interactive jobs it started, and tells
// the commands it went.
func (s *Server) removeConn(c *conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
	for _, j := range s.jobs.ownedBy(c) {
		s.cancelJob(j)
	}
	s.cfg.Registry.ConnEnded(c.id)
}

// subscribe makes a connection one that receives broadcasts, starting with the log's tail and
// then each sticky broadcast's last event.
func (s *Server) subscribe(c *conn) {
	s.stickyMu.Lock()
	defer s.stickyMu.Unlock()
	c.listening.Store(true)
	s.sendTail(c)
	for _, key := range slices.Sorted(maps.Keys(s.sticky)) {
		c.emit(c.life, c.broadcastSession, s.sticky[key])
	}
}
