// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"database/sql"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// fixedNow is the tests' clock: 6 November 2026, 12:00 UTC.
var fixedNow = time.Unix(1_793_966_400, 0).UTC()

func daysAgo(days float64) time.Time {
	return fixedNow.Add(-time.Duration(days * float64(24*time.Hour)))
}

// msg is a synthetic message; list makes it bulk (a List-Id header). small leaves it as short as
// it is: a message is otherwise padded past the sample a sync takes of its text (beyondSample).
type msg struct {
	subject, from, to, id, inReplyTo, body string
	date                                   time.Time
	list, small                            bool
}

// beyondSample is raw with blank lines after it, so its text runs past the sample a sync takes and
// it does not come whole with its summary: its body is fetched, as the tests of fetching it need.
func beyondSample(raw []byte) []byte {
	return append(raw, strings.Repeat("\r\n", 2100)...)
}

func (m msg) bytes() []byte {
	if m.from == "" {
		m.from = "bo@example.org"
	}
	if m.to == "" {
		m.to = "jk@example.org"
	}
	if m.date.IsZero() {
		m.date = daysAgo(1)
	}
	if m.body == "" {
		m.body = "Hello there"
	}
	lines := []string{"From: " + m.from, "To: " + m.to, "Subject: " + m.subject,
		"Date: " + m.date.Format("Mon, 02 Jan 2006 15:04:05 -0700")}
	if m.id != "" {
		lines = append(lines, "Message-ID: <"+m.id+">")
	}
	if m.inReplyTo != "" {
		lines = append(lines, "In-Reply-To: <"+m.inReplyTo+">")
	}
	if m.list {
		lines = append(lines, "List-Id: <news.shop.example>")
	}
	raw := []byte(strings.Join(lines, "\r\n") + "\r\n\r\n" + m.body + "\r\n")
	if m.small {
		return raw
	}
	return beyondSample(raw)
}

// mail is a message with just a subject.
func mail(subject string) []byte { return msg{subject: subject}.bytes() }

// harnessOptions shape the fakes: bare leaves out the usual Sent, Drafts and Trash; store is how
// the store is opened.
type harnessOptions struct {
	imap  imapserver.Options
	smtp  smtpserver.Options
	bare  bool
	store store.OpenOptions
}

// stillClock opens the store with its clock standing still: its writes are grouped the same
// however busy the machine is, for a test that counts them.
var stillClock = store.OpenOptions{Now: func() time.Time { return fixedNow }}

// harness is both fakes, a store of its own, secrets holding the right password and the account.
type harness struct {
	t        testing.TB
	imap     *imapserver.Server
	smtp     *smtpserver.Server
	store    *store.Store
	path     string
	secrets  *fake.Secrets
	accounts *accounts.Service
	account  model.Account
	lock     *accounts.Lock
	journal  *journal
	// paces holds the coordinators' waits until the test fires them.
	paces *paces
}

// paces holds a coordinator's waits (Pace) until the test fires them, or fires those of a kind set
// to go at once as they start. A loop's wait (the poll, the watch, the clock) is one at a time, the
// newest the one the loop waits on, and firing it hands the tick to the loop itself: a pass the
// test fires is a pass that wait woke. The queue's waits are one per change, each fired alike.
type paces struct {
	mu      sync.Mutex
	pending map[Pace][]chan time.Time
	soon    map[Pace]bool
}

func newPaces() *paces {
	return &paces{pending: map[Pace][]chan time.Time{}, soon: map[Pace]bool{}}
}

// looping reports whether waits of kind k are a loop's, one at a time.
func looping(k Pace) bool { return k != PaceAction && k != PaceHold }

func (p *paces) after(k Pace, _ time.Duration) <-chan time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.soon[k] {
		ch := make(chan time.Time, 1)
		ch <- time.Time{}
		return ch
	}
	if looping(k) {
		// Unbuffered: a fire lands only when the loop takes it.
		ch := make(chan time.Time)
		p.pending[k] = []chan time.Time{ch}
		return ch
	}
	ch := make(chan time.Time, 1)
	p.pending[k] = append(p.pending[k], ch)
	return ch
}

