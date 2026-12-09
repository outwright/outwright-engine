// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
)

// stalledWork is work that runs until its ctx ends, saying when it started and whether it ended.
type stalledWork struct {
	started chan struct{}
	ended   atomic.Int32
}

func newStalled() *stalledWork { return &stalledWork{started: make(chan struct{}, 16)} }

func (w *stalledWork) run(ctx context.Context) error {
	select {
	case w.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	w.ended.Add(1)
	return ctx.Err()
}

func (w *stalledWork) Attention(ctx context.Context, _ model.AccountID) ([]model.AttentionItem, error) {
	return nil, w.run(ctx)
}

// The work the engine runs behind its answers (a look at what needs the owner's attention, a check
// of the servers' software, a closed build's check of a key) ends at Suspend, before the store
// closes: the suspension is clean, and none of it is left running on a closed store.
func TestSuspendEndsTheWorkBehindAnswers(t *testing.T) {
	look, software, key := newStalled(), newStalled(), newStalled()
	var pieces compose.Pieces
	r := startEngineWith(t, &fake.Alert{Allow: true}, func(o *compose.Options) {
		o.Attention = func(compose.Pieces) []accounts.AttentionSource { return []accounts.AttentionSource{look} }
		o.Extra = func(_ *commands.Registry, p compose.Pieces) { pieces = p }
	})
	pieces.Attention.Look(r.account.ID)
	pieces.Accounts.Software(context.Background(), r.account, func(ctx context.Context) (map[string]string, error) {
		return nil, software.run(ctx)
	})
	pieces.Behind.Go(context.Background(), func(ctx context.Context) { _ = key.run(ctx) })
	for _, w := range []*stalledWork{look, software, key} {
		wait.Recv(t, "the work to start", w.started)
	}
	r.suspend(t)
	for name, w := range map[string]*stalledWork{"attention": look, "software": software, "key": key} {
		if w.ended.Load() == 0 {
			t.Errorf("the %s check still runs after the suspension", name)
		}
	}
}
