// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

var ctx = context.Background()

// fixture is a store with one account and its Inbox, Sent, Trash and Archive.
type fixture struct {
	t                           *testing.T
	s                           *Store
	path                        string
	account                     model.Account
	inbox, sent, trash, archive model.Folder
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureConns(t, 1)
}

// newFixtureConns is newFixture with conns connections at most (open).
func newFixtureConns(t *testing.T, conns int) *fixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outwright.db")
	f := &fixture{t: t, s: openConns(t, path, conns), path: path}
	f.account = f.addAccount("Anna", "anna@example.org", 0)
	for _, folder := range f.folders(f.account.ID) {
		switch folder.Kind {
		case model.FolderInbox:
			f.inbox = folder
		case model.FolderSent:
			f.sent = folder
		case model.FolderTrash:
			f.trash = folder
		case model.FolderArchive:
			f.archive = folder
		}
	}
	return f
}

func makeAccount(name, email string, order int) model.Account {
	e := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	a := model.NewAccount(model.NewAccountID(), email, e, e)
	a.DisplayName, a.ColorIndex, a.SortOrder = name, order, order
	return a
}

func standardFolders(account model.AccountID) []model.Folder {
	var out []model.Folder
	for _, k := range []struct {
		path string
		kind model.FolderKind
	}{{"INBOX", model.FolderInbox}, {"Sent", model.FolderSent}, {"Trash", model.FolderTrash}, {"Archive", model.FolderArchive}} {
		out = append(out, model.Folder{Account: account, Path: k.path, Name: k.path, Kind: k.kind, UIDValidity: 1})
	}
	return out
}

func (f *fixture) addAccount(name, email string, order int) model.Account {
	f.t.Helper()
	a := makeAccount(name, email, order)
	f.must(f.s.SaveAccount(ctx, a))
	f.must(f.s.ReplaceFolders(ctx, a.ID, standardFolders(a.ID)))
	return a
}

func (f *fixture) folders(account model.AccountID) []model.Folder {
	f.t.Helper()
	all, err := f.s.Folders(ctx, account)
	f.must(err)
	return all
}

func (f *fixture) folderOf(account model.AccountID, kind model.FolderKind) model.Folder {
	f.t.Helper()
	for _, folder := range f.folders(account) {
		if folder.Kind == kind {
			return folder
		}
	}
	f.t.Fatalf("no %s folder", kind)
	return model.Folder{}
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

// msg is a message row as a sync would store it.
type msg struct {
	uid     uint32
	thread  string
	subject string
	from    string
	to      []string
	minutes float64
	read    bool
	flagged bool
	class   model.InboxClass
	header  string
	emailID string
}

func (m msg) row() model.MessageRow {
	thread := m.thread
	if thread == "" {
		thread = fmt.Sprintf("t%d", m.uid)
	}
	subject := m.subject
	if subject == "" {
		subject = "Hej"
	}
	from := m.from
	if from == "" {
		from = "bo@example.org"
	}
	to := m.to
	if to == nil {
		to = []string{"anna@example.org"}
	}
	class := m.class
	if class == "" {
		class = model.InboxFocused
	}
	r := model.MessageRow{
		UID: m.uid, Thread: model.ThreadID(thread), From: model.Address{Name: "Bo", Email: from},
		Subject: subject, Preview: fmt.Sprintf("preview %d", m.uid), Date: minutes(m.minutes),
		IsRead: m.read, IsFlagged: m.flagged, InboxClass: class, MessageIDHeader: m.header, EmailID: m.emailID,
	}
	for _, e := range to {
		r.To = append(r.To, model.Address{Email: e})
	}
	return r
}

func minutes(m float64) time.Time {
	return time.Unix(1_700_000_000, 0).Add(time.Duration(m * float64(time.Minute))).UTC()
}

func (f *fixture) upsert(folder model.FolderID, ms ...msg) []model.MessageID {
	f.t.Helper()
	rows := make([]model.MessageRow, len(ms))
	for i, m := range ms {
		rows[i] = m.row()
	}
	ids, err := f.s.UpsertMessages(ctx, folder, rows)
	f.must(err)
	return ids
}

func (f *fixture) message(id model.MessageID) (model.MessageRow, bool) {
	f.t.Helper()
	m, err := f.s.Message(ctx, id)
	if errors.Is(err, ErrNoSuchMessage) {
		return model.MessageRow{}, false
	}
	f.must(err)
	return m, true
}

func (f *fixture) list(q ListQuery) []model.MessageRow {
	f.t.Helper()
	rows, err := f.s.List(ctx, q, Cursor{}, 50)
	f.must(err)
	return rowsOf(rows)
}

// rowsOf is a list's messages.
func rowsOf(list []ListRow) []model.MessageRow {
	out := make([]model.MessageRow, 0, len(list))
	for _, r := range list {
		out = append(out, r.Row)
	}
	return out
}

func (f *fixture) search(text string) []model.MessageRow {
	f.t.Helper()
	rows, err := f.s.Search(ctx, "", text, SearchFilter{}, 10)
	f.must(err)
	return rows
}

func (f *fixture) pending() []PendingAction {
	f.t.Helper()
	p, err := f.s.Pending(ctx, f.account.ID, 100)
	f.must(err)
	return p
}

func (f *fixture) enqueue(a model.Action) int64 {
	f.t.Helper()
	id, err := f.s.Enqueue(ctx, a)
	f.must(err)
	return id
}

func ids(rows []model.MessageRow) []model.MessageID {
	var out []model.MessageID
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

var allInboxes = ListQuery{}
