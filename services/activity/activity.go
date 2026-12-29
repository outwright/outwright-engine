// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package activity keeps what the engine is doing for each account, unasked: the pieces of work
// running or waiting now, how far each has got and what it waits for. Every client is told it (the
// `activity` broadcast, protocol.md), and each piece's end is logged with its figures, so what the
// engine does in the background is never hidden from the owner, and a slowness is read from what
// it measured.
package activity

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// Kind is what a piece of work is.
type Kind string

// The kinds of work, as protocol.md names them.
const (
	KindSync       Kind = "sync"
	KindFetchAhead Kind = "fetch_ahead"
	KindSearch     Kind = "search"
	KindQueue      Kind = "queue"
	KindWatch      Kind = "watch"
)

// Wait is what a piece of work waits on while it cannot go on.
type Wait string

// What work waits on, as protocol.md names it.
const (
	WaitServer     Wait = "server"
	WaitConnection Wait = "connection"
	WaitBackoff    Wait = "backoff"
	WaitNetwork    Wait = "network"
	WaitSetting    Wait = "setting"
	WaitSignIn     Wait = "sign_in"
	// WaitOwner is mail only the owner can set going again: its organization blocks it, or its
	// server cannot be reached safely or does not exist. Nothing is asked of it until the owner
	// acts.
	WaitOwner Wait = "owner"
)

// Area is the part of an account a piece of work is in when it is in no one folder.
type Area string

// The areas, as protocol.md names them.
const (
	AreaFolders  Area = "folders"
	AreaCalendar Area = "calendar"
	AreaContacts Area = "contacts"
	AreaProtocol Area = "protocol"
)

// Work is one piece of work as a client is told it.
type Work struct {
	Kind      Kind
	Folder    model.FolderID
	Area      Area
	Done      int
	Total     int
	PerMinute int
	Waiting   Wait
	// Opened is the sync the owner's opening of the folder started, which a client shows on its list.
	Opened bool
}

// End is a piece of work that ended, for the log.
type End struct {
	Account model.AccountID
	Kind    Kind
	Folder  model.FolderID
	Area    Area
	Count   int
	Bytes   int64
	Took    time.Duration
	Reason  string
	// Cause is what lies under a failure, for its log line ("" for none): SQLite's code, say.
	Cause string
}

const (
	// tellEvery is how often progress is told at most, per account; a start, an end and a wait are
	// told at once.
	tellEvery = time.Second
	// rateWindow is what PerMinute is measured over.
	rateWindow = time.Minute
	// maxPieces bounds the pieces one account holds, so a fault that never ends one cannot grow it
	// without end.
	maxPieces = 64
)

// Board holds every account's work.
type Board struct {
	now  func() time.Time
	tell func(model.AccountID, []Work)
	log  func(End)

	// telling is held from reading an account's work to telling it, so tells reach tell in the
	// order the work changed: the last told is always the newest.
	telling sync.Mutex
	// tellsWaiting is how many tells wait for telling now, for the tests to see.
	tellsWaiting atomic.Int32
	mu           sync.Mutex
	accounts     map[model.AccountID]*account
}

type account struct {
	pieces []*Piece
	told   time.Time
}

// New is a board that tells each account's work with tell and logs each end with log.
func New(now func() time.Time, tell func(model.AccountID, []Work), log func(End)) *Board {
	return &Board{now: now, tell: tell, log: log, accounts: map[model.AccountID]*account{}}
}

type sample struct {
	at   time.Time
	done int
}

// Piece is one piece of work on the board, started by Start and ended by End.
type Piece struct {
	b       *Board
	account model.AccountID
	kind    Kind
	folder  model.FolderID
	area    Area
	opened  bool
	started time.Time

	done, total int
	waiting     Wait
	samples     []sample
	ended       bool
}

// Start puts a piece of work on the board for the account and tells it.
func (b *Board) Start(a model.AccountID, k Kind, f model.FolderID) *Piece {
	return b.start(&Piece{b: b, account: a, kind: k, folder: f, started: b.now()})
}

// StartOpened puts the sync that the owner's opening of folder f started on the board and tells it.
func (b *Board) StartOpened(a model.AccountID, f model.FolderID) *Piece {
	return b.start(&Piece{b: b, account: a, kind: KindSync, folder: f, opened: true, started: b.now()})
}

// StartIn puts a piece of work in a part of the account (not one folder) on the board and tells it.
func (b *Board) StartIn(a model.AccountID, k Kind, area Area) *Piece {
	return b.start(&Piece{b: b, account: a, kind: k, area: area, started: b.now()})
}

func (b *Board) start(p *Piece) *Piece {
	a := p.account
	b.mu.Lock()
	acc := b.accounts[a]
	if acc == nil {
		acc = &account{}
		b.accounts[a] = acc
	}
	if len(acc.pieces) >= maxPieces {
		acc.pieces = acc.pieces[1:]
	}
	acc.pieces = append(acc.pieces, p)
	b.mu.Unlock()
	b.changed(a, true)
	return p
}

