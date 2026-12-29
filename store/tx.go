// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"modernc.org/sqlite"
)

// The store's errors. They carry no message text, address or SQL.
var (
	ErrNoSuchAccount = errors.New("store: no such account")
	ErrNoSuchFolder  = errors.New("store: no such folder")
	ErrNoSuchMessage = errors.New("store: no such message")
	ErrNoSuchAction  = errors.New("store: no such queued change")
	// ErrNoSuchCalendar, ErrNoSuchEvent, ErrNoSuchAddressBook, ErrNoSuchContact: none is held.
	ErrNoSuchCalendar    = errors.New("store: no such calendar")
	ErrNoSuchEvent       = errors.New("store: no such event")
	ErrNoSuchAddressBook = errors.New("store: no such address book")
	ErrNoSuchContact     = errors.New("store: no such contact")
	// ErrNoCalDAV, ErrNoCardDAV: the account has nowhere its calendars, or contacts, come from.
	ErrNoCalDAV  = errors.New("store: the account has no calendars")
	ErrNoCardDAV = errors.New("store: the account has no contacts")
	// ErrReadOnly: the calendar is read-only, or the event is not the owner's to change that way.
	ErrReadOnly = errors.New("store: not the owner's to change")
	// ErrReadOnlyAddressBook: the address book is read-only.
	ErrReadOnlyAddressBook = errors.New("store: the address book is read-only")
	// ErrUnreadableEvent, ErrUnreadableContact: what is stored for it cannot be read.
	ErrUnreadableEvent   = errors.New("store: the event cannot be read")
	ErrUnreadableContact = errors.New("store: the contact cannot be read")
)

// ours are the store's own errors, said as they should be.
var ours = []error{
	ErrNoSuchAccount, ErrNoSuchFolder, ErrNoSuchMessage, ErrNoSuchAction, ErrNoSuchCalendar, ErrNoSuchEvent,
	ErrNoSuchAddressBook, ErrNoSuchContact, ErrNoCalDAV, ErrNoCardDAV, ErrReadOnly, ErrReadOnlyAddressBook,
	ErrUnreadableEvent, ErrUnreadableContact, ErrPictureSendersFull, ErrNoSuchMode, ErrUnsentWork, ErrAccountOff,
}

// Most rows any one read gives, whatever limit is asked.
const maxRows = 10_000

// clampLimit is a caller's limit within 0…most.
func clampLimit(limit, most int) int { return max(0, min(limit, most)) }

// execer is what a write runs its statements on.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// write runs body in one write transaction taken up front (BEGIN IMMEDIATE), once it has the
// store's write gate (writeGate); it commits when body returns nil and rolls back otherwise.
func (s *Store) write(ctx context.Context, op string, body func(tx execer) error) error {
	return s.writeRows(ctx, op, 0, body)
}

// writeRows is write of a group of a bulk write, rows its rows (0 for a write of its own).
func (s *Store) writeRows(ctx context.Context, op string, rows int, body func(tx execer) error) error {
	return s.writeClassRows(ctx, classOf(ctx), op, rows, body)
}

// writeClassRows is writeRows in class c, whatever ctx's.
func (s *Store) writeClassRows(ctx context.Context, c writeClass, op string, rows int, body func(tx execer) error) error {
	if err := s.yield(ctx, c); err != nil {
		return fmt.Errorf("store: %s: %w", op, err)
	}
	if err := s.gate.enter(ctx, c); err != nil {
		return fmt.Errorf("store: %s: %w", op, err)
	}
	e := GateEvent{Op: op, First: c == classFirst, Rows: rows}
	s.tell(e)
	defer func() {
		e.Leave = true
		s.tell(e)
		s.leave(c)
	}()
	return s.writeTx(ctx, op, body)
}

// inGroups is a bulk write of n rows (a list the caller holds) in groups, each a transaction of
// its own of as many rows as the class's sizer gives (from, to: the rows of the group), so no
// write waits for more than one group (maxHold). step is written so the store is whole whichever
// group the write stops after. A ctx that ends stops it between groups.
func (s *Store) inGroups(ctx context.Context, op string, n int, step func(tx execer, from, to int) error) error {
	return s.inGroupsThen(ctx, op, n, step, nil)
}

// inGroupsThen is inGroups, landed (when not nil) told of each group's rows once it is committed.
func (s *Store) inGroupsThen(ctx context.Context, op string, n int, step func(tx execer, from, to int) error,
	landed func(from, to int)) error {
	sizer := s.sizer(classOf(ctx), op)
	for from := 0; from < n; {
		to := min(n, from+max(1, sizer.size()))
		err := s.writeRows(ctx, op, to-from, func(tx execer) error {
			return sizer.group(to-from, func() error { return step(tx, from, to) })
		})
		if err != nil {
			return err
		}
		if landed != nil {
			landed(from, to)
		}
		from = to
	}
	return nil
}

// writeGroup runs body as write does, as a group of bodies fetched ahead: after every other write
// waiting, so the others wait for one group at most. A ctx that ends while it waits ends the wait.
func (s *Store) writeGroup(ctx context.Context, op string, body func(tx execer) error) error {
	if err := s.gate.enter(ctx, classGroup); err != nil {
		return fmt.Errorf("store: %s: %w", op, err)
	}
	e := GateEvent{Op: op}
	s.tell(e)
	defer func() {
		e.Leave = true
		s.tell(e)
		s.leave(classGroup)
	}()
	return s.writeTx(ctx, op, body)
}

// exec runs one statement that writes, on its own, once it has the write gate.
func (s *Store) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	c := classOf(ctx)
	if err := s.yield(ctx, c); err != nil {
		return nil, err
	}
	if err := s.gate.enter(ctx, c); err != nil {
		return nil, err
	}
	e := GateEvent{First: c == classFirst}
	s.tell(e)
	defer func() {
		e.Leave = true
		s.tell(e)
		s.leave(c)
	}()
	return s.writer.ExecContext(ctx, query, args...)
}

