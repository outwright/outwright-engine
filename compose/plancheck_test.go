// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/compose/storegen"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"

	// SQLite's own driver, which the recording driver wraps.
	_ "modernc.org/sqlite"
)

// planExempt are the store methods whose reads are known not to be a page yet, each with the
// task of the work under way that makes them one. A method here is reported, not failed; one
// here that no longer fails is a failure, so the list only shrinks.
var planExempt = map[string]string{}

// expectedFailures are the errors a read command answers in the harness for a reason of the
// harness's own, by command and code: a combination of params the command refuses (resolve_failed),
// or what the generated store or the open build has none of. Any other error fails the check: a
// read that errors is not checked by its plan.
var expectedFailures = map[string]map[string]string{
	"*":                   {"resolve_failed": "a combination of params the command refuses"},
	"mail.read":           {"sign_in_needed": "a conversation read whole asks the server for the bodies not held"},
	"calendar.invitation": {"not_found": "the generated mail carries no invitation"},
	"setup.items":         {"": "the open build makes no setup"},
}

// expectedFailure is whether err is one the harness expects of command name (expectedFailures).
func expectedFailure(name string, err error) bool {
	code := ""
	var f *commands.Failure
	if errors.As(err, &f) {
		code = f.Code
	}
	_, any := expectedFailures["*"][code]
	_, own := expectedFailures[name][code]
	return any || own
}

// recordedDriver is the driver name the plan check opens its store through.
const recordedDriver = "sqlite-recorded"

// statement is one read the store ran: its text, the arguments it was first run with and the
// store method that ran it.
type statement struct {
	query  string
	args   []driver.NamedValue
	method string
}

// recorder keeps every SELECT and WITH the store runs while on, once per text and method.
type recorder struct {
	mu   sync.Mutex
	on   bool
	seen map[string]bool
	list []statement
	// ran counts every read run while on, each time it runs.
	ran int
}

var recording = &recorder{seen: map[string]bool{}}

// ownRecorders are recorders of their own for the stores opened through a DSN with the key as its
// prefix, so checks on copies of a store record side by side; any other store is noted by
// recording.
var ownRecorders sync.Map

// recorderOf is the recorder of the store opened through dsn.
func recorderOf(dsn string) *recorder {
	r := recording
	ownRecorders.Range(func(k, v any) bool {
		prefix, _ := k.(string)
		own, ok := v.(*recorder)
		if ok && prefix != "" && strings.HasPrefix(dsn, prefix) {
			r = own
			return false
		}
		return true
	})
	return r
}

// recordingOwn is a recorder of the store at path's own, until the test ends: the store is opened
// after, by the store's DSN ("file:" and its path escaped, then its pragmas).
func recordingOwn(t testing.TB, path string) *recorder {
	t.Helper()
	r := &recorder{seen: map[string]bool{}}
	key := "file:" + (&url.URL{Path: path}).EscapedPath() + "?"
	ownRecorders.Store(key, r)
	t.Cleanup(func() { ownRecorders.Delete(key) })
	return r
}

var registerRecorded sync.Once

// recordedDriverRegistered registers the recording driver, around SQLite's own, once.
func recordedDriverRegistered(t testing.TB) {
	t.Helper()
	registerRecorded.Do(func() {
		db, err := sql.Open("sqlite", "file::memory:")
		if err != nil {
			t.Fatal(err)
		}
		inner := db.Driver()
		_ = db.Close()
		sql.Register(recordedDriver, recordingDriver{inner: inner})
	})
}

// start begins recording, afresh.
func (r *recorder) start() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.on, r.seen, r.list, r.ran = true, map[string]bool{}, nil, 0
}

// runs is how many reads ran since start, each time it ran.
func (r *recorder) runs() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ran
}

// stop ends recording and answers what was recorded.
func (r *recorder) stop() []statement {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.on = false
	return slices.Clone(r.list)
}

func (r *recorder) note(query string, args []driver.NamedValue) {
	head := strings.ToUpper(strings.TrimSpace(query))
	if !strings.HasPrefix(head, "SELECT") && !strings.HasPrefix(head, "WITH") {
		return
	}
	method := storeMethod()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.on {
		r.ran++
	}
	if !r.on || r.seen[method+"\x00"+query] {
		return
	}
	r.seen[method+"\x00"+query] = true
	r.list = append(r.list, statement{query: query, args: slices.Clone(args), method: method})
}

