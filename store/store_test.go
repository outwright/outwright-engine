// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"errors"
	"path/filepath"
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

func TestRuleDefaultsToAsk(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	for _, class := range []string{"send", "delete"} {
		if r, err := s.Rule("a1", class); err != nil || r != RuleAsk {
			t.Fatalf("%s: got %q %v", class, r, err)
		}
	}
}

func TestRuleSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outwright.db")
	s := open(t, path)
	if err := s.SetRule("a1", "send", RuleAlways); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRule("a1", "send", RuleDrafts); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	again := open(t, path)
	if r, err := again.Rule("a1", "send"); err != nil || r != RuleDrafts {
		t.Fatalf("got %q %v", r, err)
	}
	if r, _ := again.Rule("a2", "send"); r != RuleAsk {
		t.Fatalf("another account's rule leaked: %q", r)
	}
}

func TestSetRuleRefusesNonsense(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	if err := s.SetRule("a1", "send", "sometimes"); err == nil {
		t.Fatal("an unknown rule was stored")
	}
	if err := s.SetRule("a1", "read", RuleNever); err == nil {
		t.Fatal("a rule for a class without rules was stored")
	}
}

func TestMigrationsRunOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outwright.db")
	s := open(t, path)
	_ = s.Close()
	again := open(t, path)
	var n int
	if err := again.db.QueryRow(`SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != len(migrations) {
		t.Fatalf("%d migrations recorded, want %d", n, len(migrations))
	}
}

// A database a newer binary has migrated (a version this one does not know) is not opened.
func TestANewerDatabaseIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outwright.db")
	s := open(t, path)
	if _, err := s.db.Exec(`INSERT INTO schema_migrations (version) VALUES (?)`, len(migrations)+1); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if again, err := Open(path); !errors.Is(err, ErrNewerSchema) {
		if again != nil {
			_ = again.Close()
		}
		t.Fatalf("err %v", err)
	}
}

func TestOpenSetsWALAndForeignKeys(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	var mode string
	var fk int
	if err := s.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode %q %v", mode, err)
	}
	if err := s.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys %d %v", fk, err)
	}
}

func TestConcurrentOpensMigrateOnce(t *testing.T) {
	for round := range 5 {
		path := filepath.Join(t.TempDir(), "outwright.db")
		errs := make(chan error, 3)
		for range 3 {
			go func() {
				s, err := Open(path)
				if err == nil {
					_ = s.Close()
				}
				errs <- err
			}()
		}
		for range 3 {
			if err := <-errs; err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
	}
}