// started waits until a wait of kind k has begun and not been fired.
func (p *paces) started(t testing.TB, k Pace) {
	t.Helper()
	wait.Until(t, "a wait of the coordinator's to begin", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.pending[k]) > 0
	})
}

// fire ends the waits of kind k begun: a loop's once the loop has taken the tick (its newest wait,
// should it have begun another meanwhile), the queue's every one, once one has begun.
func (p *paces) fire(t testing.TB, k Pace) {
	t.Helper()
	if looping(k) {
		wait.Until(t, "the coordinator's loop to take the tick", func() bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			if len(p.pending[k]) == 0 {
				return false
			}
			select {
			case p.pending[k][0] <- time.Time{}:
				delete(p.pending, k)
				return true
			default:
				return false
			}
		})
		return
	}
	p.started(t, k)
	p.mu.Lock()
	ready := p.pending[k]
	delete(p.pending, k)
	p.mu.Unlock()
	for _, ch := range ready {
		ch <- time.Time{}
	}
}

// turn fires the wait of kind k and waits for the next one to begin: the work between them is done.
func (p *paces) turn(t testing.TB, k Pace) {
	t.Helper()
	p.fire(t, k)
	p.started(t, k)
}

// atOnce has every wait of the queue's (PaceAction), begun and to come, end as it begins.
func (p *paces) atOnce() {
	p.mu.Lock()
	p.soon[PaceAction] = true
	ready := p.pending[PaceAction]
	delete(p.pending, PaceAction)
	p.mu.Unlock()
	for _, ch := range ready {
		ch <- time.Time{}
	}
}

func newHarness(t testing.TB, o ...harnessOptions) *harness {
	t.Helper()
	var opts harnessOptions
	if len(o) > 0 {
		opts = o[0]
	}
	h := &harness{t: t, imap: imapserver.Start(t, opts.imap), smtp: smtpserver.Start(t, opts.smtp),
		secrets: &fake.Secrets{}, lock: &accounts.Lock{}, journal: &journal{}, paces: newPaces()}
	if !opts.bare {
		h.imap.AddFolder("Sent", `\Sent`)
		h.imap.AddFolder("Drafts", `\Drafts`)
		h.imap.AddFolder("Trash", `\Trash`)
	}
	h.path = filepath.Join(t.TempDir(), "engine.db")
	st, err := store.OpenWith(h.path, opts.store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h.store = st
	plain := string(lineconn.PlainLoopbackOnly)
	h.account = model.NewAccount(model.NewAccountID(), imapserver.User,
		model.Endpoint{Host: h.imap.Host(), Port: h.imap.Port(), Security: plain},
		model.Endpoint{Host: h.smtp.Host(), Port: h.smtp.Port(), Security: plain})
	h.account.DisplayName = "Göran"
	if err := st.SaveAccount(context.Background(), h.account); err != nil {
		t.Fatal(err)
	}
	if err := h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret(imapserver.Password)); err != nil {
		t.Fatal(err)
	}
	h.accounts = &accounts.Service{Store: st, Secrets: h.secrets, Providers: accounts.NewRegistry(accounts.Standard{})}
	return h
}

// syncer is a new syncer of the account, sharing its lock with every other the test makes.
func (h *harness) syncer() *Syncer {
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, Journal: h.journal})
	h.t.Cleanup(s.Retire)
	return s
}

