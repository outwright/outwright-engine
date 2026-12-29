// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"
)

// open opens the store at path for a test with one connection at most: a read that holds a
// connection while it takes another waits for ever, so the test that does it fails.
func open(t *testing.T, path string) *Store {
	t.Helper()
	return openConns(t, path, 1)
}

// openConns opens the store at path for a test with conns connections at most: a test of writers
// waiting on each other while they read gives each its own.
func openConns(t *testing.T, path string, conns int) *Store {
	t.Helper()
	s, err := OpenWith(path, OpenOptions{Conns: conns})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}
