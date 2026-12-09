// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// smallIndexPages makes a reconcile read the held messages two at a time for the test.
func smallIndexPages(t *testing.T) {
	t.Helper()
	was := indexPage
	indexPage = 2
	t.Cleanup(func() { indexPage = was })
}

// TestFullReconcileInPages: against a server with no extensions, a folder larger than one page is
// compared a page of held messages at a time, and the messages removed on the server in several
// pages all go while a flag set on the server still comes.
func TestFullReconcileInPages(t *testing.T) {
	smallIndexPages(t)
	h := newHarness(t)
	h.offer(offerNone)
	var uids []uint32
	for i := range 7 {
		uids = append(uids, h.imap.Deliver(mail(fmt.Sprintf("m%d", i)), "INBOX"))
	}
	s := h.synced()
	gone := []uint32{uids[0], uids[3], uids[6]}
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Deleted`}, gone, true))
	must(t, side.Expunge(ctx(), gone))
	must(t, side.SetFlags(ctx(), []string{`\Flagged`}, uids[4:5], true))
	side.Logout(ctx())
	h.imap.ForgetServedCommands()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))

	rows := h.rows(model.FolderInbox)
	var held []uint32
	for _, r := range rows {
		held = append(held, r.UID)
		if r.UID == uids[4] && !r.IsFlagged {
			t.Error("the flag did not come")
		}
	}
	if want := []uint32{uids[1], uids[2], uids[4], uids[5]}; !slices.Equal(held, want) {
		t.Errorf("held %v, want %v", held, want)
	}
	asked := 0
	for _, c := range h.imap.ServedCommands() {
		_, after, ok := strings.Cut(c, "UID FETCH ")
		if !ok || !strings.HasSuffix(after, "(UID FLAGS)") {
			continue
		}
		asked++
		if set, _, _ := strings.Cut(after, " "); uidCount(set) > indexPage {
			t.Errorf("one flag fetch named more than a page: %q", c)
		}
	}
	if asked < 4 {
		t.Errorf("%d flag fetches for 7 held two at a time", asked)
	}
}

// uidCount is how many uids a UID set such as `3:4,7` names.
func uidCount(set string) int {
	n := 0
	for part := range strings.SplitSeq(set, ",") {
		var lo, hi int
		if _, err := fmt.Sscanf(part, "%d:%d", &lo, &hi); err == nil {
			n += hi - lo + 1
			continue
		}
		n++
	}
	return n
}

// TestQResyncVanishedLooksUpOnlyItsUIDs: with QRESYNC the messages the server says vanished are
// looked up here by their uids, never by reading the whole folder held.
func TestQResyncVanishedLooksUpOnlyItsUIDs(t *testing.T) {
	smallIndexPages(t)
	h := newHarness(t)
	h.offer(offerQResync)
	var uids []uint32
	for i := range 9 {
		uids = append(uids, h.imap.Deliver(mail(fmt.Sprintf("m%d", i)), "INBOX"))
	}
	s := h.synced()
	gone := []uint32{uids[2], uids[7]}
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Deleted`}, gone, true))
	must(t, side.Expunge(ctx(), gone))
	must(t, side.SetFlags(ctx(), []string{`\Seen`}, uids[5:6], true))
	side.Logout(ctx())
	read := 0
	s.indexRead = func(n int) { read += n }
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))

	rows := h.rows(model.FolderInbox)
	if len(rows) != 7 || slices.ContainsFunc(rows, func(r model.MessageRow) bool { return slices.Contains(gone, r.UID) }) {
		t.Errorf("held %d after the sync", len(rows))
	}
	if !slices.ContainsFunc(rows, func(r model.MessageRow) bool { return r.UID == uids[5] && r.IsRead }) {
		t.Error("not read")
	}
	if read > len(gone) {
		t.Errorf("read %d held messages for %d vanished", read, len(gone))
	}
}

// TestADeletedMessageLeftOnTheServerIsNotFetchedAgain: a message the server marks \Deleted but has
// not expunged goes at the sync that sees the mark, and that sync does not fetch it again as new.
func TestADeletedMessageLeftOnTheServerIsNotFetchedAgain(t *testing.T) {
	t.Parallel()
	for _, o := range allOffers {
		t.Run(string(o), func(t *testing.T) {
			h := newHarness(t)
			h.offer(o)
			uid := h.imap.Deliver(mail("marked"), "INBOX")
			s := h.synced()
			side := h.side("INBOX")
			must(t, side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{uid}, true))
			side.Logout(ctx())
			h.imap.ForgetServedCommands()
			must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
			if n := len(h.rows(model.FolderInbox)); n != 0 {
				t.Errorf("held %d", n)
			}
			for _, c := range h.imap.ServedCommands() {
				if _, after, ok := strings.Cut(c, "UID FETCH "); ok && !strings.Contains(after, "(UID FLAGS)") {
					t.Errorf("fetched again: %q", c)
				}
			}
		})
	}
}
