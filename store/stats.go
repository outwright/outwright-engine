// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/model"
)

// SQLite's statistics, kept without holding the store: SQLite's own ANALYZE reads a whole index
// while it holds the write lock (with analysis_limit too: measured on 250,000 messages, 100 ms
// to 2.5 s an index, cold), so the upkeep reads each index itself, in its order, on a read
// connection outside the write gate, and writes the figure ANALYZE would have written
// (sqlite_stat1: its rows, and for each leading run of its columns the rows that share one, on
// average) in a group of its own, one index per group. The connections then held are let go, so
// the next ones plan with the new figures.

// statsFirst is the newest message's id at which SQLite's figures are first kept (a new install's
// first mail), statsGrowth the factor it grows by before they are kept again: a planner that
// knows the mailbox only as it was plans for that one. A test lowers statsFirst.
var statsFirst int64 = 1_000

const statsGrowth = 2

// fillStatistics is the figures' place in store_fill: at is the newest message's id when they
// were last kept.
const fillStatistics = "statistics"

// statisticsDue is whether the mailbox has grown enough since SQLite's figures were last kept
// (statsFirst, statsGrowth) that they are kept again; it notes when they will be due next, which
// the writes of mail look at (grew), and answers the newest message's id.
func (s *Store) statisticsDue(ctx context.Context) (bool, int64, error) {
	var newest, kept int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0),
		COALESCE((SELECT at FROM store_fill WHERE step = ?), 0) FROM message`, fillStatistics).Scan(&newest, &kept); err != nil {
		return false, 0, wrap("statistics", err)
	}
	due := nextStatistics(kept)
	s.statsDue.Store(due)
	return newest >= due, newest, nil
}

// nextStatistics is the newest message's id at which the figures kept at kept are due again.
func nextStatistics(kept int64) int64 {
	return max(statsFirst, min(kept, math.MaxInt64/statsGrowth)*statsGrowth)
}

// statisticsKept notes that the figures were kept with newest the newest message's id.
func (s *Store) statisticsKept(ctx context.Context, newest int64) error {
	err := s.writeClassRows(ctx, classUpkeep, opAnalyze, 0, func(tx execer) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO store_fill (step, at, until, cleared, done) VALUES (?, ?, 0, 1, 1)
			ON CONFLICT (step) DO UPDATE SET at = excluded.at`, fillStatistics, newest)
		return err
	})
	if err == nil {
		s.statsDue.Store(nextStatistics(newest))
	}
	return err
}

// grew asks for the upkeep when mail written makes newest the newest message's id at or past where
// SQLite's figures are due again (statisticsDue; unknown before the upkeep's first run).
func (s *Store) grew(newest model.MessageID) {
	if due := s.statsDue.Load(); due > 0 && int64(newest) >= due {
		s.wantUpkeep()
	}
}

// opAnalyze is the write gate's name of a group that keeps one index's figures.
const opAnalyze = "keep statistics"

// indexShape is what reading an index in its order takes: its table, its columns as a SELECT
// list, the same in its order, its WHERE (a partial index's, "" for none) and its name for
// INDEXED BY ("" for a table WITHOUT ROWID, read by its own key).
type indexShape struct {
	name, table   string
	cols, order   []string
	where         string
	quotedIndexed string
}