// synced is a syncer that has read the folders and synced the Inbox.
func (h *harness) synced() *Syncer {
	h.t.Helper()
	s := h.syncer()
	must(h.t, s.SyncFolders(ctx()))
	must(h.t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	return s
}

func (h *harness) folder(kind model.FolderKind) model.Folder {
	h.t.Helper()
	folders, err := h.store.Folders(ctx(), h.account.ID)
	must(h.t, err)
	for _, f := range folders {
		if f.Kind == kind {
			return f
		}
	}
	h.t.Fatalf("no %s folder", kind)
	return model.Folder{}
}

// setEmailID keeps id as the row's id across folders, in its folder's numbering as held.
func (h *harness) setEmailID(row model.MessageRow, id string) {
	h.t.Helper()
	f, err := h.store.Folder(ctx(), row.Folder)
	must(h.t, err)
	must(h.t, h.store.SetEmailIDs(ctx(), row.Folder, f.UIDValidity, map[uint32]string{row.UID: id}))
}

func (h *harness) folderAt(path string) model.Folder {
	h.t.Helper()
	folders, err := h.store.Folders(ctx(), h.account.ID)
	must(h.t, err)
	for _, f := range folders {
		if f.Path == path {
			return f
		}
	}
	h.t.Fatalf("no folder %s", path)
	return model.Folder{}
}

// rows are the folder's numbered messages, lowest uid first.
func (h *harness) rows(kind model.FolderKind) []model.MessageRow {
	h.t.Helper()
	return h.rowsIn(h.folder(kind).ID)
}

func (h *harness) rowsIn(folder model.FolderID) []model.MessageRow {
	h.t.Helper()
	index, err := h.store.FolderIndexRange(ctx(), folder, 1, math.MaxUint32, math.MaxInt)
	must(h.t, err)
	uids := make([]uint32, 0, len(index))
	for uid := range index {
		uids = append(uids, uid)
	}
	slices.Sort(uids)
	var out []model.MessageRow
	for _, uid := range uids {
		row, err := h.store.Message(ctx(), index[uid])
		must(h.t, err)
		out = append(out, row)
	}
	return out
}

func (h *harness) pending() []store.PendingAction {
	h.t.Helper()
	p, err := h.store.Pending(ctx(), h.account.ID, 1000)
	must(h.t, err)
	return p
}

func (h *harness) enqueue(a model.Action) {
	h.t.Helper()
	if _, err := h.store.Enqueue(ctx(), a); err != nil {
		h.t.Fatal(err)
	}
}

// side is a client of its own, signed in and with the folder selected, for changing the server
// behind the syncer's back.
func (h *harness) side(folder string) *imap.Client {
	h.t.Helper()
	c, err := imap.Connect(ctx(), lineconn.Endpoint{Host: h.imap.Host(), Port: h.imap.Port(), Security: lineconn.PlainLoopbackOnly}, lineconn.Options{})
	must(h.t, err)
	must(h.t, c.Login(ctx(), imapserver.User, model.NewSecret(imapserver.Password)))
	_, err = c.Select(ctx(), folder)
	must(h.t, err)
	return c
}

func subjects(rows []model.MessageRow) []string {
	out := []string{}
	for _, r := range rows {
		out = append(out, r.Subject)
	}
	return out
}

func sortedSubjects(rows []model.MessageRow) []string {
	out := subjects(rows)
	slices.Sort(out)
	return out
}

func ctx() context.Context { return context.Background() }

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// journal records the sends noted, and the changes given up (gaveUp: each NoteSync's kind and code).
type journal struct {
	mu      sync.Mutex
	codes   []string
	classes []model.FailureClass
	gaveUp  []string
}

func (j *journal) NoteSync(_ model.AccountID, kind, code string, _ model.FailureClass) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.gaveUp = append(j.gaveUp, kind+":"+code)
}

// givenUp is each change given up noted, as kind:code.
func (j *journal) givenUp() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.gaveUp)
}

func (j *journal) NoteSend(_ model.AccountID, code string, class model.FailureClass) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.codes = append(j.codes, code)
	j.classes = append(j.classes, class)
}

// retried is whether each send noted is to be tried again: not refused for good.
func (j *journal) retried() []bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	out := make([]bool, 0, len(j.classes))
	for _, c := range j.classes {
		out = append(out, c != model.FailureRefused)
	}
	return out
}

// sendClasses is each send noted's class.
func (j *journal) sendClasses() []model.FailureClass {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.classes)
}

func (j *journal) sends() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.codes)
}

// headers are a raw message's headers, parsed.
func headers(t *testing.T, raw []byte) mime.Message {
	t.Helper()
	m, err := mime.ParseHeaders(raw, mime.DefaultLimits())
	must(t, err)
	return m
}

func storeFilter() store.SearchFilter { return store.SearchFilter{} }

// forgetSize makes the message a row held from before sizes were kept: its size is 0.
func (h *harness) forgetSize(id model.MessageID) {
	h.t.Helper()
	db, err := sql.Open("sqlite", h.path)
	must(h.t, err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(ctx(), `UPDATE message SET size = 0 WHERE id = ?`, int64(id))
	must(h.t, err)
}