// storeMethod is the store's exported method the running statement was called through: the
// outermost (*Store) method on the stack whose name is exported.
func storeMethod() string {
	pcs := make([]uintptr, 64)
	n := runtime.Callers(3, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	const prefix = "github.com/outwright/outwright-engine/store.(*Store)."
	method := "?"
	for {
		f, more := frames.Next()
		if rest, ok := strings.CutPrefix(f.Function, prefix); ok {
			name, _, _ := strings.Cut(rest, ".")
			if name != "" && name[0] >= 'A' && name[0] <= 'Z' {
				method = name
			}
		}
		if !more {
			return method
		}
	}
}

// recordingDriver is SQLite's driver with every read noted by the recorder.
type recordingDriver struct{ inner driver.Driver }

func (d recordingDriver) Open(name string) (driver.Conn, error) {
	c, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return recordingConn{Conn: c, rec: recorderOf(name)}, nil
}

// recordingConn passes everything to SQLite's connection, noting each query first in rec.
type recordingConn struct {
	driver.Conn
	rec *recorder
}

func (c recordingConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	b, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("recording: no BeginTx")
	}
	return b.BeginTx(ctx, opts)
}

func (c recordingConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.rec.note(query, nil)
	p, ok := c.Conn.(driver.ConnPrepareContext)
	if !ok {
		return c.Prepare(query)
	}
	return p.PrepareContext(ctx, query)
}

func (c recordingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	return e.ExecContext(ctx, query, args)
}

func (c recordingConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.rec.note(query, args)
	q, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rows, err := q.QueryContext(ctx, query, args)
	if err != nil || !counting.on(ctx) {
		return rows, err
	}
	return &countedRows{Rows: rows, query: query}, nil
}

// counting is the most rows one statement answered while a call ran, the call's own statements
// only: those run with a context that can end, so not the work a call leaves behind it, which runs
// on its context without its end (context.WithoutCancel), nor the rest of a change to many
// messages, which the coordinator ends at a pause (store.OwnersRest).
var counting = &rowCounter{}

type rowCounter struct {
	mu      sync.Mutex
	active  bool
	most    int
	mostFor string
}

func (r *rowCounter) start() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active, r.most, r.mostFor = true, 0, ""
}

// stop ends the count and answers the most rows one statement answered, and that statement.
func (r *rowCounter) stop() (int, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.active = false
	return r.most, r.mostFor
}

func (r *rowCounter) on(ctx context.Context) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active && ctx.Done() != nil && !store.IsOwnersRest(ctx)
}

func (r *rowCounter) answered(query string, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active && n > r.most {
		r.most, r.mostFor = n, query
	}
}

// countedRows are a statement's rows, counted as they are read.
type countedRows struct {
	driver.Rows
	query string
	n     int
}

func (r *countedRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err == nil {
		r.n++
		counting.answered(r.query, r.n)
	}
	return err
}

