// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"context"
	"sync"
	"time"
)

// Behind is the work parts of the engine run behind a command's answer or a sync's note (a check
// of a server's software, a look at what needs the owner's attention, a check of a key): it runs
// as background work, apart from its caller's end, until Halt ends it and waits for it, as a
// suspension or a close must before the store closes under it. While halted nothing new starts
// (Go refuses it) until Open. The zero value is open; one Behind is shared by the engine's parts.
type Behind struct {
	mu     sync.Mutex
	halted bool
	ctx    context.Context
	cancel context.CancelFunc
	// running counts the work under way; idle is closed while none is (nil: never any).
	running int
	idle    chan struct{}
}

// Go runs work behind its caller, as background work, the context it is given ending at Halt; false
// (work not run) while halted.
func (b *Behind) Go(caller context.Context, work func(context.Context)) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.halted {
		return false
	}
	if b.ctx == nil {
		b.ctx, b.cancel = context.WithCancel(context.Background())
	}
	ctx, cancel := context.WithCancel(BackgroundOf(context.WithoutCancel(caller)))
	stop := context.AfterFunc(b.ctx, cancel)
	if b.running == 0 {
		b.idle = make(chan struct{})
	}
	b.running++
	go func() {
		defer b.done()
		defer cancel()
		defer stop()
		work(ctx)
	}()
	return true
}

// Halt ends the work under way and waits for it until ctx ends (ctx's error then); nothing starts
// until Open.
func (b *Behind) Halt(ctx context.Context) error {
	b.mu.Lock()
	b.halted = true
	if b.cancel != nil {
		b.cancel()
	}
	b.ctx, b.cancel = nil, nil
	b.mu.Unlock()
	return b.waitUntil(ctx)
}

// Open lets work start again after Halt.
func (b *Behind) Open() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.halted = false
}

// done counts a piece of work ended.
func (b *Behind) done() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.running--
	if b.running == 0 {
		close(b.idle)
	}
}

// waitLimit is the longest Wait waits.
const waitLimit = time.Minute

// Wait waits for the work under way, at most waitLimit.
func (b *Behind) Wait() {
	ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
	defer cancel()
	_ = b.waitUntil(ctx)
}

// waitUntil waits for the work under way until ctx ends.
func (b *Behind) waitUntil(ctx context.Context) error {
	b.mu.Lock()
	idle := b.idle
	if b.running == 0 {
		idle = nil
	}
	b.mu.Unlock()
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