// gatedDB is the database as an execer whose writes take the write gate each.
type gatedDB struct{ s *Store }

func (g gatedDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return g.s.exec(ctx, query, args...)
}

func (g gatedDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return g.s.db.QueryContext(ctx, query, args...)
}

func (g gatedDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return g.s.db.QueryRowContext(ctx, query, args...)
}

// writeClassUnkeyed is writeClassRows on a connection whose foreign keys are off for the
// transaction: what it deletes cascades to nothing, as a row deleted and written back with its id
// keeps its children.
func (s *Store) writeClassUnkeyed(ctx context.Context, c writeClass, op string, body func(tx execer) error) error {
	if err := s.yield(ctx, c); err != nil {
		return fmt.Errorf("store: %s: %w", op, err)
	}
	if err := s.gate.enter(ctx, c); err != nil {
		return fmt.Errorf("store: %s: %w", op, err)
	}
	e := GateEvent{Op: op, First: c == classFirst}
	s.tell(e)
	defer func() {
		e.Leave = true
		s.tell(e)
		s.leave(c)
	}()
	return s.writeTxOn(ctx, op, true, body)
}

// yield is what a write of class c does before it asks for the gate: the owner's own notes that
// they acted, and the upkeep's waits until they have been idle (awaitOwnerIdle); the others go.
func (s *Store) yield(ctx context.Context, c writeClass) error {
	switch c {
	case classFirst:
		s.NoteOwner()
	case classUpkeep:
		return s.awaitOwnerIdle(ctx)
	}
	return nil
}

// writeTx is one immediate transaction running body.
func (s *Store) writeTx(ctx context.Context, op string, body func(tx execer) error) error {
	return s.writeTxOn(ctx, op, false, body)
}

// writeTxOn is writeTx with the connection's foreign keys off for it when unkeyed; they are on
// again after, or the connection is not used again.
func (s *Store) writeTxOn(ctx context.Context, op string, unkeyed bool, body func(tx execer) error) error {
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: %s: %w", op, err)
	}
	defer conn.Close()
	if unkeyed {
		if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys = OFF`); err != nil {
			return fmt.Errorf("store: %s: %w", op, err)
		}
		defer func() {
			if _, err := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA foreign_keys = ON`); err != nil {
				// A connection left with its keys off is not given back to the pool.
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
		}()
	}
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("store: %s: %w", op, err)
	}
	prepared := &preparedExecer{Conn: conn}
	defer prepared.close()
	defer func() {
		// A body that panics leaves no transaction open: it is rolled back, the connection is
		// not given back to the pool, and the panic goes on to the router that reports it.
		if r := recover(); r != nil {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			panic(r)
		}
	}()
	var tx execer = prepared
	if s.seal != nil {
		tx = sealingExecer{execer: prepared, x: s.seal}
	}
	if err := body(tx); err != nil {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		if err := offRaised(err); isOurs(err) {
			return err
		}
		return fmt.Errorf("store: %s: %w", op, err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		return fmt.Errorf("store: %s: %w", op, err)
	}
	s.commits.Add(1)
	return nil
}

// Cause is SQLite's own word on err, for a log: its result code and what SQLite calls that code,
// never the statement or a value in it; "" when err did not come from SQLite.
func Cause(err error) string {
	var se *sqlite.Error
	if !errors.As(err, &se) {
		return ""
	}
	code := se.Code()
	name, ok := sqlite.ErrorCodeString[code]
	if !ok {
		name = sqlite.ErrorCodeString[code&0xff]
	}
	return strconv.Itoa(code) + " " + name
}

// isOurs is whether err is already one of the store's own, said as it should be.
func isOurs(err error) bool {
	var named *storeError
	if errors.As(err, &named) {
		return true
	}
	for _, e := range ours {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// storeError is a failure the store has already named.
type storeError struct {
	op  string
	err error
}

func (e *storeError) Error() string { return "store: " + e.op + ": " + e.err.Error() }
func (e *storeError) Unwrap() error { return e.err }

func wrap(op string, err error) error {
	if err == nil || isOurs(err) {
		return err
	}
	return &storeError{op: op, err: err}
}

// placeholders is n question marks for an IN list.
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	b := make([]byte, 0, 2*n)
	for i := range n {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(b, '?')
	}
	return string(b)
}

// mostPrepared is the most statements a transaction keeps prepared.
const mostPrepared = 64

// preparedExecer is a write transaction's connection whose writes are each prepared once and run
// again as often as the transaction makes them: a write to message compiles every trigger on it
// into its statement, which costs more than the write itself, so a change to many messages
// compiles it once rather than once a message. A statement of several (with a ';') runs as it is,
// and so does any past mostPrepared; reads run as they are.
type preparedExecer struct {
	*sql.Conn
	stmts map[string]*sql.Stmt
}

func (p *preparedExecer) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	st, ok := p.stmts[query]
	if !ok {
		if len(p.stmts) >= mostPrepared || strings.Contains(query, ";") {
			return p.Conn.ExecContext(ctx, query, args...)
		}
		var err error
		if st, err = p.Conn.PrepareContext(ctx, query); err != nil {
			return nil, err
		}
		if p.stmts == nil {
			p.stmts = map[string]*sql.Stmt{}
		}
		p.stmts[query] = st
	}
	return st.ExecContext(ctx, args...)
}

// close closes the statements prepared, before the connection goes back to the pool.
func (p *preparedExecer) close() {
	for _, st := range p.stmts {
		_ = st.Close()
	}
}
