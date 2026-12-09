// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"

	"github.com/outwright/outwright-engine/model"
)

// doneKey carries, in a refresh's context, what to tell as each account is done.
type doneKey struct{}

// WithAccountDone is ctx telling done as each account a refresh (RefreshAll, RefreshAccounts)
// brings in step is done, with the first failure of it; done is called from the refresh's own
// goroutines, at once.
func WithAccountDone(ctx context.Context, done func(model.AccountID, error)) context.Context {
	return context.WithValue(ctx, doneKey{}, done)
}

// accountDone tells the account done, when ctx asks to be told.
func accountDone(ctx context.Context, id model.AccountID, err error) {
	if done, ok := ctx.Value(doneKey{}).(func(model.AccountID, error)); ok && done != nil {
		done(id, err)
	}
}
