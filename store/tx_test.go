// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// A write whose body panics (a command's fault, recovered by the router) leaves no transaction
// open behind it: the next write commits at once.
func TestWriteAfterPanicInBody(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	ctx := context.Background()
	func() {
		defer func() { _ = recover() }()
		_ = s.writeTx(ctx, "test panic", func(tx execer) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO gate_rules (account, class, rule) VALUES ('a1', 'send', 'always')`); err != nil {
				return err
			}
			panic("a command's fault")
		})
	}()
	done := make(chan error, 1)
	go func() {
		done <- s.writeTx(ctx, "test write", func(tx execer) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO gate_rules (account, class, rule) VALUES ('a2', 'send', 'always')`)
			return err
		})
	}()
	if err := wait.Recv(t, "the write after a panic", done); err != nil {
		t.Fatalf("the write after a panic: %v", err)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM gate_rules WHERE account IN ('a1', 'a2')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("rows after a panicked write and a good one: %d, want 1 (the panicked one rolled back)", n)
	}
}
