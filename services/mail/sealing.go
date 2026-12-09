// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// sealBatch is how many rows one write of the sealing job takes, so the owner's own writes wait
// for little.
const sealBatch = 50

// RunSealing brings the store in line with the rule that decrypted mail is never stored decrypted
// (docs/architecture.md): it stores encrypted what is still held plain, then repairs what this
// device's key cannot open (a received message decrypted again from the raw message held, a draft
// let go of so it comes again from the server). It stops when ctx ends and picks up where it was
// at the next start. A store without a sealer has nothing to do.
func RunSealing(ctx context.Context, st *store.Store, ps *Protections) {
	sealedAny := false
	for ctx.Err() == nil {
		n, err := st.SealHeld(ctx, sealBatch)
		if err != nil || n == 0 {
			break
		}
		sealedAny = true
	}
	if sealedAny {
		// The pages written plain before are left in no log either.
		_ = st.Checkpoint(ctx)
	}
	defer fingerprint(ctx, st, ps)
	var after model.MessageID
	for ctx.Err() == nil {
		list, next, err := st.Unopenable(ctx, after, sealBatch)
		if err != nil {
			return
		}
		for _, u := range list {
			if ctx.Err() != nil || st.DropSealed(ctx, u.ID, u.Draft) != nil {
				return
			}
			if u.Draft {
				continue
			}
			repair(ctx, st, ps, u)
		}
		if next == 0 {
			return
		}
		after = next
	}
}

// fingerprint makes the fingerprints of mail kept encrypted before Plus became active, by storing
// it again from its message held (a received message decrypted again, a draft from its encrypted
// body); one whose message is not held gets them when the owner opens it.
func fingerprint(ctx context.Context, st *store.Store, ps *Protections) {
	var after model.MessageID
	for ctx.Err() == nil {
		list, next, err := st.Unindexed(ctx, after, sealBatch)
		if err != nil {
			return
		}
		for _, u := range list {
			if ctx.Err() != nil {
				return
			}
			repair(ctx, st, ps, u)
		}
		if next == 0 {
			return
		}
		after = next
	}
}

// repair opens a received message again from its raw message, which stores what it decrypts
// anew; one whose raw message is no longer held waits, unopened, for the owner to open it.
func repair(ctx context.Context, st *store.Store, ps *Protections, u store.Unopenable) {
	raw, err := st.Body(ctx, u.ID)
	if err != nil || raw == nil {
		return
	}
	account, err := st.Account(ctx, u.Account)
	if err != nil {
		return
	}
	_, _ = ps.keepBody(ctx, st, account, u.ID, raw)
}
