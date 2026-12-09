// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// AttentionSource is what a part of the engine says needs the owner's attention about an account,
// registered by the build's composition (the open engine's last mail and send outcome; the full
// build's keys and certificates). The shared code asks the Registry and never names a source. It
// reads what is held and asks no server.
type AttentionSource interface {
	Attention(ctx context.Context, account model.AccountID) ([]model.AttentionItem, error)
}

// RegisterAttention adds a source of attention items, asked after those registered before it.
func (r *Registry) RegisterAttention(s AttentionSource) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attention = append(r.attention, s)
}

// AttentionSources is every source of attention items, in the order registered.
func (r *Registry) AttentionSources() []AttentionSource {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Clone(r.attention)
}

// lookTime bounds one look at an account's items.
const lookTime = 10 * time.Second

// Attention is what needs the owner's attention per account, from the registry's sources: read
// whole for a list (Items), and looked at again when something may have changed it (Look), the
// owner's clients told (Changed) when an account's items are not what the clients were last told
// they are. What a list reads never changes what a look compares with: a list another client asked
// for between a change and its look takes the change from no one.
type Attention struct {
	registry *Registry
	changed  func(model.AccountID)
	// Behind runs the looks, which end when it is halted (nil: the attention's own).
	Behind *model.Behind

	mu sync.Mutex
	// told is each account's items as a look last read them, which the clients were told.
	told    map[model.AccountID][]model.AttentionItem
	dirty   map[model.AccountID]bool
	looking bool
	own     model.Behind
}

// NewAttention is the attention of the registry's sources; changed is told each account whose
// items changed (nil tells no one).
func NewAttention(r *Registry, changed func(model.AccountID)) *Attention {
	return &Attention{registry: r, changed: changed, told: map[model.AccountID][]model.AttentionItem{},
		dirty: map[model.AccountID]bool{}}
}

// Items is what needs the owner's attention about the account now, every source's in the order
// registered; never nil. A source that fails gives none.
func (a *Attention) Items(ctx context.Context, account model.AccountID) []model.AttentionItem {
	items, _ := a.read(ctx, account)
	return items
}

// read is every source's items, never nil, and the first failure of a source.
func (a *Attention) read(ctx context.Context, account model.AccountID) ([]model.AttentionItem, error) {
	items := []model.AttentionItem{}
	if a == nil || a.registry == nil {
		return items, nil
	}
	var failed error
	for _, s := range a.registry.AttentionSources() {
		found, err := s.Attention(ctx, account)
		if err != nil {
			failed = cmp.Or(failed, err)
			continue
		}
		items = append(items, found...)
	}
	return items, failed
}

func (a *Attention) behind() *model.Behind {
	if a.Behind != nil {
		return a.Behind
	}
	return &a.own
}

// Look has the account's items looked at again, behind the caller: when they are not what the
// clients were last told, Changed is told the account. Looks asked while one runs are joined; one
// asked while the work behind is halted waits for Resume.
func (a *Attention) Look(account model.AccountID) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.dirty[account] = true
	a.start()
}

// Resume looks at the accounts whose looks a halt cut short or held back.
func (a *Attention) Resume() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.dirty) > 0 {
		a.start()
	}
}

// start runs drain unless it runs. With a.mu held.
func (a *Attention) start() {
	if a.looking {
		return
	}
	a.looking = a.behind().Go(context.Background(), a.drain)
}

// drain looks at every account asked for until none is left, or the work behind is halted: the
// account whose look the halt cut short is looked at again at Resume, and nothing is told of it.
func (a *Attention) drain(ctx context.Context) {
	for {
		a.mu.Lock()
		var account model.AccountID
		found := false
		for id := range a.dirty {
			account, found = id, true
			break
		}
		if !found || ctx.Err() != nil {
			a.looking = false
			a.mu.Unlock()
			return
		}
		delete(a.dirty, account)
		a.mu.Unlock()
		look, cancel := context.WithTimeout(ctx, lookTime)
		items, err := a.read(look, account)
		cancel()
		if err != nil {
			// What could not be read tells nothing; cut short by a halt, it is looked at again.
			if ctx.Err() != nil {
				a.mu.Lock()
				a.dirty[account] = true
				a.mu.Unlock()
			}
			continue
		}
		a.mu.Lock()
		last := a.told[account]
		same := slices.Equal(last, items) || len(last) == 0 && len(items) == 0
		a.told[account] = items
		a.mu.Unlock()
		if !same && a.changed != nil {
			a.changed(account)
		}
	}
}

// Forget lets go of what was last read of an account that is gone.
func (a *Attention) Forget(account model.AccountID) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.told, account)
	delete(a.dirty, account)
}

// Wait waits for the looks under way.
func (a *Attention) Wait() {
	if a != nil {
		a.behind().Wait()
	}
}
