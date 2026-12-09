// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// sentAndArchived sends a draft (its Sent copy held here without the server's id across folders)
// and has the server keep it in Archive too, as one mail. It answers the Sent copy's id.
func (h *harness) sentAndArchived(s *Syncer) model.MessageID {
	h.t.Helper()
	id := h.draft(0)
	h.enqueue(model.Send(id))
	must(h.t, s.RunActions(ctx()))
	row, ok := h.message(id)
	if !ok || !h.inSent(id) {
		h.t.Fatal("not filed in Sent")
	}
	h.imap.AddLabel("Sent", row.UID, "Archive")
	return id
}

// #187: on a server with OBJECTID, a server search that brings in the Archive copy of a mail sent
// here answers it once, as its Sent copy.
func TestAServerSearchPairsACopyWithOneWrittenHereByObjectID(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.OfferObjectID()
	h.imap.AddFolder("Archive", `\Archive`)
	s := h.synced()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderSent).ID))
	id := h.sentAndArchived(s)
	found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"plans"}}, 5)
	must(t, err)
	if len(found) != 1 || found[0] != id {
		t.Errorf("found %v, want the Sent copy %d", found, id)
	}
}

// #187: a server that gives no ids across folders is asked nothing more by a search, and its
// answer is the copy found.
func TestAServerSearchWithoutIDsAsksNothingMore(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Archive", `\Archive`)
	s := h.synced()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderSent).ID))
	id := h.sentAndArchived(s)
	h.imap.ForgetServedCommands()
	found, err := s.SearchServer(ctx(), ServerQuery{Words: []string{"plans"}}, 5)
	must(t, err)
	// Sent is opened once, by the search itself.
	opened := 0
	for _, line := range h.imap.ServedCommands() {
		if strings.Contains(line, "EMAILID") || strings.Contains(line, "X-GM-MSGID") {
			t.Errorf("asked %s", line)
		}
		if strings.Contains(line, "SELECT") && strings.Contains(strings.ToUpper(line), `"SENT"`) {
			opened++
		}
	}
	if opened != 1 {
		t.Errorf("Sent opened %d times", opened)
	}
	if len(found) != 1 || found[0] == id {
		t.Errorf("found %v", found)
	}
	if row, ok := h.message(found[0]); !ok || row.Folder != h.folder(model.FolderArchive).ID {
		t.Errorf("found %+v", row)
	}
}

// gmailSentSearch sends a mail on Gmail with Sent Mail synced before, sets the server up with
// arrange, and searches for it: it answers what was found and the error. With cutAt, the search's
// ctx ends (its time limit come) once the server was sent a command holding cutAt.
func gmailSentSearch(t *testing.T, cutAt string, arrange func(h *harness)) ([]model.MessageID, error, *harness) {
	t.Helper()
	h := gmailHarness(t)
	s := h.synced()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderSent).ID))
	id := h.draft(0)
	h.enqueue(model.Send(id))
	must(t, s.RunActions(ctx()))
	arrange(h)
	h.imap.ForgetServedCommands()
	within, cancel := context.WithCancel(ctx())
	defer cancel()
	type searched struct {
		found []model.MessageID
		err   error
	}
	done := make(chan searched, 1)
	go func() {
		found, err := s.SearchServer(within, ServerQuery{Words: []string{"plans"}}, 5)
		done <- searched{found, err}
	}()
	if cutAt != "" {
		wait.Until(t, "the search to reach "+cutAt, func() bool { return countServed(h.imap.ServedCommands(), cutAt) > 0 })
		cancel()
	}
	r := wait.Recv(t, "the search", done)
	return r.found, r.err, h
}

// A held folder the search's pairing cannot open (gone on the server, refused) leaves the copy
// found unpaired: the search still answers it.
func TestASearchWhosePairingCannotOpenAFolderStillAnswers(t *testing.T) {
	t.Parallel()
	found, err, h := gmailSentSearch(t, "", func(h *harness) {
		h.imap.Refuse("SELECT", imapserver.GmailSentMail, "NO", 0)
	})
	must(t, err)
	if len(found) != 1 {
		t.Fatalf("found %v", found)
	}
	if row, ok := h.message(found[0]); !ok || row.Folder != h.folder(model.FolderArchive).ID {
		t.Errorf("found %+v", row)
	}
}

// A held folder renumbered on the server is left to its sync: the search answers the copy found.
func TestASearchLeavesARenumberedFolderToItsSync(t *testing.T) {
	t.Parallel()
	found, err, h := gmailSentSearch(t, "", func(h *harness) {
		h.imap.Renumber(imapserver.GmailSentMail, 4242)
	})
	must(t, err)
	if len(found) != 1 {
		t.Fatalf("found %v", found)
	}
	if row, ok := h.message(found[0]); !ok || row.Folder != h.folder(model.FolderArchive).ID {
		t.Errorf("found %+v", row)
	}
}

// A pairing cut short by the search's time limit is no failure and no time out: the search's
// own answers are given.
func TestASearchsPairingCutShortStillAnswers(t *testing.T) {
	t.Parallel()
	// Cut where the pairing's SELECT of Sent Mail is held.
	found, err, h := gmailSentSearch(t, `SELECT "[GMAIL]/SENT MAIL"`, func(h *harness) {
		h.imap.HoldSelects(imapserver.GmailSentMail)
		t.Cleanup(h.imap.ReleaseSelects)
	})
	must(t, err)
	if len(found) != 1 {
		t.Fatalf("found %v", found)
	}
	if row, ok := h.message(found[0]); !ok || row.Folder != h.folder(model.FolderArchive).ID {
		t.Errorf("found %+v", row)
	}
}
