// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/sieve"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/sieveserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

const (
	blockedA = "a@example.org"
	blockedB = "b@example.org"
)

// ownerScript is an owner's own active script: a require and a vacation rule.
const ownerScript = "require [\"fileinto\",\"vacation\"];\r\nvacation :days 1 \"Away\";\r\n"

// sieveOn is the harness's account with a fake ManageSieve on its IMAP host, and the Blocks of a
// coordinator that finds it there.
func sieveOn(t *testing.T, o sieveserver.Options) (*harness, *sieveserver.Server, *Blocks) {
	t.Helper()
	h := newHarness(t)
	h.imap.AddFolder("Junk", `\Junk`)
	h.synced()
	o.Users = map[string]string{imapserver.User: imapserver.Password}
	srv := sieveserver.Start(t, o)
	h.accounts.TLS.RootCAs = srv.RootCAs()
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) {
		cfg.SievePort = func(model.Account) uint16 { return srv.Port() }
	})
	return h, srv, c.Blocks()
}

// sieveCoordinator is sieveOn with its coordinator and what it told.
func sieveCoordinator(t *testing.T, o sieveserver.Options) (*harness, *sieveserver.Server, *Coordinator, *recorder) {
	t.Helper()
	h := newHarness(t)
	h.imap.AddFolder("Junk", `\Junk`)
	h.synced()
	o.Users = map[string]string{imapserver.User: imapserver.Password}
	srv := sieveserver.Start(t, o)
	h.accounts.TLS.RootCAs = srv.RootCAs()
	c, r := h.coordinator(func(cfg *CoordinatorConfig) {
		cfg.SievePort = func(model.Account) uint16 { return srv.Port() }
	})
	return h, srv, c, r
}

// closedPort is a loopback port nothing listens on.
func closedPort(t *testing.T) uint16 {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	port := uint16(l.Addr().(*net.TCPAddr).Port)
	must(t, l.Close())
	return port
}

// pathOf is the account's block path.
func pathOf(t *testing.T, st *store.Store, account model.AccountID) model.BlockPath {
	t.Helper()
	p, _, err := st.BlockPath(ctx(), string(account))
	must(t, err)
	return p
}

// blockedOf is the account's local list of addresses.
func blockedOf(t *testing.T, st *store.Store, account model.AccountID) []string {
	t.Helper()
	list, err := st.BlockedSenders(ctx(), string(account))
	must(t, err)
	out := []string{}
	for _, b := range list {
		out = append(out, b.Address)
	}
	return out
}

func block(t *testing.T, st *store.Store, account model.AccountID, address string, at time.Time) {
	t.Helper()
	must(t, st.BlockSender(ctx(), string(account), address, at))
}

func unblock(t *testing.T, st *store.Store, account model.AccountID, address string) {
	t.Helper()
	must(t, st.UnblockSender(ctx(), string(account), address))
}

// serverBlocked is the addresses in the user's active script's block, sorted.
func serverBlocked(srv *sieveserver.Server, user string) []string {
	content, _ := srv.Script(user, srv.Active(user))
	out := sieve.Blocked(content)
	slices.Sort(out)
	return out
}

// silentPort is a loopback port whose listener takes connections and never answers.
func silentPort(t *testing.T) uint16 {
	port, _ := silentListener(t)
	return port
}

// silentListener is silentPort, and a channel told of each connection it takes.
func silentListener(t *testing.T) (uint16, <-chan struct{}) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	accepted := make(chan struct{}, 16)
	var mu sync.Mutex
	var held []net.Conn
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
			select {
			case accepted <- struct{}{}:
			default:
			}
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			_ = c.Close()
		}
	})
	return uint16(l.Addr().(*net.TCPAddr).Port), accepted
}

// givenUp is what flush returns when its caller stops waiting once the silent server has taken the
// connection: the caller's deadline passed by hand.
func givenUp(t *testing.T, accepted <-chan struct{}, flush func(context.Context) error) error {
	t.Helper()
	waiting, giveUp := context.WithCancel(ctx())
	defer giveUp()
	done := make(chan error, 1)
	go func() { done <- flush(waiting) }()
	wait.Recv(t, "the silent server to take the connection", accepted)
	giveUp()
	return wait.Recv(t, "the flush to give up on the silent server", done)
}

// probeTimer holds each look for ManageSieve's deadline until the test fires it; a look never
// waits on the test to take it.
type probeTimer struct {
	mu    sync.Mutex
	asked []chan time.Time
}

// probeTimed has b's looks for ManageSieve wait on deadlines the test fires.
func probeTimed(b *Blocks) *probeTimer {
	p := &probeTimer{}
	b.probeAfter = func(time.Duration) <-chan time.Time {
		fire := make(chan time.Time, 1)
		p.mu.Lock()
		defer p.mu.Unlock()
		p.asked = append(p.asked, fire)
		return fire
	}
	return p
}

// next is the deadline of the oldest look not yet taken, once one has begun.
func (p *probeTimer) next(t *testing.T) chan time.Time {
	t.Helper()
	var fire chan time.Time
	wait.Until(t, "a look for ManageSieve", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		if len(p.asked) == 0 {
			return false
		}
		fire, p.asked = p.asked[0], p.asked[1:]
		return true
	})
	return fire
}

// timedOut is flush's error once the silent server has taken its look's connection and the look's
// deadline has passed.
func (p *probeTimer) timedOut(t *testing.T, accepted <-chan struct{}, flush func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- flush() }()
	fire := p.next(t)
	wait.Recv(t, "the silent server to take the connection", accepted)
	fire <- time.Time{}
	return wait.Recv(t, "the look to end at its deadline", done)
}

// junkInbox is a harness whose server has a Junk folder and one message in the Inbox from
// blockedA, synced; its row.
func junkInbox(t *testing.T) (*harness, *Blocks, model.MessageRow) {
	t.Helper()
	h := newHarness(t)
	h.imap.AddFolder("Junk", `\Junk`)
	h.imap.Deliver(msg{subject: "pills", from: "Spam <A@Example.org>", id: "m1@example.org"}.bytes(), "INBOX")
	h.synced()
	c, _ := h.coordinator()
	return h, c.Blocks(), h.rows(model.FolderInbox)[0]
}

// moves is the account's queued moves to Junk with a junk report.
func moves(t *testing.T, st *store.Store, account model.AccountID) []model.MessageID {
	t.Helper()
	pending, err := st.Pending(ctx(), account, 100)
	must(t, err)
	var out []model.MessageID
	for _, p := range pending {
		if p.Action.Kind == model.ActionMove && p.Action.ToKind == model.FolderJunk && p.Action.Report == model.ReportJunk {
			out = append(out, p.Action.Message)
		}
	}
	return out
}

// claimingEvents claims the new mail to announce the moment mail added to a folder is told, as the
// daemon's announcer and the app do, and keeps what it claimed and what was told added.
type claimingEvents struct {
	*recorder
	st      *store.Store
	t       *testing.T
	claimed []model.MessageRow
}

func (e *claimingEvents) Mail(account model.AccountID, folder model.FolderID, added, changed, removed, threads []model.MessageID, unread int) {
	e.recorder.Mail(account, folder, added, changed, removed, threads, unread)
	if len(added) == 0 {
		return
	}
	rows, err := e.st.ClaimNew(ctx(), account, store.MarkNotices, fixedNow)
	if err != nil {
		e.t.Error(err)
	}
	e.recorder.mu.Lock()
	e.claimed = append(e.claimed, rows...)
	e.recorder.mu.Unlock()
}
