// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/model"

	// The pure Go SQLite, with FTS5, the store needs on every platform.
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Store is the daemon's database. Only the daemon opens it.
type Store struct {
	db *sql.DB
	// owner is the owner's reads' own pool (readDB): the same pool as db when the store holds
	// fewer than two connections to share.
	owner *sql.DB
	// writer is the writes' own connections (a write and a checkpoint): the gate's holder never
	// waits on reads holding every connection of db.
	writer *sql.DB
	dsn    string
	// driver is the database/sql driver the store opens its database with ("sqlite").
	driver string
	// pool is how the store holds its connections (OpenWith), again on Resume.
	pool OpenOptions
	// suspended is the database closed for a suspension (Suspend), until Resume opens it again: no
	// connection is opened meanwhile (gatedConnector). db is never swapped, so a use racing a
	// suspension reads no half-changed field.
	suspended atomic.Bool
	// gate lets the writes into the database one at a time, in line (writeGate).
	gate writeGate
	// sinceCheckpoint counts the writes since the store's own last checkpoint (leave).
	sinceCheckpoint atomic.Int64
	// checkpoints counts the store's own checkpoints run since it opened (leave).
	checkpoints atomic.Int64
	// walLeft is the log's size the store's own last checkpoint left it at (a read under way can
	// keep it from being emptied): the next checkpoint for its size waits for walLimit more.
	walLeft atomic.Int64
	// path is the database's file; its log is path-wal.
	path string
	// walLimit is the log's size past which a write of the background's checkpoints it (leave);
	// walLimit at open. A test changes it.
	walLimit int64
	// seal keeps decrypted values encrypted (SetSealer); nil is none.
	seal Sealer
	// commits counts the write transactions committed since the store opened (Commits).
	commits atomic.Int64
	// sizers size the groups of the bulk writes (inGroups), one for each class of writer and
	// operation, so a cheap write never sizes a dear one; sizersMu guards them.
	sizersMu sync.Mutex
	sizers   map[sizerKey]*groupSizer
	// removing lets one removal of an account run at a time (RemoveAccountTelling, leavingStep).
	removing sync.Mutex
	// newSizer makes an operation's sizer the first time it writes; a test fixes the size.
	newSizer func() *groupSizer
	// watch is told of the writes entering and leaving the gate (WatchGate); nil is none.
	watch atomic.Pointer[func(GateEvent)]
	// reads is told of each read beside the gate as it begins (WatchReads); nil is none.
	reads atomic.Pointer[func(op string)]
	// moveSlice is how long a group of the body move runs (moveStep): groupSlice, as a group of
	// bodies fetched ahead. A test sets it to 0, so each group moves one row.
	moveSlice time.Duration
	// moveBytes is the most a group of the body move carries besides its first row; compactSlice how
	// long a group of the compaction rewrites rows; checkpointEvery how many writes go by between the
	// store's own checkpoints. A test sets each small.
	moveBytes       int
	compactSlice    time.Duration
	checkpointEvery int64
	// statsFirst is the newest message's id at which SQLite's figures are first kept (statsFirst).
	statsFirst int64
	// lowSpaceWait is how long the upkeep waits before it looks again at a disk short of room
	// (roomFor).
	lowSpaceWait time.Duration
	// lowSpaceAfter, when set (by tests), takes the place of that wait's timer: the test ends it by
	// hand.
	lowSpaceAfter func(time.Duration) <-chan time.Time
	// now is the clock a bulk write's groups and a group of bodies are timed by (OpenOptions.Now).
	now func() time.Time
	// ownerAt is when the owner last acted, in Unix nanoseconds (NoteOwner).
	ownerAt atomic.Int64
	// ownerClock is the clock the wait on the owner reads and sleeps by (NoteOwner,
	// awaitOwnerIdle): nil is the system's; a test moves one by hand.
	ownerClock clock
	// idleLooks counts the looks of the latest Suspend at the connections in use, for the tests to
	// see.
	idleLooks atomic.Int32
	// upkeepTurn is when the upkeep last went on, in Unix nanoseconds (awaitOwnerIdle); upkeepTurning
	// whether that was a turn taken on an active owner, which its group's next wait joins.
	upkeepTurn    atomic.Int64
	upkeepTurning atomic.Bool
	// lastGroupBytes is what the body move's last group moved, in bytes: the room its next needs.
	lastGroupBytes atomic.Int64
	// wake tells the upkeep it may have work again (UpkeepWanted).
	wake chan struct{}
	// upkeepWants counts the times the upkeep was wanted (wantUpkeep), upkeepBegunAt is that count
	// when the last run began, and upkeepRuns the runs under way (UpkeepIdle).
	upkeepWants, upkeepBegunAt, upkeepRuns atomic.Int64
	// statsDue is the newest message's id at which SQLite's figures are kept again (statisticsDue),
	// 0 before the upkeep has looked.
	statsDue atomic.Int64
	// searchRare is the most matches a search sorts by date; more and it walks the mail newest
	// first (FindMail). A test lowers it.
	searchRare int
	// searchShort is the most characters of a last word searched by the mail's own words first
	// (shortWord; a test sets 0 to time the vocabulary's paths alone).
	searchShort int
	// searched, when set, is told each page a search read: its path and the candidates it read.
	searched func(path string, candidates int)
}

