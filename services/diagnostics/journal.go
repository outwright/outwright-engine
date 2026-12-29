// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package diagnostics

import (
	"context"
	"log/slog"
	"runtime"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/fault"
	"github.com/outwright/outwright-engine/store"
)

const (
	// Kept is how long an entry is kept.
	Kept = 7 * 24 * time.Hour
	// MaxEntries is the most entries kept: the newest.
	MaxEntries = 5_000
	// Repeat is how long a sync failing the same as the last one noted for its account and area
	// waits before it is noted again, so a watch that keeps failing (a retry a minute) does not
	// push everything else out.
	Repeat = 15 * time.Minute
	// writeTime is the longest a write of the journal to the store may take.
	writeTime = 10 * time.Second
	// maxCode is the longest code or area kept; anything longer is no code.
	maxCode = 100
)

// AreaSend is the area of a send's entry; a sync's is its kind ("mail", "calendar", "contacts").
const AreaSend = "send"

// AreaMail is the area of a mail sync's entry.
const AreaMail = "mail"

// AreaPush is the area of a push's entry: what the notification extension found for it.
const AreaPush = "push"

// unknownCode is what a note that is not a code is kept as: its text never is.
const unknownCode = "unknown"

// Entry is one entry of the journal: a sync or a send of an account, by its failure's code (""
// when it worked), and how that failure stands (Class, as the failure itself said when it was
// noted).
type Entry struct {
	ID      int64
	Time    time.Time
	Account model.AccountID
	Area    string
	Code    string
	Class   model.FailureClass
	// Repeats counts the same failures after it that were not kept as entries of their own (Repeat).
	Repeats int
}

// Config is what a Journal works with.
type Config struct {
	Store *store.Store
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Version and System are the daemon's build and the system it runs on, for the export; ""
	// System is this one's (its system and architecture).
	Version, System string
	// LastError is what each account's sync last failed with, for the export's sync problems;
	// nil names none.
	LastError func(model.AccountID) error
	// Flush has the journal that notes the work (another one on the store, the engine's) write the
	// sums it holds, before an export reads them; nil when there is none.
	Flush func(context.Context) error
	// Noted is told the account of each mail sync and send noted, so what needs the owner's
	// attention is looked at again; nil tells no one.
	Noted func(model.AccountID)
	// Fault is told a fault of ours a sync or send failed with (Graph refusing our request); nil
	// tells nobody.
	Fault *fault.Reporter
	// Running is the engine's work not ended when the export is made; nil names none.
	Running func() []RunningWork
	// Log is where a note that could not be kept is logged (its area and code, never more); nil
	// logs nowhere.
	Log *slog.Logger
	// MaxEntries is the most entries kept; zero is MaxEntries.
	MaxEntries int
	// ExportLines is the most journal entries an export lists; zero is journalLines.
	ExportLines int
}

// RunningWork is one piece of the engine's work not ended, as the export lists it.
type RunningWork struct {
	Account                model.AccountID
	Kind, Area, Waiting    string
	Folder                 int64
	Done, Total, PerMinute int
	For                    time.Duration
}

// Journal is the diagnostics journal on the store. It is what the mail coordinator and queue
// note each sync and send in, and the calendars' and contacts' syncs too. Every Journal on the
// same store reads the same entries; each damps what it is told itself. A note that cannot be
// kept is dropped and logged: the journal is only for looking at.
type Journal struct {
	cfg  Config
	mu   sync.Mutex
	last map[noteKey]note
	// newest is each account's newest mail sync and send entry, kept as they are noted and read
	// once from the store for those noted before (seeded): what Attention answers from.
	newest map[noteKey]Entry
	seeded bool
	// work is the engine's work noted (NoteWork) and not yet added to the store's sums, workTimer
	// the flush to come; flushMu keeps one flush at a time.
	work      map[workKey3]WorkSum
	workTimer *time.Timer
	flushMu   sync.Mutex
}

type noteKey struct {
	account model.AccountID
	area    string
}

type note struct {
	code string
	at   time.Time
	// entry is the id of the entry kept for it; 0 when none was or while it is being kept.
	entry int64
	// keeping is whether its entry is being kept now, and pending the same failures noted
	// meanwhile, counted on the entry once it is.
	keeping bool
	pending int
}