func (c recordingConn) Ping(ctx context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c recordingConn) ResetSession(ctx context.Context) error {
	if r, ok := c.Conn.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c recordingConn) IsValid() bool {
	if v, ok := c.Conn.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

// smallTables are the store's tables that stay small whatever the mailbox, each bounded by what
// the owner sets up (accounts and their conversations' fill, folders and theirs, calendars, books,
// subscriptions, the senders whose pictures load, the blocked senders and their queued changes and path): a scan or a sort of one is a page or a few. Every other table of ours grows
// with the mail, the calendars or the contacts.
var smallTables = map[string]bool{
	"folder": true, "account": true, "account_leaving": true, "account_off": true, "account_setting": true, "setting": true,
	"schema_migrations": true, "address_book": true, "calendar": true, "calendar_meta": true,
	"calendar_subscription": true, "picture_sender": true, "folder_refusal": true, "conversation_fill": true,
	"conversation_filled": true, "store_fill": true, "blocked_sender": true, "blocked_change": true, "block_path": true,
}

// walkedToALimit are tables that grow with the owner's own records rather than with their mail
// (contacts, events, the people mail was exchanged with): a walk of one that stops at its
// statement's LIMIT, in the order it asks for (no sort of its own), is a bounded scan, a page or a
// few of a table of thousands. The mail's tables are never read so.
var walkedToALimit = map[string]bool{"contact": true, "person": true, "person_name": true, "event": true}

// limitOutside is whether the statement has a LIMIT of its own, outside every parenthesis.
func limitOutside(query string) bool {
	upper := strings.ToUpper(query)
	depth := 0
	for i := 0; i < len(upper); i++ {
		switch upper[i] {
		case '(':
			depth++
		case ')':
			depth--
		case 'L':
			if depth == 0 && strings.HasPrefix(upper[i:], "LIMIT") && (i == 0 || !isWord(upper[i-1])) {
				return true
			}
		}
	}
	return false
}

// sorted is whether the plan sorts rows in a temporary b-tree for its ORDER BY.
func sorted(plan []planRow) bool {
	return slices.ContainsFunc(plan, func(r planRow) bool { return strings.HasPrefix(r.detail, "USE TEMP B-TREE FOR ORDER BY") })
}

// perMessage are tables of a message's own parts: searched by the message, they give that one
// message's few rows, which a sort may order.
var perMessage = map[string]bool{"message_attachment": true, "message_part": true}

// planRow is one line of EXPLAIN QUERY PLAN.
type planRow struct {
	id, parent int
	detail     string
}

var (
	scanRe     = regexp.MustCompile(`^SCAN (\S+)`)
	virtualRe  = regexp.MustCompile(`VIRTUAL TABLE INDEX (\d+):(\S*)`)
	fromRe     = regexp.MustCompile(`(?i)\b(?:FROM|JOIN)\s+([A-Za-z_][A-Za-z0-9_]*)(?:\s+(?:AS\s+)?([A-Za-z_][A-Za-z0-9_]*))?`)
	notAliases = map[string]bool{"WHERE": true, "JOIN": true, "ON": true, "LEFT": true, "INNER": true, "CROSS": true,
		"ORDER": true, "GROUP": true, "LIMIT": true, "USING": true, "NATURAL": true, "WINDOW": true, "UNION": true,
		"OUTER": true, "HAVING": true, "INDEXED": true, "NOT": true, "EXCEPT": true, "INTERSECT": true}
)

// aliases maps every name a statement reads a table by (the table's own and its alias) to the table.
func aliases(query string) map[string]string {
	out := map[string]string{}
	for _, m := range fromRe.FindAllStringSubmatch(query, -1) {
		table := strings.ToLower(m[1])
		out[table] = table
		if alias := m[2]; alias != "" && !notAliases[strings.ToUpper(alias)] {
			out[strings.ToLower(alias)] = table
		}
	}
	return out
}

// vocabTerm are the bits of an fts5vocab table's plan number that constrain its term: equal, at
// least, at most (fts5_vocab.c's FTS5_VOCAB_TERM_EQ, _GE, _LE).
const vocabTerm = 0x0100 | 0x0200 | 0x0400

// vocabularyRange is whether a scan of a virtual table is a read of a range of a search index's
// vocabulary (an fts5vocab table, *_vocab) by its terms, which a LIMIT in the statement stops: the
// vocabulary is in term order, so it reads that range's first rows and no more.
func vocabularyRange(detail, idxNum, query string) bool {
	name := strings.Fields(detail)
	n, err := strconv.Atoi(idxNum)
	return len(name) > 1 && strings.HasSuffix(name[1], "_vocab") && err == nil && n&vocabTerm != 0 &&
		strings.Contains(strings.ToUpper(query), "LIMIT")
}

// subqueryLimits are, for each subquery of the statement in parentheses that selects (a FROM's or
// an IN's), whether it has a LIMIT of its own, at its own depth: a LIMIT bounds only its own
// subquery, never the statement around it nor another. Common table expressions are named:
// ctes maps each name to whether its body has a LIMIT of its own.
func subqueryLimits(query string) (anonymous []bool, ctes map[string]bool) {
	upper := strings.ToUpper(query)
	ctes = map[string]bool{}
	type open struct {
		at      int
		selects bool
		limit   bool
	}
	var stack []open
	for i := 0; i < len(upper); i++ {
		switch {
		case upper[i] == '(':
			rest := strings.TrimLeft(upper[i+1:], " \t\n")
			stack = append(stack, open{at: i, selects: strings.HasPrefix(rest, "SELECT") || strings.HasPrefix(rest, "WITH")})
		case upper[i] == ')' && len(stack) > 0:
			o := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if !o.selects {
				continue
			}
			before := strings.TrimRight(upper[:o.at], " \t\n")
			if strings.HasSuffix(before, " AS") {
				name := strings.Fields(strings.TrimSuffix(before, " AS"))
				if len(name) > 0 {
					ctes[strings.ToLower(strings.Trim(name[len(name)-1], ","))] = o.limit
					continue
				}
			}
			anonymous = append(anonymous, o.limit)
		case upper[i] == 'L' && len(stack) > 0 && strings.HasPrefix(upper[i:], "LIMIT") && (i == 0 || !isWord(upper[i-1])):
			stack[len(stack)-1].limit = true
		}
	}
	return anonymous, ctes
}

func isWord(b byte) bool { return b == '_' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' }

// listedRe is a column compared with a list of values given: IN (?, ?, …), or the values of a
// JSON list given, IN (SELECT value FROM json_each(?)).
var listedRe = regexp.MustCompile(`(?i)(?:\b([A-Za-z_][A-Za-z0-9_]*)\.)?\b([A-Za-z_][A-Za-z0-9_]*)\s+IN\s*\(\s*(?:\?(?:\s*,\s*\?)*|SELECT\s+value\s+FROM\s+json_each\(\s*\?\d*\s*\))\s*\)`)

// searchKeyRe is the constraint of a SEARCH: its columns compared, (a=? AND b>?).
var searchKeyRe = regexp.MustCompile(`\(([^()]*)\)\s*$`)

// listed is whether a SEARCH row reads its table by a column the statement lists values of
// (IN (?, …)): it gives at most as many rows as the list, the values the caller gave.
func listed(query, detail string, names map[string]string) bool {
	fields := strings.Fields(detail)
	if len(fields) < 2 {
		return false
	}
	name := strings.ToLower(fields[1])
	key := searchKeyRe.FindStringSubmatch(detail)
	if key == nil {
		return false
	}
	for _, constraint := range strings.Split(key[1], " AND ") {
		column, _, ok := strings.Cut(constraint, "=")
		if !ok {
			continue
		}
		column = strings.ToLower(strings.TrimSpace(column))
		for _, m := range listedRe.FindAllStringSubmatch(query, -1) {
			table, col := strings.ToLower(m[1]), strings.ToLower(m[2])
			if table != "" && table != name && names[table] != names[name] {
				continue
			}
			if col == column || column == "rowid" && col == "id" {
				return true
			}
		}
	}
	return false
}

// planFaults are what makes a statement's plan more than a page, by the plan's Global
// Constraints: a scan of a table of ours that grows, a scan of a virtual table without MATCH, a
// correlated subquery, a sort in a temporary b-tree of rows that are not a page or ids given.
func planFaults(query string, plan []planRow, tables map[string]bool) []string {
	names := aliases(query)
	var faults []string
	for _, row := range plan {
		d := row.detail
		switch {
		case strings.HasPrefix(d, "SCAN json_each ") || strings.HasPrefix(d, "SCAN json_each("):
			// The values of a list the caller gave, as JSON.
		case strings.HasPrefix(d, "SCAN ") && strings.Contains(d, "VIRTUAL TABLE"):
			idx := virtualRe.FindStringSubmatch(d)
			if idx == nil || !strings.ContainsAny(idx[2], "M=") && !vocabularyRange(d, idx[1], query) {
				faults = append(faults, d)
			}
		case strings.HasPrefix(d, "SCAN "):
			m := scanRe.FindStringSubmatch(d)
			if m == nil {
				continue
			}
			table := names[strings.ToLower(m[1])]
			if table == "" && tables[strings.ToLower(m[1])] {
				table = strings.ToLower(m[1])
			}
			if table != "" && tables[table] && !smallTables[table] &&
				!(walkedToALimit[table] && limitOutside(query) && !sorted(plan)) {
				faults = append(faults, d)
			}
		case strings.HasPrefix(d, "CORRELATED "):
			faults = append(faults, d)
		case strings.HasPrefix(d, "USE TEMP B-TREE"):
			if sortsBounded(query, plan, row, tables, names) {
				continue
			}
			faults = append(faults, d)
		}
	}
	return faults
}

// sortsBounded is whether a temporary b-tree sorts only bounded rows: rows read from subqueries
// that stop (each with a LIMIT of its own), from small tables, by values the caller listed
// (IN (?, …)), or from one message's own parts searched by the message.
func sortsBounded(query string, plan []planRow, sort planRow, tables map[string]bool, names map[string]string) bool {
	anonymous, ctes := subqueryLimits(query)
	sources := 0
	for _, row := range plan {
		if row.parent != sort.parent || row.id == sort.id {
			continue
		}
		d := row.detail
		search := strings.HasPrefix(d, "SEARCH ")
		if !search && !strings.HasPrefix(d, "SCAN ") {
			continue
		}
		sources++
		name := strings.ToLower(strings.Fields(d)[1])
		table := names[name]
		if table == "" && tables[name] {
			table = name
		}
		limited, cte := ctes[name]
		switch {
		case cte && limited:
			// A common table expression that stops.
		case table == "" && !cte && strings.HasPrefix(name, "(subquery") && len(anonymous) > 0 && !slices.Contains(anonymous, false):
			// A subquery's rows, every subquery stopping.
		case smallTables[table]:
		case perMessage[table] && search:
		case search && listed(query, d, names):
		default:
			return false
		}
	}
	return sources > 0
}

// planner explains statements on a connection of its own to the store's file.
type planner struct {
	db     *sql.DB
	tables map[string]bool
}

func openPlanner(t testing.TB, path string) *planner {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	// A search checks a group of messages by their own words in a scratch index of the
	// connection's own, which the planner's one connection holds too.
	for _, scratch := range []string{store.ScratchSearchAttach, store.ScratchSearchIndex} {
		if _, err := db.Exec(scratch); err != nil {
			t.Fatal(err)
		}
	}
	p := &planner{db: db, tables: map[string]bool{}}
	rows, err := db.Query(`SELECT name FROM sqlite_schema WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		p.tables[strings.ToLower(name)] = true
	}
	return p
}

func (p *planner) explain(s statement) ([]planRow, error) {
	args := make([]any, 0, len(s.args))
	for _, a := range s.args {
		if a.Name != "" {
			args = append(args, sql.Named(a.Name, a.Value))
		} else {
			args = append(args, a.Value)
		}
	}
	rows, err := p.db.Query("EXPLAIN QUERY PLAN "+s.query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []planRow
	for rows.Next() {
		var r planRow
		var unused int
		if err := rows.Scan(&r.id, &r.parent, &unused, &r.detail); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// withoutStatistics drops what ANALYZE kept, so the planner plans as on a store never analysed.
func (p *planner) withoutStatistics(t testing.TB) {
	t.Helper()
	if p.tables["sqlite_stat1"] {
		if _, err := p.db.Exec(`DELETE FROM sqlite_stat1`); err != nil {
			t.Fatal(err)
		}
		if _, err := p.db.Exec(`ANALYZE sqlite_schema`); err != nil {
			t.Fatal(err)
		}
	}
}

// withStatistics runs PRAGMA optimize over every table, as the store will after large changes.
func (p *planner) withStatistics(t testing.TB) {
	t.Helper()
	if _, err := p.db.Exec(`PRAGMA optimize=0x10002`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := p.db.QueryRow(`SELECT COUNT(*) FROM sqlite_schema WHERE name = 'sqlite_stat1'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		if _, err := p.db.Exec(`ANALYZE`); err != nil {
			t.Fatal(err)
		}
	}
}

// badPlan is a statement whose plan is more than a page.
type badPlan struct {
	method, query, why, stats string
}

func (p *planner) check(statements []statement, stats string) []badPlan {
	var out []badPlan
	for _, s := range statements {
		plan, err := p.explain(s)
		if err != nil {
			out = append(out, badPlan{method: s.method, query: s.query, why: "cannot be explained: " + err.Error(), stats: stats})
			continue
		}
		for _, why := range planFaults(s.query, plan, p.tables) {
			out = append(out, badPlan{method: s.method, query: s.query, why: why, stats: stats})
		}
	}
	return out
}

// keptGenerated is the most messages a generated store holds to be kept in memory for the tests
// after the one that generated it; a larger one (the speed tests') is generated each time.
const keptGenerated = 10_000

// generation is a store generated once in this run: its files' bytes by suffix ("", "-wal",
// "-shm"), or the error that stopped it.
type generation struct {
	once  sync.Once
	files map[string][]byte
	err   error
}

// generations are the stores generated in this run, by their Options: the same Options make the
// same mail (storegen), so each is generated once and every test after is given its own copy.
var (
	generationsMu sync.Mutex
	generations   = map[storegen.Options]*generation{}
)

// generatedStore is a store generated with o into a directory of the test's, closed again: the
// test's own files, which it may change as it likes.
func generatedStore(t testing.TB, o storegen.Options) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outwright.db")
	if o.Messages > keptGenerated {
		if err := generateInto(path, o); err != nil {
			t.Fatal(err)
		}
		return path
	}
	generationsMu.Lock()
	g := generations[o]
	if g == nil {
		g = &generation{}
		generations[o] = g
	}
	generationsMu.Unlock()
	first := false
	g.once.Do(func() {
		first = true
		if g.err = generateInto(path, o); g.err != nil {
			return
		}
		g.files = map[string][]byte{}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			b, err := os.ReadFile(path + suffix)
			if errors.Is(err, os.ErrNotExist) && suffix != "" {
				continue
			}
			if err != nil {
				g.err = err
				return
			}
			g.files[suffix] = b
		}
	})
	if g.err != nil {
		t.Fatalf("generating the store: %v", g.err)
	}
	if first {
		return path
	}
	for suffix, b := range g.files {
		if err := os.WriteFile(path+suffix, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// generateInto generates the store o says at path, closed again.
func generateInto(path string, o storegen.Options) error {
	db, err := store.Open(path)
	if err != nil {
		return err
	}
	if err := storegen.Generate(context.Background(), db, o); err != nil {
		_ = db.Close()
		return err
	}
	return db.Close()
}

// TestEveryReadPlanIsAPage runs every read command with every combination of its choices, a
// folder or none, a further page or none and Focused on and off, on a generated store, and
// checks every statement the store ran by its plan, without statistics and with them.
//
// It runs on the build that ships, whose store has a sealer (with a few messages kept encrypted,
// found by their fingerprints), and on the open build's, which has none.
func TestEveryReadPlanIsAPage(t *testing.T) {
	if raceDetector {
		t.Skip("the plans are the same under the race detector, and nothing here runs at once")
	}
	recordedDriverRegistered(t)
	path := generatedStore(t, storegen.Options{Seed: 7, Messages: 2500, Accounts: 3, BodiesShare: 0.3})
	// Each build checks a copy of its own with a recorder of its own, so the two run side by side.
	t.Run("sealed", func(t *testing.T) {
		t.Parallel()
		everyReadPlanIsAPage(t, path, testSealer{})
	})
	t.Run("open", func(t *testing.T) {
		t.Parallel()
		everyReadPlanIsAPage(t, path, nil)
	})
}

// keptEncrypted keeps a few of the Inbox's messages encrypted, as decrypted mail is kept, their
// words (the searches' among them) held only as fingerprints. The message the commands read and
// the one with an attachment are always among them, so their reads are checked kept encrypted.
// Each keeps the body it has (one without a body is given a message of its own), so the commands
// still answer: a forward needs its original's text, a file the part it names.
func keptEncrypted(t *testing.T, h *harness, ids sampleIDs) {
	t.Helper()
	ctx := context.Background()
	kept := slices.Clone(ids.messages[:min(len(ids.messages), 20)])
	for _, id := range []model.MessageID{ids.held, ids.attachment} {
		if !slices.Contains(kept, id) {
			kept = append(kept, id)
		}
	}
	for _, id := range kept {
		raw, err := h.db.Body(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) == 0 {
			raw = []byte("From: a@example.org\r\nTo: owner@example.org\r\nSubject: Inner meeting\r\n\r\nThe meeting of the budget.\r\n")
		}
		if err := h.db.SetBody(ctx, id, raw, store.BodyFacts{Read: true, Protected: true, Decrypted: true,
			Subject: "Inner meeting", Preview: "The meeting of the budget", IndexText: "the meeting budget for spring"}); err != nil {
			t.Fatal(err)
		}
	}
}

func everyReadPlanIsAPage(t *testing.T, path string, sealer store.Sealer) {
	copied := copyStore(t, path)
	rec := recordingOwn(t, copied)
	h := openHarnessSealed(t, copied, recordedDriver, sealer)
	ids := h.ids(t)
	ctx := context.Background()
	if sealer != nil {
		keptEncrypted(t, h, ids)
	}
	h.withAttachedMessage(t, &ids)

	rec.start()
	ran := map[string]int{}
	for _, focused := range []bool{true, false} {
		if err := h.db.SetFocused(ctx, focused); err != nil {
			t.Fatal(err)
		}
		for _, name := range h.readCommands() {
			calls, why := h.calls(name, ids)
			if why != "" {
				t.Logf("%s: not run, %s", name, why)
				continue
			}
			for _, params := range calls {
				for cursor, page := "", 0; page < 2; page++ {
					// A bound on a hung call only: this checks plans, not speed (test-perf does).
					res, err := h.run(wait.Context(t), name, params, cursor)
					if err != nil {
						if !expectedFailure(name, err) {
							t.Errorf("%s %v failed, so its reads are not checked: %v", name, params, err)
						}
						break
					}
					ran[name]++
					if res.Next == "" {
						break
					}
					cursor = res.Next
				}
			}
		}
	}
	statements := rec.stop()
	for _, must := range []string{"mail.list", "mail.read", "mail.thread", "mail.search", "mail.rows", "mail.unread_count", "mail.folders", "mail.people"} {
		if ran[must] == 0 {
			t.Errorf("%s never answered", must)
		}
	}
	if len(statements) < 20 {
		t.Fatalf("only %d statements were recorded", len(statements))
	}

	p := openPlanner(t, h.path)
	p.withoutStatistics(t)
	faults := p.check(statements, "without statistics")
	p.withStatistics(t)
	faults = append(faults, p.check(statements, "with statistics")...)

	byMethod := map[string][]badPlan{}
	for _, f := range faults {
		byMethod[f.method] = append(byMethod[f.method], f)
	}
	methods := make([]string, 0, len(byMethod))
	for m := range byMethod {
		methods = append(methods, m)
	}
	slices.Sort(methods)
	for _, m := range methods {
		var b strings.Builder
		for _, f := range byMethod[m] {
			fmt.Fprintf(&b, "\n    %s (%s): %s", f.why, f.stats, oneLine(f.query))
		}
		if task, exempt := planExempt[m]; exempt {
			t.Logf("exempt until %s: %s:%s", task, m, b.String())
			continue
		}
		t.Errorf("%s reads more than a page:%s", m, b.String())
	}
	for m, task := range planExempt {
		if _, still := byMethod[m]; !still {
			t.Errorf("%s is exempt until %s but every read of it is a page now: take it off planExempt", m, task)
		}
	}
}

// oneLine is a statement on one line, shortened, for the report.
func oneLine(query string) string {
	s := strings.Join(strings.Fields(query), " ")
	if len(s) > 240 {
		s = s[:240] + "…"
	}
	return s
}

// The checker's exemptions are narrow: a LIMIT bounds only its own subquery, and a list of values
// given bounds only a sort its own SEARCH feeds.
func TestThePlanCheckerExemptsOnlyWhatIsBounded(t *testing.T) {
	tables := map[string]bool{"message": true, "folder": true}
	sortOf := func(source string) []planRow {
		return []planRow{{id: 2, parent: 0, detail: source}, {id: 9, parent: 0, detail: "USE TEMP B-TREE FOR ORDER BY"}}
	}
	for _, c := range []struct {
		query, source string
		fault         bool
	}{
		{"SELECT id FROM (SELECT id FROM message LIMIT 5) ORDER BY id", "SCAN (subquery-1)", false},
		{"SELECT id FROM (SELECT id FROM message) WHERE id IN (SELECT id FROM folder LIMIT 5) ORDER BY id", "SCAN (subquery-1)", true},
		{"WITH a AS (SELECT id FROM message LIMIT 5) SELECT id FROM a ORDER BY id", "SCAN a", false},
		{"WITH a AS (SELECT id FROM message), b AS (SELECT id FROM folder LIMIT 5) SELECT id FROM a ORDER BY id", "SCAN a", true},
		{"SELECT id FROM message m WHERE m.id IN (?,?,?) ORDER BY date", "SEARCH m USING INTEGER PRIMARY KEY (rowid=?)", false},
		{"SELECT id FROM message m WHERE m.folder = ? AND m.account IN (?,?) ORDER BY date", "SEARCH m USING INDEX message_folder (folder=?)", true},
		{"SELECT thread FROM message WHERE account = ? AND thread IN (?,?) GROUP BY thread", "SEARCH message USING INDEX message_thread (account=? AND thread=?)", false},
		{"SELECT id FROM message m WHERE m.id IN (SELECT value FROM json_each(?)) ORDER BY date", "SEARCH m USING INTEGER PRIMARY KEY (rowid=?)", false},
	} {
		faults := planFaults(c.query, sortOf(c.source), tables)
		if got := len(faults) > 0; got != c.fault {
			t.Errorf("%s with %s: faults %v, want a fault %v", c.query, c.source, faults, c.fault)
		}
	}
}