// OwnerClock is what a wait reads the time from and sleeps by.
type OwnerClock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type clock = OwnerClock

// systemClock is the system's clock.
type systemClock struct{}

func (systemClock) Now() time.Time                         { return time.Now() }
func (systemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// ownerIdle is how long the owner has not acted before the upkeep goes on (awaitOwnerIdle).
const ownerIdle = time.Second

// NoteOwner keeps that the owner acted now: a command of theirs, a read or a change. The upkeep
// waits until they have been idle ownerIdle.
func (s *Store) NoteOwner() { s.ownerAt.Store(s.clock().Now().UnixNano()) }

// clock is the clock the wait on the owner goes by: ownerClock, else the system's.
func (s *Store) clock() clock {
	if s.ownerClock != nil {
		return s.ownerClock
	}
	return systemClock{}
}

// upkeepStarve is the longest the upkeep waits on an owner who never stops acting (a client asking
// every half second): a group goes on after it all the same. A test shortens it.
var upkeepStarve = 5 * time.Second

// upkeepTurnSpan is how long a turn the upkeep takes on an active owner (upkeepStarve) lasts: one
// group's reading ahead and its write.
const upkeepTurnSpan = time.Second

// awaitOwnerIdle waits until the owner has not acted for ownerIdle, looking again in small
// sleeps, until ctx ends: the upkeep is housekeeping, and none of it runs while the owner works,
// but for one group every upkeepStarve, so an owner who never stops acting never starves it.
func (s *Store) awaitOwnerIdle(ctx context.Context) error {
	c := s.clock()
	for {
		now := c.Now()
		since := now.Sub(time.Unix(0, s.ownerAt.Load()))
		if since >= ownerIdle {
			s.upkeepTurn.Store(now.UnixNano())
			s.upkeepTurning.Store(false)
			return nil
		}
		turn := s.upkeepTurn.Load()
		if turn == 0 {
			// The first wait begins the count.
			s.upkeepTurn.CompareAndSwap(0, now.UnixNano())
			turn = s.upkeepTurn.Load()
		}
		switch waited := now.Sub(time.Unix(0, turn)); {
		case waited < upkeepTurnSpan && s.upkeepTurning.Load():
			// The group whose turn this is goes on: its write after its reading ahead.
			return nil
		case waited >= upkeepStarve:
			s.upkeepTurn.Store(now.UnixNano())
			s.upkeepTurning.Store(true)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.After(min(ownerIdle-since, 50*time.Millisecond)):
		}
	}
}

// Commits is how many write transactions the store has committed since it opened: each costs a
// sync to disk, so it is the figure a batch's writes are measured by.
func (s *Store) Commits() int64 { return s.commits.Load() }

// busyTimeoutMS is how long SQLite waits for another process's lock on the database before it
// answers busy.
var busyTimeoutMS = 10_000

// OpenOptions are how the store holds its database open: how many connections, and what each
// keeps of the file in memory. The zero value is database/sql's and SQLite's own.
type OpenOptions struct {
	// Conns is the most connections the store holds open, every one kept while idle so its page
	// cache stays; 0 is no bound, two kept. No code of the store holds a connection while it takes
	// another (its tests run on one), so a bound never has readers wait on each other.
	Conns int
	// CacheKiB is each connection's page cache; 0 is SQLite's own (2 MiB).
	CacheKiB int
	// MmapBytes is how much of the file each connection reads memory-mapped; 0 is none.
	MmapBytes int64
	// Now is the clock a bulk write's groups and a group of bodies are timed by; nil is time.Now.
	// A test whose outcome must not hang on a busy machine's pace stops it.
	Now func() time.Time
	// FirstPage is how many rows of a list the owner sees first (FirstPageRows); 0 is the usual
	// FirstPage. A test sets it small so a few messages cross the line.
	FirstPage int
	// BulkPage is how many rows one read of a rest gives (BulkPageRows), and so how many ids go into
	// one statement; 0 is the usual. A test sets it small so a few messages cross the limit.
	BulkPage int
	// OwnerClock is the clock the upkeep's wait on the owner reads and sleeps by; nil is the
	// system's. A test moves one by hand.
	OwnerClock OwnerClock
}

// IsZero is whether o sets nothing: every field its zero value.
func (o OpenOptions) IsZero() bool {
	return o.Conns == 0 && o.CacheKiB == 0 && o.MmapBytes == 0 && o.Now == nil && o.FirstPage == 0 && o.BulkPage == 0 && o.OwnerClock == nil
}

// Open opens or creates the database at path, in WAL mode with foreign keys on, and applies the
// migrations it has not had yet, in order.
func Open(path string) (*Store, error) {
	return OpenDriver(path, "sqlite")
}

// OpenWith is Open with its connections held as o says.
func OpenWith(path string, o OpenOptions) (*Store, error) {
	return openWith(path, "sqlite", o)
}

// OpenDriver is Open through the database/sql driver registered as driver, which must be SQLite's
// own ("sqlite") or one wrapping it: a test opens a store through a driver that records its
// statements.
func OpenDriver(path, driver string) (*Store, error) {
	return openWith(path, driver, OpenOptions{})
}

// OpenDriverWith is OpenDriver with o: a test that records a store's statements and sets its pages
// small.
func OpenDriverWith(path, driver string, o OpenOptions) (*Store, error) {
	return openWith(path, driver, o)
}

// openDB opens the pool of the store's connections, held as its options say.
func (s *Store) openDB() (*sql.DB, error) {
	named, err := sql.Open(s.driver, s.dsn)
	if err != nil {
		return nil, err
	}
	drv := named.Driver()
	_ = named.Close()
	db := sql.OpenDB(gatedConnector{driver: drv, dsn: s.dsn, suspended: &s.suspended})
	s.owner = db
	if s.pool.Conns > 1 {
		// The owner's reads have a pool of their own, as large as the engine's: what they read never
		// waits for the engine's own readers, nor queues behind another of their own.
		db.SetMaxOpenConns(s.pool.Conns - 1)
		s.owner = sql.OpenDB(gatedConnector{driver: drv, dsn: s.dsn, suspended: &s.suspended})
		s.owner.SetMaxOpenConns(s.pool.Conns - 1)
		s.owner.SetMaxIdleConns(s.idleConns())
	} else if s.pool.Conns > 0 {
		db.SetMaxOpenConns(s.pool.Conns)
	}
	db.SetMaxIdleConns(s.idleConns())
	s.writer = sql.OpenDB(gatedConnector{driver: drv, dsn: s.dsn, suspended: &s.suspended})
	s.writer.SetMaxOpenConns(writerConns)
	s.writer.SetMaxIdleConns(writerIdle)
	return db, nil
}

// readDB is the pool a read of ctx goes through: the owner's own pool for the owner's reads
// (model.IsOwnersRead), the shared pool for every other.
func (s *Store) readDB(ctx context.Context) *sql.DB {
	if model.IsOwnersRead(ctx) {
		return s.owner
	}
	return s.db
}

// readPools are the store's read pools, one when the owner's is the shared one.
func (s *Store) readPools() []*sql.DB {
	if s.owner == s.db {
		return []*sql.DB{s.db}
	}
	return []*sql.DB{s.db, s.owner}
}

// writerConns is the most connections the writes hold (one write at a time through the gate, and
// a checkpoint beside it); writerIdle how many of them are kept while idle.
const (
	writerConns = 2
	writerIdle  = 1
)

// idleConns is how many connections the store keeps open while idle: every one of a bound pool,
// else database/sql's own two.
func (s *Store) idleConns() int {
	if s.pool.Conns > 1 {
		return s.pool.Conns - 1
	}
	if s.pool.Conns > 0 {
		return s.pool.Conns
	}
	return 2
}

// ErrSuspended is a use of the store while it is suspended (between Suspend and Resume).
var ErrSuspended = errors.New("store: suspended")

// gatedConnector opens the store's connections through its driver, none while it is suspended.
type gatedConnector struct {
	driver    driver.Driver
	dsn       string
	suspended *atomic.Bool
}

func (c gatedConnector) Connect(context.Context) (driver.Conn, error) {
	if c.suspended.Load() {
		return nil, ErrSuspended
	}
	return c.driver.Open(c.dsn)
}

func (c gatedConnector) Driver() driver.Driver { return c.driver }

// openWith opens the store at path through driver with its connections held as o says.
func openWith(path, driver string, o OpenOptions) (*Store, error) {
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() +
		"?_pragma=busy_timeout(" + strconv.Itoa(busyTimeoutMS) + ")&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=secure_delete(1)" +
		// No checkpoint inside a commit: the store's own runs after the write gate is let go (leave).
		"&_pragma=wal_autocheckpoint(0)"
	if o.CacheKiB > 0 {
		dsn += "&_pragma=cache_size(-" + strconv.Itoa(o.CacheKiB) + ")"
	}
	if o.MmapBytes > 0 {
		dsn += "&_pragma=mmap_size(" + strconv.FormatInt(o.MmapBytes, 10) + ")"
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	s := &Store{dsn: dsn, driver: driver, pool: o, wake: make(chan struct{}, 1), ownerClock: o.OwnerClock, searchRare: searchRare, searchShort: shortWord,
		moveSlice: groupSlice, moveBytes: moveBytes, compactSlice: compactSlice, checkpointEvery: checkpointEvery, statsFirst: statsFirst, lowSpaceWait: lowSpaceWait, path: path, walLimit: walLimit, now: now}
	db, err := s.openDB()
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	s.db = db
	s.newSizer = func() *groupSizer { return newGroupSizer(now) }
	// A fresh database turned to WAL by two processes at once answers busy without waiting;
	// another try a moment later finds it settled.
	for attempt := 1; ; attempt++ {
		err = s.migrate()
		if err == nil {
			err = s.fillNameKeys(context.Background())
		}
		if err == nil {
			return s, nil
		}
		var se *sqlite.Error
		if !errors.As(err, &se) || se.Code()&0xff != sqlite3.SQLITE_BUSY || attempt == 20 {
			_ = s.Close()
			return nil, err
		}
		time.Sleep(time.Duration(attempt) * 20 * time.Millisecond)
	}
}

// lowSpaceWait is how long the upkeep waits before it looks again at a disk short of room.
const lowSpaceWait = 30 * time.Second

// Close closes the database. It brings no statistics up to date: reading an index holds the
// store for seconds on a large mailbox, and the upkeep keeps them (keepStatistics).
func (s *Store) Close() error {
	errs := []error{s.writer.Close()}
	for _, db := range s.readPools() {
		errs = append(errs, db.Close())
	}
	return errors.Join(errs...)
}

// ErrInUse is a store suspended while a connection stayed in use past its wait: closed all the
// same, its file may stay open until that use ends.
var ErrInUse = errors.New("store: a connection was still in use when suspended")

// suspendWait is how long Suspend waits for the connections in use to be done when its ctx has no
// deadline.
var suspendWait = 5 * time.Second

// suspendDeadline is when a suspension stops waiting for the connections in use: ctx's deadline,
// else suspendWait from now.
func suspendDeadline(ctx context.Context) time.Time {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline
	}
	return time.Now().Add(suspendWait)
}

// Suspend closes every connection to the database, so the process holds no file of it (iOS ends
// an app suspended with a lock on a shared file), until Resume. Nothing may use the store between
// the two; a use that does gets an error, never a crash. A connection in use is waited for until
// ctx's deadline (suspendWait without one) or until it is cancelled. Suspending twice is harmless.
func (s *Store) Suspend(ctx context.Context) error {
	if !s.suspended.CompareAndSwap(false, true) {
		return nil
	}
	s.idleLooks.Store(0)
	// No connection opens from now on, the idle ones close now and each in use as it is let go.
	pools := append(s.readPools(), s.writer)
	for _, db := range pools {
		db.SetMaxIdleConns(0)
	}
	deadline := suspendDeadline(ctx)
	busy := false
	for _, db := range pools {
		busy = s.waitIdle(ctx, db, max(time.Until(deadline), 0)) || busy
	}
	if busy {
		return ErrInUse
	}
	return nil
}

// waitIdle waits until no connection of db is in use, for at most d or until ctx ends; it answers
// whether one still was.
func (s *Store) waitIdle(ctx context.Context, db *sql.DB, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		s.idleLooks.Add(1)
		if db.Stats().InUse == 0 {
			return false
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Resume opens the database again as Open did, after Suspend; without one it does nothing.
func (s *Store) Resume() error {
	if !s.suspended.Load() {
		return nil
	}
	s.suspended.Store(false)
	s.setIdle()
	for _, db := range s.readPools() {
		if err := db.Ping(); err != nil {
			s.suspended.Store(true)
			for _, db := range append(s.readPools(), s.writer) {
				db.SetMaxIdleConns(0)
			}
			return fmt.Errorf("store: resume: %w", err)
		}
	}
	return nil
}

// setIdle sets how many connections each pool keeps while idle.
func (s *Store) setIdle() {
	s.db.SetMaxIdleConns(s.idleConns())
	if s.owner != s.db {
		s.owner.SetMaxIdleConns(s.idleConns())
	}
	s.writer.SetMaxIdleConns(writerIdle)
}

// OpenSmall is Open with SQLite's page cache held to cacheKiB on each connection, for a process
// with little memory to spend (the phone's notification extension).
func OpenSmall(path string, cacheKiB int) (*Store, error) {
	return openWith(path, "sqlite", OpenOptions{CacheKiB: max(cacheKiB, 1)})
}