// indexShapes are the store's indexes that SQLite keeps figures of: every one but the search
// index's own and SQLite's.
func indexShapes(ctx context.Context, q execer) ([]indexShape, error) {
	// Every index, and every table WITHOUT ROWID (whose key is its index, named as the table); none
	// of a virtual table's own tables (a search index's), nor SQLite's.
	rows, err := q.QueryContext(ctx, `SELECT s.name, s.tbl_name, s.sql FROM sqlite_schema s WHERE (s.type = 'index'
		OR s.type = 'table' AND s.sql LIKE '%WITHOUT ROWID%') AND s.tbl_name NOT LIKE 'sqlite_%'
		AND NOT EXISTS (SELECT 1 FROM sqlite_schema v WHERE v.sql LIKE 'CREATE VIRTUAL TABLE%'
			AND substr(s.tbl_name, 1, length(v.name) + 1) = v.name || '_')
		ORDER BY s.tbl_name, s.name`)
	if err != nil {
		return nil, err
	}
	type raw struct {
		name, table string
		sql         sql.NullString
	}
	var list []raw
	for rows.Next() {
		var r raw
		if err := rows.Scan(&r.name, &r.table, &r.sql); err != nil {
			_ = rows.Close()
			return nil, err
		}
		list = append(list, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	var out []indexShape
	for _, r := range list {
		shape := indexShape{name: r.name, table: r.table, quotedIndexed: quoteName(r.name)}
		if r.name == r.table {
			// A table WITHOUT ROWID: its key, read in the table's own order.
			names, err := textColumn(ctx, q, `SELECT name FROM pragma_index_info(
				(SELECT name FROM pragma_index_list(?) WHERE origin = 'pk')) ORDER BY seqno`, r.table)
			if err != nil {
				return nil, err
			}
			for _, n := range names {
				shape.order = append(shape.order, quoteName(n))
			}
			shape.quotedIndexed = ""
		} else if r.sql.Valid {
			cols, where, ok := parseIndex(r.sql.String)
			if !ok {
				continue
			}
			shape.order, shape.where = cols, where
		} else {
			names, err := textColumn(ctx, q, `SELECT name FROM pragma_index_info(?) ORDER BY seqno`, r.name)
			if err != nil {
				return nil, err
			}
			for _, n := range names {
				shape.order = append(shape.order, quoteName(n))
			}
		}
		if len(shape.order) == 0 {
			continue
		}
		for _, o := range shape.order {
			shape.cols = append(shape.cols, strings.TrimSuffix(strings.TrimSuffix(o, " DESC"), " ASC"))
		}
		out = append(out, shape)
	}
	return out, nil
}

// parseIndex is the columns (each as written, its order with it) and the WHERE of a CREATE
// INDEX statement; false for one it cannot read.
func parseIndex(stmt string) (cols []string, where string, ok bool) {
	on := strings.Index(stmt, " ON ")
	if on < 0 {
		return nil, "", false
	}
	open := strings.IndexByte(stmt[on:], '(')
	if open < 0 {
		return nil, "", false
	}
	start := on + open + 1
	depth, from := 0, start
	for i := start; i < len(stmt); i++ {
		switch stmt[i] {
		case '(':
			depth++
		case ')':
			if depth == 0 {
				cols = append(cols, strings.TrimSpace(stmt[from:i]))
				rest := strings.TrimSpace(stmt[i+1:])
				if w, found := strings.CutPrefix(rest, "WHERE"); found {
					where = strings.TrimSpace(w)
				} else if rest != "" {
					return nil, "", false
				}
				return cols, where, true
			}
			depth--
		case ',':
			if depth == 0 {
				cols = append(cols, strings.TrimSpace(stmt[from:i]))
				from = i + 1
			}
		case '\'':
			// A string: up to its closing quote, a doubled one inside it.
			for i++; i < len(stmt); i++ {
				if stmt[i] != '\'' {
					continue
				}
				if i+1 < len(stmt) && stmt[i+1] == '\'' {
					i++
					continue
				}
				break
			}
		}
	}
	return nil, "", false
}

// figures reads the index in its order and answers its sqlite_stat1 figure: its rows, then for
// each leading run of its columns the rows that share one, rounded up, as ANALYZE writes it.
func figures(ctx context.Context, q execer, shape indexShape) (string, error) {
	where := ""
	if shape.where != "" {
		where = " WHERE " + shape.where
	}
	indexed := ""
	if shape.quotedIndexed != "" {
		indexed = ` INDEXED BY ` + shape.quotedIndexed
	}
	rows, err := q.QueryContext(ctx, `SELECT `+strings.Join(shape.cols, ", ")+` FROM `+quoteName(shape.table)+
		indexed+where+` ORDER BY `+strings.Join(shape.order, ", "))
	if err != nil {
		return "", err
	}
	defer rows.Close()
	k := len(shape.cols)
	var (
		n        int64
		distinct = make([]int64, k)
		prev     []any
	)
	for rows.Next() {
		row := make([]any, k)
		ptrs := make([]any, k)
		for i := range row {
			ptrs[i] = &row[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return "", err
		}
		// The first column that differs from the previous row's starts a new run of it and of
		// every longer one.
		first := 0
		if prev != nil {
			for first < k && reflect.DeepEqual(row[first], prev[first]) {
				first++
			}
		}
		for i := first; i < k; i++ {
			distinct[i]++
		}
		n, prev = n+1, row
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	figure := []string{strconv.FormatInt(n, 10)}
	for _, d := range distinct {
		// SQLite's own rounding (analyze.c): up, and 2 taken for 1 within a tenth.
		d = max(d, 1)
		avg := (n + d - 1) / d
		if avg == 2 && n*10 <= d*11 {
			avg = 1
		}
		figure = append(figure, strconv.FormatInt(avg, 10))
	}
	return strings.Join(figure, " "), nil
}

// empty is whether a figure is of an index of no rows.
func empty(figure string) bool {
	rows, _, _ := strings.Cut(figure, " ")
	return rows == "0"
}

// keepStatistics brings SQLite's figures of every index up to date, each read outside the write
// gate and written in a group of the upkeep's class of its own; then the connections held are
// let go, so the next plan with them. An index that cannot be read so keeps the figure it had.
func (s *Store) keepStatistics(ctx context.Context) error {
	shapes, err := indexShapes(ctx, s.db)
	if err != nil {
		return wrap("statistics", err)
	}
	if err := s.writeClassRows(ctx, classUpkeep, opAnalyze, 0, func(tx execer) error {
		var has int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name = 'sqlite_stat1'`).Scan(&has); err != nil || has > 0 {
			return err
		}
		// SQLite makes its table of figures with its first ANALYZE: of a table of no index, a count.
		_, err := tx.ExecContext(ctx, `ANALYZE schema_migrations`)
		return err
	}); err != nil {
		return err
	}
	for _, shape := range shapes {
		if ctx.Err() != nil {
			return nil
		}
		figure, err := figures(ctx, s.db, shape)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			continue
		}
		// A whole index of no rows is a table empty now: ANALYZE writes no figure of it (a partial
		// index's it does).
		bare := empty(figure) && shape.where == ""
		if err := s.writeClassRows(ctx, classUpkeep, opAnalyze, 0, func(tx execer) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM sqlite_stat1 WHERE tbl = ? AND idx = ?`, shape.table, shape.name); err != nil {
				return err
			}
			// So a table empty now (the queue of changes) is planned by SQLite's own guess once it
			// fills, never as empty.
			if bare {
				return nil
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO sqlite_stat1 (tbl, idx, stat) VALUES (?, ?, ?)`, shape.table, shape.name, figure)
			return err
		}); err != nil {
			return err
		}
	}
	s.renewConnections()
	return nil
}

// renewConnections lets the idle connections go, so the next ones load what changed beside the
// schema (SQLite's figures).
func (s *Store) renewConnections() {
	s.db.SetMaxIdleConns(0)
	idle := 2 // database/sql's own
	if s.pool.Conns > 0 {
		idle = s.pool.Conns
	}
	s.db.SetMaxIdleConns(idle)
}
