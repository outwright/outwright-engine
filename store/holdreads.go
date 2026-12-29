// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
)

// HoldReadsForTest takes every connection of the shared read pool, as a read in use does, until
// the returned release: for a test that proves the owner's reads are answered while the engine's
// own are busy. It waits for each until ctx ends. Test only: arch_test.go refuses a call from
// anywhere but a _test.go file.
func (s *Store) HoldReadsForTest(ctx context.Context) (release func(), err error) {
	var held []*sql.Conn
	release = func() {
		for _, c := range held {
			_ = c.Close()
		}
	}
	for range max(s.pool.Conns-1, 1) {
		c, err := s.db.Conn(ctx)
		if err != nil {
			release()
			return func() {}, wrap("hold reads", err)
		}
		held = append(held, c)
	}
	return release, nil
}