// New is a journal on cfg.Store.
func New(cfg Config) *Journal {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.System == "" {
		cfg.System = runtime.GOOS + " " + runtime.GOARCH
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Journal{cfg: cfg, last: map[noteKey]note{}, newest: map[noteKey]Entry{}}
}

// maxEntries is the most entries kept.
func (j *Journal) maxEntries() int {
	if j.cfg.MaxEntries > 0 {
		return j.cfg.MaxEntries
	}
	return MaxEntries
}

// exportLines is the most journal entries an export lists.
func (j *Journal) exportLines() int {
	if j.cfg.ExportLines > 0 {
		return j.cfg.ExportLines
	}
	return journalLines
}

// NoteSync notes one sync of the account's kind ("mail", "calendar", "contacts") by its code (""
// when it worked) and its failure's class (failure.Of). The same failure as the last noted for the
// account and kind is kept as an entry once per Repeat, and counted on that entry each time in
// between; a change of outcome is kept at once.
func (j *Journal) NoteSync(account model.AccountID, kind, code string, class model.FailureClass) {
	if !isCode(kind) || kind == "" || kind == AreaSend || kind == AreaPush {
		return
	}
	code = asCode(code)
	j.reportFault(code)
	now := j.cfg.Now()
	key := noteKey{account: account, area: kind}
	j.mu.Lock()
	last, ok := j.last[key]
	if code != "" && ok && last.code == code && now.Sub(last.at) < Repeat {
		if last.keeping {
			// Its entry is being kept: the repeat is counted on it once it is.
			last.pending++
			j.last[key] = last
			j.mu.Unlock()
			return
		}
		j.mu.Unlock()
		if last.entry != 0 && j.cfg.Store != nil {
			ctx, cancel := context.WithTimeout(context.Background(), writeTime)
			_ = j.cfg.Store.RepeatJournalEntry(ctx, last.entry)
			cancel()
		}
		return
	}
	j.last[key] = note{code: code, at: now, keeping: true}
	j.mu.Unlock()
	id := j.add(now, account, kind, code, class)
	j.mu.Lock()
	repeats := 0
	if n := j.last[key]; n.code == code && n.at.Equal(now) && n.keeping {
		n.entry, repeats = id, n.pending
		n.keeping, n.pending = false, 0
		j.last[key] = n
	}
	j.mu.Unlock()
	for range repeats {
		if id == 0 || j.cfg.Store == nil {
			break
		}
		ctx, cancel := context.WithTimeout(context.Background(), writeTime)
		_ = j.cfg.Store.RepeatJournalEntry(ctx, id)
		cancel()
	}
}

// NoteSend notes a send of the account's mail by its code ("" when the server took it) and its
// failure's class (FailureRefused for one refused for good, back in Drafts), each one. A send
// refused is the owner's (a recipient, the right to send as), so it tells no fault of ours.
func (j *Journal) NoteSend(account model.AccountID, code string, class model.FailureClass) {
	j.add(j.cfg.Now(), account, AreaSend, asCode(code), class)
}

// NotePush notes one push of the account (the subscription's fingerprint when no account has it)
// by its code (push.NoticeLog's), each one. A push is never tried again: its entry has no class.
func (j *Journal) NotePush(account model.AccountID, code string) {
	j.add(j.cfg.Now(), account, AreaPush, asCode(code), model.FailureNone)
}

// add keeps an entry and answers its id (0 when none was kept); a success ("") has no class, and
// a failure noted without one is passing.
func (j *Journal) add(at time.Time, account model.AccountID, area, code string, class model.FailureClass) int64 {
	if j.cfg.Store == nil || !isCode(string(account)) {
		return 0
	}
	switch {
	case code == "":
		class = model.FailureNone
	case area == AreaPush:
	case class == model.FailureNone:
		class = model.FailurePassing
	}
	e := store.JournalEntry{Time: at, Account: account, Area: area, Code: code, Class: class}
	ctx, cancel := context.WithTimeout(context.Background(), writeTime)
	defer cancel()
	id, err := j.cfg.Store.AddJournalEntry(ctx, e, j.maxEntries(), at.Add(-Kept))
	if err != nil {
		id = 0
		j.cfg.Log.Warn("journal note not kept", "area", area, "code", code, "error", err.Error())
	}
	if area != AreaMail && area != AreaSend {
		return id
	}
	j.mu.Lock()
	j.newest[noteKey{account: account, area: area}] = Entry{Time: at, Account: account, Area: area, Code: code, Class: class}
	j.mu.Unlock()
	if j.cfg.Noted != nil {
		j.cfg.Noted(account)
	}
	return id
}

// Entries is the entries kept, newest first: those before the entry before (0: from the newest),
// at most limit. An entry older than Kept, or one that is not of codes, is passed over.
func (j *Journal) Entries(ctx context.Context, before int64, limit int) ([]Entry, error) {
	if j.cfg.Store == nil {
		return nil, nil
	}
	rows, err := j.cfg.Store.JournalEntries(ctx, j.cfg.Now().Add(-Kept), before, min(limit, j.maxEntries()))
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		if !isCode(string(r.Account)) || !isCode(r.Area) || r.Area == "" || !isCode(r.Code) {
			continue
		}
		out = append(out, Entry{ID: r.ID, Time: r.Time, Account: r.Account, Area: r.Area, Code: r.Code, Class: r.Class,
			Repeats: r.Repeats})
	}
	return out, nil
}

// isCode is whether s has a code's shape: lower-case letters, digits, '_', '.' and '-' (an
// account's id), never a space, an '@' or anything a sentence or an address needs.
func isCode(s string) bool {
	if len(s) > maxCode {
		return false
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '.' && r != '-' {
			return false
		}
	}
	return true
}

// asCode is code, or unknownCode when it is not one.
func asCode(code string) string {
	if isCode(code) {
		return code
	}
	return unknownCode
}

// reportFault tells Config.Fault of a Graph failure that is ours: a 400 or an answer that is not
// Graph's is a request our code builds (graph.request), a 403 a permission we did not ask for
// (graph.forbidden; an organization's policy answers it too, so it stays the owner's to settle,
// and is told only so that we see it). The detail is the code alone.
func (j *Journal) reportFault(code string) {
	switch code {
	case "graph.status.400", "graph.malformed":
		j.cfg.Fault.Report("graph.request", "graph sync: "+code)
	case "graph.forbidden":
		j.cfg.Fault.Report("graph.forbidden", "graph sync: "+code)
	}
}