// Progress is how far the piece has got: done of total (total 0 when not known).
func (p *Piece) Progress(done, total int) {
	b := p.b
	now := b.now()
	b.mu.Lock()
	if p.ended {
		b.mu.Unlock()
		return
	}
	p.done, p.total = done, total
	p.samples = append(p.samples, sample{at: now, done: done})
	// Keep one sample at or before the window's start, and those after it.
	for len(p.samples) > 1 && !p.samples[1].at.After(now.Add(-rateWindow)) {
		p.samples = p.samples[1:]
	}
	b.mu.Unlock()
	b.changed(p.account, false)
}

// Wait says the piece cannot go on, and on what.
func (p *Piece) Wait(w Wait) {
	p.b.mu.Lock()
	changed := !p.ended && p.waiting != w
	p.waiting = w
	p.b.mu.Unlock()
	if changed {
		p.b.changed(p.account, true)
	}
}

// Resume says the piece goes on again.
func (p *Piece) Resume() { p.Wait("") }

// End takes the piece off the board, tells it, and logs it with what it did.
func (p *Piece) End(reason string, count int, bytes int64) { p.EndBecause(reason, "", count, bytes) }

// EndBecause is End of a failure with what lies under it (End.Cause).
func (p *Piece) EndBecause(reason, cause string, count int, bytes int64) {
	b := p.b
	now := b.now()
	b.mu.Lock()
	if p.ended {
		b.mu.Unlock()
		return
	}
	p.ended = true
	if acc := b.accounts[p.account]; acc != nil {
		acc.pieces = slices.DeleteFunc(acc.pieces, func(x *Piece) bool { return x == p })
		if len(acc.pieces) == 0 {
			delete(b.accounts, p.account)
		}
	}
	b.mu.Unlock()
	if b.log != nil {
		b.log(End{Account: p.account, Kind: p.kind, Folder: p.folder, Area: p.area, Count: count, Bytes: bytes,
			Took: now.Sub(p.started), Reason: reason, Cause: cause})
	}
	b.tellNow(p.account)
}

// changed tells the account's work: at once when now is set, else at most once a tellEvery.
func (b *Board) changed(a model.AccountID, now bool) {
	if now {
		b.tellNow(a)
		return
	}
	t := b.now()
	b.mu.Lock()
	acc := b.accounts[a]
	due := acc != nil && !t.Before(acc.told.Add(tellEvery))
	b.mu.Unlock()
	if due {
		b.tellNow(a)
	}
}

func (b *Board) tellNow(a model.AccountID) {
	b.tellsWaiting.Add(1)
	b.telling.Lock()
	b.tellsWaiting.Add(-1)
	defer b.telling.Unlock()
	t := b.now()
	b.mu.Lock()
	if acc := b.accounts[a]; acc != nil {
		acc.told = t
	}
	work := b.listLocked(a, t)
	b.mu.Unlock()
	if b.tell != nil {
		b.tell(a, work)
	}
}

// Running is one piece of work not ended, for the diagnostics report: how far it got, what it waits
// on and how long it has run.
type Running struct {
	Account   model.AccountID
	Kind      Kind
	Folder    model.FolderID
	Area      Area
	Done      int
	Total     int
	PerMinute int
	Waiting   Wait
	For       time.Duration
}

// Running is every account's work not ended, as the diagnostics report shows it; an idle watch is
// left out, as a client is told.
func (b *Board) Running() []Running { return b.unended(false) }

// Unended is every account's work not ended, an idle watch included: what a pause of sync still
// waits for.
func (b *Board) Unended() []Running { return b.unended(true) }

// unended is every account's work not ended, by account; an idle watch only with idle.
func (b *Board) unended(idle bool) []Running {
	t := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	ids := make([]model.AccountID, 0, len(b.accounts))
	for id := range b.accounts {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var running []Running
	for _, id := range ids {
		for _, p := range b.accounts[id].pieces {
			if !idle && p.kind == KindWatch && p.waiting == "" {
				continue
			}
			running = append(running, Running{Account: id, Kind: p.kind, Folder: p.folder, Area: p.area, Done: p.done,
				Total: p.total, PerMinute: p.rate(t), Waiting: p.waiting, For: t.Sub(p.started)})
		}
	}
	return running
}

// Work is the account's work now, as a client is told it; empty (never nil) at rest.
func (b *Board) Work(a model.AccountID) []Work {
	t := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.listLocked(a, t)
}

// listLocked is the account's work at t as a client is told it: watching shows only while it
// waits. Held by b.mu.
func (b *Board) listLocked(a model.AccountID, t time.Time) []Work {
	work := []Work{}
	if acc := b.accounts[a]; acc != nil {
		for _, p := range acc.pieces {
			if p.kind == KindWatch && p.waiting == "" {
				continue
			}
			work = append(work, Work{Kind: p.kind, Folder: p.folder, Area: p.area, Done: p.done, Total: p.total,
				PerMinute: p.rate(t), Waiting: p.waiting, Opened: p.opened})
		}
	}
	return work
}

// rate is the work done over the last minute, once the piece has run that long; held by b.mu.
func (p *Piece) rate(now time.Time) int {
	if len(p.samples) == 0 || now.Sub(p.samples[0].at) < rateWindow {
		return 0
	}
	return max(0, p.done-p.samples[0].done)
}
