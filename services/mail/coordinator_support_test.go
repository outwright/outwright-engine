// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// recorder takes the coordinator's events and its journal's sync notes.
type recorder struct {
	mu      sync.Mutex
	mail    []mailEvent
	folders []foldersEvent
	states  []string
	synced  []time.Time
	ahead   []model.MessageID
	gone    []model.AccountID
	notes   []string
	classes []model.FailureClass
	blocked []model.AccountID
}

// mailEvent is one Mail told.
type mailEvent struct {
	account                 model.AccountID
	folder                  model.FolderID
	added, changed, removed []model.MessageID
	threads                 []model.MessageID
	unread                  int
}

func (r *recorder) Mail(account model.AccountID, folder model.FolderID, added, changed, removed, threads []model.MessageID, unread int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mail = append(r.mail, mailEvent{account: account, folder: folder, added: added, changed: changed, removed: removed,
		threads: threads, unread: unread})
}

func (r *recorder) Sync(_ model.AccountID, state string, pending int, syncedAt time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.states = append(r.states, fmt.Sprintf("%s:%d", state, pending))
	r.synced = append(r.synced, syncedAt)
}

func (r *recorder) MailAhead(_ model.AccountID, _ model.FolderID, changed, _ []model.MessageID, _ int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ahead = append(r.ahead, changed...)
}

func (r *recorder) aheadTold() []model.MessageID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.ahead)
}

func (r *recorder) Gone(account model.AccountID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gone = append(r.gone, account)
}

func (r *recorder) Blocked(account model.AccountID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocked = append(r.blocked, account)
}

// blockedTold is the accounts told Blocked, in order.
func (r *recorder) blockedTold() []model.AccountID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.blocked)
}

func (r *recorder) mailEvents() []mailEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.mail)
}

// added, changed and removed are every id told so in the folder, in order.
func (r *recorder) added(folder model.FolderID) []model.MessageID {
	return r.collect(folder, func(e mailEvent) []model.MessageID { return e.added })
}

func (r *recorder) changed(folder model.FolderID) []model.MessageID {
	return r.collect(folder, func(e mailEvent) []model.MessageID { return e.changed })
}

func (r *recorder) removed(folder model.FolderID) []model.MessageID {
	return r.collect(folder, func(e mailEvent) []model.MessageID { return e.removed })
}

func (r *recorder) collect(folder model.FolderID, part func(mailEvent) []model.MessageID) []model.MessageID {
	var out []model.MessageID
	for _, e := range r.mailEvents() {
		if e.folder == folder {
			out = append(out, part(e)...)
		}
	}
	return out
}

// unread is the folder's unread count as last told; -1 when nothing was.
func (r *recorder) unread(folder model.FolderID) int {
	n := -1
	for _, e := range r.mailEvents() {
		if e.folder == folder {
			n = e.unread
		}
	}
	return n
}

func (r *recorder) NoteSync(_ model.AccountID, kind, code string, class model.FailureClass) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notes = append(r.notes, kind+":"+code)
	r.classes = append(r.classes, class)
}

// noteClasses is each sync noted's class.
func (r *recorder) noteClasses() []model.FailureClass {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.classes)
}

func (r *recorder) stateList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.states)
}

func (r *recorder) syncNotes() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.notes)
}

// coordinator is a coordinator of the harness's store, not yet started; its waits (the queue's
// delay, the polling, the watch, the clock) are held until the test fires them (h.paces).
func (h *harness) coordinator(shape ...func(*CoordinatorConfig)) (*Coordinator, *recorder) {
	r := &recorder{}
	cfg := CoordinatorConfig{
		Store: h.store, Accounts: h.accounts, Events: r, Journal: h.journal, SyncJournal: r,
		Now: func() time.Time { return fixedNow }, ActionDelay: time.Hour, PollInterval: time.Hour,
		After: h.paces.after,
	}
	for _, f := range shape {
		f(&cfg)
	}
	c := NewCoordinator(cfg)
	h.t.Cleanup(func() { c.Stop() })
	return c, r
}

// start starts c until the test ends, and fails the test when a goroutine of it outlives it.
func (h *harness) start(c *Coordinator) {
	h.t.Helper()
	run, cancel := context.WithCancel(context.Background())
	must(h.t, c.Start(run))
	h.t.Cleanup(func() {
		cancel()
		wait.Returns(h.t, "the coordinator's goroutines to end", c.Wait)
	})
}

