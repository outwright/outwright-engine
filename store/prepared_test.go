// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// compiles counts each statement text SQLite is given to compile: run as it is, or prepared.
type compiles struct {
	mu sync.Mutex
	n  map[string]int
}

func (c *compiles) note(query string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n[query]++
}

func (c *compiles) of(query string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[query]
}

var (
	compiled         = &compiles{n: map[string]int{}}
	registerCompiles sync.Once
)

// countingDriver is SQLite's driver with every statement compiled counted.
type countingDriver struct{ inner driver.Driver }

func (d countingDriver) Open(name string) (driver.Conn, error) {
	c, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return countingConn{c}, nil
}

type countingConn struct{ driver.Conn }

func (c countingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	b, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("counting: no BeginTx")
	}
	return b.BeginTx(ctx, opts)
}

func (c countingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	compiled.note(query)
	return c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, query)
}

func (c countingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	compiled.note(query)
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func (c countingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	compiled.note(query)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

func (c countingConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

// A change to many messages in one transaction compiles its write to message once, not once a
// message: the triggers on message compiled into it cost more than the write.
func TestAWriteToManyMessagesIsCompiledOnce(t *testing.T) {
	registerCompiles.Do(func() {
		db, err := sql.Open("sqlite", "file::memory:")
		if err != nil {
			t.Fatal(err)
		}
		inner := db.Driver()
		_ = db.Close()
		sql.Register("sqlite-compiles", countingDriver{inner: inner})
	})
	f := newFixture(t)
	var held []msg
	for i := range 30 {
		held = append(held, msg{uid: uint32(i + 1)})
	}
	ids := f.upsert(f.inbox.ID, held...)
	f.must(f.s.Close())
	s, err := OpenDriver(f.path, "sqlite-compiles")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	actions := make([]model.Action, len(ids))
	for i, id := range ids {
		actions[i] = model.SetRead(id, true)
	}
	const write = `UPDATE message SET is_read = ? WHERE id = ?`
	before := compiled.of(write)
	if _, err := s.EnqueueAll(ctx, actions); err != nil {
		t.Fatal(err)
	}
	if n := compiled.of(write) - before; n != 1 {
		t.Fatalf("the write was compiled %d times for %d messages", n, len(ids))
	}
}
