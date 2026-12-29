// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"fmt"

	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/store"
)

// endReason is why a piece of work ended, for its log line: done, stopped (its run or the engine
// ended it), or the failure's code.
func endReason(ctx context.Context, err error) string {
	switch {
	case ctx.Err() != nil:
		return "stopped"
	case err == nil:
		return "done"
	}
	return asSync(err).Code()
}

// endPiece ends the piece of work err ended, with what lies under a failure of the store (cause).
func endPiece(ctx context.Context, p *activity.Piece, err error, count int, bytes int64) {
	p.EndBecause(endReason(ctx, err), cause(ctx, err), count, bytes)
}

// cause is what lies under a failure of the store, for its log line: SQLite's code and its name
// for it, else the Go type of the error at the bottom (no text of it, which may hold a server's
// words); "" for any other failure, and for none.
func cause(ctx context.Context, err error) string {
	if ctx.Err() != nil {
		return ""
	}
	return causeOf(err)
}

// causeOf is cause of a failure that is no ctx's to end.
func causeOf(err error) string {
	if err == nil {
		return ""
	}
	se := asSync(err)
	if se.Kind != KindStore {
		return ""
	}
	if c := store.Cause(err); c != "" {
		return c
	}
	inner := error(se)
	for {
		next := errors.Unwrap(inner)
		if next == nil {
			break
		}
		inner = next
	}
	return fmt.Sprintf("%T", inner)
}

// waitFor is what work that failed with err waits on before it tries again: the network for a
// server not reached, else the backoff.
func waitFor(err error) activity.Wait {
	if unreachable(asSync(err)) {
		return activity.WaitNetwork
	}
	return activity.WaitBackoff
}

type pieceKey struct{}

// withPiece is ctx carrying the piece of work it is for: a wait for a connection under it is told
// on the piece (connection).
func withPiece(ctx context.Context, p *activity.Piece) context.Context {
	if p == nil {
		return ctx
	}
	return context.WithValue(ctx, pieceKey{}, p)
}

// pieceOf is the piece of work ctx is for, nil for none.
func pieceOf(ctx context.Context) *activity.Piece {
	p, _ := ctx.Value(pieceKey{}).(*activity.Piece)
	return p
}
