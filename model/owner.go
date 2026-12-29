// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import "context"

type ownerFirstKey struct{}

// OwnerFirst is ctx for the owner's own work (a change they made, the folder they asked to have
// synced): the store writes it before every other write waiting.
func OwnerFirst(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownerFirstKey{}, true)
}

// IsOwnerFirst is whether ctx is for the owner's own work (OwnerFirst).
func IsOwnerFirst(ctx context.Context) bool {
	first, _ := ctx.Value(ownerFirstKey{}).(bool)
	return first
}

// BackgroundOf is ctx for background work a command starts or runs (a sync, fetching, an import):
// the owner's mark taken off, so none of its writes goes before the owner's own.
func BackgroundOf(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownerFirstKey{}, false)
}

type shownSyncKey struct{}

// ShownSync is ctx for the sync of what the owner's list shows (the Sync of the folder on
// screen), the one sync that is the owner's own: in the account's turn it keeps the owner's mark
// (TurnOf).
func ShownSync(ctx context.Context) context.Context {
	return context.WithValue(OwnerFirst(ctx), shownSyncKey{}, true)
}

// IsShownSync is whether ctx is for the sync of what the owner's list shows (ShownSync).
func IsShownSync(ctx context.Context) bool {
	shown, _ := ctx.Value(shownSyncKey{}).(bool)
	return shown
}

// TurnOf is ctx for work in an account's turn (a sync, fetching, a queue's run): the background's,
// the owner's mark taken off whatever path started it, unless it is the sync of what the owner's
// list shows (ShownSync).
func TurnOf(ctx context.Context) context.Context {
	if IsShownSync(ctx) {
		return ctx
	}
	return BackgroundOf(ctx)
}

type ownersReadKey struct{}

// OwnersRead is ctx for a read the owner's own connection asks (a screen's list or a message):
// the store answers it on a connection of its own, one no other read waits for.
func OwnersRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownersReadKey{}, true)
}

// IsOwnersRead is whether ctx is for a read of the owner's own connection (OwnersRead).
func IsOwnersRead(ctx context.Context) bool {
	own, _ := ctx.Value(ownersReadKey{}).(bool)
	return own
}

type mailboxKey struct{}

// WithMailbox is ctx for work a syncer does on the mailbox account signs in to: the store refuses
// a write of a message into an account that has since been pointed at another mailbox
// (SameMailbox), so a refresh of the mailbox the account left never writes into it.
func WithMailbox(ctx context.Context, account Account) context.Context {
	return context.WithValue(ctx, mailboxKey{}, account)
}

// MailboxOf is the account whose mailbox ctx's work is on (WithMailbox).
func MailboxOf(ctx context.Context) (Account, bool) {
	a, ok := ctx.Value(mailboxKey{}).(Account)
	return a, ok
}