func (h *harness) idling() {
	h.t.Helper()
	wait.Until(h.t, "an idling session", func() bool { return h.imap.IdlingSessions() > 0 })
}

func netErr() error {
	return &SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet, Net: lineconn.ErrTimeout}}
}

func smtpUnreachable() error {
	return &SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindNet}}
}

// storedInbox and storedIn read the store without failing the test when the folder is not there
// yet (for eventually).
// folderOf is the account's folder of that kind.
func (h *harness) folderOf(account model.AccountID, kind model.FolderKind) model.Folder {
	h.t.Helper()
	folders, err := h.store.Folders(ctx(), account)
	must(h.t, err)
	for _, f := range folders {
		if f.Kind == kind {
			return f
		}
	}
	h.t.Fatalf("no %s folder", kind)
	return model.Folder{}
}

func (h *harness) storedInbox() []model.MessageRow { return h.storedIn(model.FolderInbox) }

func (h *harness) storedIn(kind model.FolderKind) []model.MessageRow {
	folders, err := h.store.Folders(ctx(), h.account.ID)
	if err != nil {
		return nil
	}
	for _, f := range folders {
		if f.Kind == kind {
			return h.rowsIn(f.ID)
		}
	}
	return nil
}

// subjectsFound is the subjects of what a search found, sorted.
func subjectsFound(found []Found) []string {
	out := make([]string, 0, len(found))
	for _, f := range found {
		out = append(out, f.Row.Subject)
	}
	slices.Sort(out)
	return out
}

// pause pauses c, failing the test when it can't within the wait's limit.
func pause(t *testing.T, c *Coordinator) {
	t.Helper()
	must(t, c.Pause(wait.Context(t)))
}

// holdLogins keeps every LOGIN the server takes unanswered until the returned release is called
// (a slow server's sign-in), and tells held of the first one held.
func holdLogins(h *harness) (held <-chan struct{}, release func()) {
	gate := make(chan struct{})
	first := make(chan struct{})
	var once, opened sync.Once
	h.imap.OnLogin(func() {
		once.Do(func() { close(first) })
		<-gate
	})
	release = func() { opened.Do(func() { close(gate) }) }
	h.t.Cleanup(release)
	return first, release
}

// slowReplay lets the queue's replay take as long as the server does: what is measured is whether
// the start waits for the server, not for the replay's deadline.
func slowReplay(cfg *CoordinatorConfig) { cfg.ReplayDeadline = time.Hour }

// Paused is whether a Pause ended the run and no Resume has begun one since.
func (c *Coordinator) Paused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paused
}

// failingIn is a syncer whose sync of one folder fails.
type failingIn struct {
	mailSyncer
	folder model.FolderID
}

func (f failingIn) SyncFolder(ctx context.Context, id model.FolderID) error {
	if id == f.folder {
		return &SyncError{Kind: KindIMAP, Err: errors.New("lost")}
	}
	return f.mailSyncer.SyncFolder(ctx, id)
}

// counting counts the log records by their message.
type counting struct {
	mu *sync.Mutex
	n  map[string]int
}

func newCounting() counting { return counting{mu: &sync.Mutex{}, n: map[string]int{}} }

func (c counting) Enabled(context.Context, slog.Level) bool { return true }
func (c counting) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c counting) WithGroup(string) slog.Handler            { return c }
func (c counting) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n[r.Message]++
	return nil
}

func (c counting) count(message string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n[message]
}

// durations keeps the ms attribute of each record logged, -1 for one without.
type durations struct {
	mu *sync.Mutex
	ms *[]int64
}

func (d durations) Enabled(context.Context, slog.Level) bool { return true }
func (d durations) WithAttrs([]slog.Attr) slog.Handler       { return d }
func (d durations) WithGroup(string) slog.Handler            { return d }
func (d durations) Handle(_ context.Context, r slog.Record) error {
	ms := int64(-1)
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "ms" {
			ms = a.Value.Int64()
		}
		return true
	})
	d.mu.Lock()
	defer d.mu.Unlock()
	*d.ms = append(*d.ms, ms)
	return nil
}
