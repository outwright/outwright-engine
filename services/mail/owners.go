// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// ownersOwn is ctx for a change the owner made: its writes go before the background's
// (store.OwnerFirst). Work in an account's turn takes the mark off (model.TurnOf), but for the
// sync of what the owner's list shows (model.ShownSync).
func ownersOwn(ctx context.Context) context.Context { return store.OwnerFirst(ctx) }

// syncRole is the role a sync under ctx borrows its connection as: the owner's for the sync of what
// their list shows (model.ShownSync), else a sync's.
func syncRole(ctx context.Context) Role {
	if model.IsShownSync(ctx) {
		return RoleOwner
	}
	return RoleSync
}

// queueTurnKey marks a ctx as the run of the owner's queued changes (queueTurn).
type queueTurnKey struct{}

// queueTurn is ctx for a run of the owner's queued changes: it takes the account's turn before the
// background's work waiting for it, and a sync holding it hands it over at its next pause.
func queueTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, queueTurnKey{}, true)
}

// takeTurn waits for the account's turn: before the background's work waiting for it for the sync
// of what the owner's list shows (model.ShownSync, kept by model.TurnOf) and for a run of the
// owner's queued changes (queueTurn).
func takeTurn(ctx context.Context, l *accounts.Lock) error {
	if first, _ := ctx.Value(queueTurnKey{}).(bool); first || store.IsOwnerFirst(ctx) {
		return l.AcquireFirst(ctx)
	}
	return l.Acquire(ctx)
}
