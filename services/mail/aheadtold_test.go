// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// What a body fetched ahead changes of its row is told as fetching ahead's, which the clients hear
// joined; the same body fetched for the owner is told as the owner's.
func TestFetchingAheadTellsItsChangesAsAhead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	// An invitation in a multipart: only its body says so, and the row shows it once known.
	raw := []byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: Lunch\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nLunch?\r\n" +
		"--b\r\nContent-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n--b--\r\n")
	raw = beyondSample(raw)
	h.imap.Deliver(raw, "INBOX")
	h.imap.Deliver(raw, "INBOX")
	var told []Change
	var mu sync.Mutex
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.accounts, Lock: h.lock,
		Now: func() time.Time { return fixedNow }, Changes: func(c Change) { mu.Lock(); told = append(told, c); mu.Unlock() }})
	t.Cleanup(s.Retire)
	must(t, s.SyncFolders(ctx()))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	rows := h.rows(model.FolderInbox)
	// Each mail also in Trash, held there with less known of it: the body makes it known, and the
	// copy is told changed.
	var twins []model.MessageID
	for i, row := range rows {
		emailID := fmt.Sprintf("gm:%d", i+1)
		h.setEmailID(row, emailID)
		ids, err := h.store.UpsertMessages(ctx(), h.folder(model.FolderTrash).ID, []model.MessageRow{{
			UID: uint32(9 + i), Thread: row.Thread, From: row.From, Subject: row.Subject, Date: row.Date,
			InboxClass: model.InboxFocused, EmailID: emailID,
		}})
		must(t, err)
		twins = append(twins, ids[0])
	}
	mu.Lock()
	told = nil
	mu.Unlock()
	if _, err := s.prefetchBody(ctx(), rows[0].ID, 1<<20); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TakeBody(ctx(), rows[1].ID); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	ahead := slices.ContainsFunc(told, func(c Change) bool { return c.Ahead && slices.Contains(c.Changed, twins[0]) })
	owner := slices.ContainsFunc(told, func(c Change) bool { return !c.Ahead && slices.Contains(c.Changed, twins[1]) })
	if !ahead || !owner {
		t.Errorf("told %+v", told)
	}
}

// The coordinator hands fetching ahead's changes to Events.MailAhead, never to Mail.
func TestFetchingAheadsChangesGoToMailAhead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("one"), "INBOX")
	c, r := h.coordinator()
	c.RefreshAll(ctx())
	row := h.rows(model.FolderInbox)[0]
	c.mailChanged(h.account.ID, Change{Folder: row.Folder, Changed: []model.MessageID{row.ID}, Ahead: true})
	if got := r.aheadTold(); !slices.Contains(got, row.ID) {
		t.Errorf("told ahead %v", got)
	}
	if slices.Contains(r.changed(row.Folder), row.ID) {
		t.Error("fetching ahead's change was told as Mail")
	}
}
