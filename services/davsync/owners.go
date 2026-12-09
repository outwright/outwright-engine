// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"context"

	"github.com/outwright/outwright-engine/store"
)

// ownersOwn is ctx for a change the owner made (an event, a contact, an answer): its writes go
// before the background's (store.OwnerFirst).
func ownersOwn(ctx context.Context) context.Context { return store.OwnerFirst(ctx) }
