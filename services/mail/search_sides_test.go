// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// A search on the server asks the account's folders side by side, each on a connection of its
// own, and answers them in the folders' order.
func TestServerSearchFoldersSideBySide(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Work", "")
	for _, path := range []string{"INBOX", "Sent", "Work"} {
		h.imap.Deliver(msg{subject: "zebra in " + path, date: daysAgo(1)}.bytes(), path)
	}
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	// Every SEARCH is held until two are at the server at once: asked one after another, the
	// second would never come.
	h.imap.HoldSearches()
	defer h.imap.ReleaseSearches()
	type searched struct {
		found []model.MessageID
		err   error
	}
	done := make(chan searched, 1)
	go func() {
		found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"zebra"}}, 10)
		done <- searched{found, err}
	}()
	wait.Until(t, "two folders searched side by side", func() bool { return h.imap.PeakSearching() >= 2 })
	h.imap.ReleaseSearches()
	r := wait.Recv(t, "the search", done)
	found, err := r.found, r.err
	must(t, err)
	if len(found) != 3 {
		t.Fatalf("found %d, want 3", len(found))
	}
	if n := h.imap.PeakSearching(); n < 2 {
		t.Errorf("at most %d SEARCH at once, want the folders side by side", n)
	}
	first, err := h.store.Message(ctx(), found[0])
	must(t, err)
	if first.Folder != h.folder(model.FolderInbox).ID {
		t.Errorf("the Inbox's find is not first: %+v", first)
	}
}
