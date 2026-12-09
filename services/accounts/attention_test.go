// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// switched is a source whose one item is there or not, as a test sets it.
type switched struct {
	mu sync.Mutex
	on bool
}

func (s *switched) set(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.on = on
}

func (s *switched) Attention(context.Context, model.AccountID) ([]model.AttentionItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.on {
		return nil, nil
	}
	return []model.AttentionItem{{ID: "test.on"}}, nil
}

// A look at an account tells it only when its items are not what they were: looking again at the
// same items tells nothing.
func TestALookTellsOnlyAChange(t *testing.T) {
	src := &switched{}
	reg := accounts.NewRegistry()
	reg.RegisterAttention(src)
	var told []model.AccountID
	a := accounts.NewAttention(reg, func(id model.AccountID) { told = append(told, id) })
	if items := a.Items(context.Background(), "a1"); items == nil || len(items) != 0 {
		t.Fatalf("items %v, want none and never nil", items)
	}
	a.Look("a1")
	a.Wait()
	if len(told) != 0 {
		t.Fatalf("told %v with nothing changed", told)
	}
	src.set(true)
	a.Look("a1")
	a.Wait()
	a.Look("a1")
	a.Wait()
	if len(told) != 1 || told[0] != "a1" {
		t.Fatalf("told %v, want the one change once", told)
	}
	if items := a.Items(context.Background(), "a1"); len(items) != 1 || items[0].ID != "test.on" {
		t.Errorf("items %v", items)
	}
}

// A list read between a change and its look does not take the change from the look: the clients
// are told it all the same.
func TestAListBeforeTheLookKeepsTheChangeTold(t *testing.T) {
	src := &switched{}
	reg := accounts.NewRegistry()
	reg.RegisterAttention(src)
	var told []model.AccountID
	a := accounts.NewAttention(reg, func(id model.AccountID) { told = append(told, id) })
	a.Items(context.Background(), "a1")
	src.set(true)
	// Another client lists the accounts before the look runs.
	a.Items(context.Background(), "a1")
	a.Look("a1")
	a.Wait()
	if len(told) != 1 || told[0] != "a1" {
		t.Fatalf("told %v, want the change", told)
	}
}

// stalled is a source that answers only when its ctx ends, with ctx's error, or when released.
type stalled struct {
	asked   chan struct{}
	release chan struct{}
	items   []model.AttentionItem
	ended   atomic.Bool
}

func (s *stalled) Attention(ctx context.Context, _ model.AccountID) ([]model.AttentionItem, error) {
	select {
	case s.asked <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		s.ended.Store(true)
		return nil, ctx.Err()
	case <-s.release:
		return s.items, nil
	}
}

// A look under way ends when the engine's work behind it is halted (a suspension), telling nothing
// of the failed read, and the account is looked at again once it is open.
func TestALookEndsAtHaltAndRunsAgainAfter(t *testing.T) {
	src := &stalled{asked: make(chan struct{}, 1), release: make(chan struct{}), items: []model.AttentionItem{{ID: "test.on"}}}
	reg := accounts.NewRegistry()
	reg.RegisterAttention(src)
	var mu sync.Mutex
	var told []model.AccountID
	a := accounts.NewAttention(reg, func(id model.AccountID) {
		mu.Lock()
		defer mu.Unlock()
		told = append(told, id)
	})
	behind := &model.Behind{}
	a.Behind = behind
	a.Look("a1")
	<-src.asked
	if err := behind.Halt(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !src.ended.Load() {
		t.Fatal("the halt did not end the look")
	}
	mu.Lock()
	if len(told) != 0 {
		t.Fatalf("told %v of a look that failed", told)
	}
	mu.Unlock()
	close(src.release)
	behind.Open()
	a.Resume()
	a.Wait()
	mu.Lock()
	defer mu.Unlock()
	if len(told) != 1 {
		t.Fatalf("told %v after the resume, want the account once", told)
	}
}
