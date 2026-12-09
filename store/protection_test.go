// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"errors"
	"reflect"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

func requirement(plain bool) *model.ProtectionRequirement {
	return &model.ProtectionRequirement{Protection: "test", Recipients: []string{"a@example.org", "b@example.org"},
		PlainChosen: plain, Kind: model.ProtectEncrypt}
}

// ProtectionRequirementTests.aRequirementIsKeptWithItsMessageAndCanBeCleared
func TestARequirementIsKeptWithItsMessageAndCanBeCleared(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	got := func() *model.ProtectionRequirement {
		t.Helper()
		r, err := f.s.Protection(ctx, id)
		f.must(err)
		return r
	}
	if got() != nil {
		t.Fatal("a requirement before any was set")
	}
	f.must(f.s.SetProtection(ctx, id, requirement(true)))
	if !reflect.DeepEqual(got(), requirement(true)) {
		t.Fatalf("got %+v", got())
	}
	f.must(f.s.SetProtection(ctx, id, requirement(false)))
	if !reflect.DeepEqual(got(), requirement(false)) {
		t.Fatalf("got %+v", got())
	}
	// Synced again, the row keeps what it was asked to be sent with.
	f.upsert(f.inbox.ID, msg{uid: 1, subject: "again"})
	if !reflect.DeepEqual(got(), requirement(false)) {
		t.Fatalf("got %+v after an upsert", got())
	}
	f.must(f.s.SetProtection(ctx, id, nil))
	if got() != nil {
		t.Fatal("not cleared")
	}
	if err := f.s.SetProtection(ctx, 999, requirement(false)); !errors.Is(err, ErrNoSuchMessage) {
		t.Errorf("set on no message: %v", err)
	}
	if _, err := f.s.Protection(ctx, 999); !errors.Is(err, ErrNoSuchMessage) {
		t.Errorf("read of no message: %v", err)
	}
}

// A sent message is no draft: what it was asked to be sent with goes with the send.
func TestASettledSendForgetsItsRequirement(t *testing.T) {
	f := newFixture(t)
	draft := f.upsert(f.archive.ID, msg{uid: 5, header: "<d@example.org>"})[0]
	f.must(f.s.SetProtection(ctx, draft, requirement(false)))
	send := f.enqueue(model.Send(draft))
	_, err := f.s.SettleSend(ctx, send, draft, []byte("the copy"), minutes(30), false)
	f.must(err)
	if r, err := f.s.Protection(ctx, draft); err != nil || r != nil {
		t.Fatalf("got %+v, %v", r, err)
	}
}
