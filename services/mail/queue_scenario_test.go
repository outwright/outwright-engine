// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// TestChangesReachTheServer is the owner's changes to a mailbox, queued, shown at once and replayed
// in order against an IMAP server: flags, moves, deletes, drafts and reports, through a dropped
// connection, a renumbered folder and a change the server never lets through.
func TestChangesReachTheServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Junk", `\Junk`)
	for _, subject := range []string{"mark me", "bin me", "keep for later", "report me", "follow me"} {
		h.imap.Deliver(msg{subject: subject, id: strings.ReplaceAll(subject, " ", "-") + "@example.org"}.bytes(), "INBOX")
	}
	s := h.synced()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderJunk).ID))
	byTitle := func() map[string]model.MessageID {
		out := map[string]model.MessageID{}
		for _, r := range h.rows(model.FolderInbox) {
			out[r.Subject] = r.ID
		}
		return out
	}
	rows := byTitle()

	// 1. A change is shown at once and a run takes it to the server; a run with nothing queued
	// connects to nothing; a flag and a read are replayed in order and undone the same way.
	var changed []model.AccountID
	q := &Queue{Store: h.store, Syncers: SyncerMap{h.account.ID: s}, Changed: func(a model.AccountID) { changed = append(changed, a) }}
	if n, err := q.Do(ctx(), model.SetFlagged(rows["mark me"], true)); err != nil || n == 0 {
		t.Fatalf("Do: %d, %v", n, err)
	}
	if got, _ := h.message(rows["mark me"]); !got.IsFlagged || !slices.Equal(changed, []model.AccountID{h.account.ID}) {
		t.Errorf("the change is not shown at once: %+v, told %v", got, changed)
	}
	h.enqueue(model.SetRead(rows["mark me"], true))
	must(t, q.Run(ctx(), h.account.ID))
	if got := h.imap.Messages("INBOX")[0].Flags; !slices.Equal(got, []string{`\Flagged`, `\Seen`}) || len(h.pending()) != 0 {
		t.Errorf("flags = %v, %d queued", got, len(h.pending()))
	}
	if err := q.Run(ctx(), model.NewAccountID()); !errors.Is(err, ErrNoSyncer) {
		t.Errorf("a run for no account: %v", err)
	}
	h.enqueue(model.SetRead(rows["mark me"], false))
	must(t, s.RunActions(ctx()))
	if got := h.imap.Messages("INBOX")[0].Flags; !slices.Equal(got, []string{`\Flagged`}) {
		t.Errorf("flags = %v", got)
	}
	idle := h.syncer()
	logins := h.imap.LoginAttempts()
	must(t, idle.RunActions(ctx()))
	if h.imap.LoginAttempts() != logins {
		t.Error("a run with nothing queued connected")
	}

	// 2. Delete goes to Trash and settles with the uid the server gave; archive makes the folder;
	// a delete in Trash is for good; a change queued behind a move follows the message.
	h.enqueue(model.Delete(rows["bin me"]))
	h.enqueue(model.SetFlagged(rows["bin me"], true))
	h.enqueue(model.Move(rows["keep for later"], model.FolderArchive))
	must(t, s.RunActions(ctx()))
	trash := h.imap.Messages("Trash")
	if len(trash) != 1 || !slices.Contains(trash[0].Flags, `\Flagged`) || len(h.imap.Messages(h.folder(model.FolderArchive).Path)) != 1 || len(h.pending()) != 0 {
		t.Fatalf("trash %+v, archive %d, %d queued", trash, len(h.imap.Messages(h.folder(model.FolderArchive).Path)), len(h.pending()))
	}
	if r := h.rows(model.FolderTrash); len(r) != 1 || r[0].UID != trash[0].UID || r[0].ID != rows["bin me"] {
		t.Errorf("trash rows = %+v", r)
	}
	must(t, s.SyncFolders(ctx()))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderArchive).ID))
	if r := h.rows(model.FolderArchive); len(r) != 1 || r[0].ID != rows["keep for later"] {
		t.Errorf("archive rows = %+v", r)
	}
	h.enqueue(model.Delete(rows["bin me"]))
	must(t, s.RunActions(ctx()))
	if len(h.imap.Messages("Trash")) != 0 || len(h.pending()) != 0 {
		t.Errorf("a delete in Trash left %d there", len(h.imap.Messages("Trash")))
	}
	// Syncing the source before the change went does not bring the message back.
	h.enqueue(model.Delete(rows["follow me"]))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	if _, there := byTitle()["follow me"]; there || len(h.imap.Messages("Trash")) != 1 {
		t.Error("a message with a queued delete came back")
	}
	h.enqueue(model.Delete(rows["follow me"]))
	must(t, s.RunActions(ctx()))

	// 3. A draft is kept once on the server however often it is saved; a draft the server never
	// had is deleted at once, and one deleted before its save ran never reaches the server.
	draft := h.draft(0)
	for range 2 {
		h.enqueue(model.SaveDraft(draft))
		must(t, s.RunActions(ctx()))
		drafts := h.imap.Messages("Drafts")
		row, _ := h.message(draft)
		if len(drafts) != 1 || !slices.Contains(drafts[0].Flags, `\Draft`) || row.UID != drafts[0].UID {
			t.Fatalf("drafts = %+v, row uid %d", drafts, row.UID)
		}
	}
	never := h.localDraft(0, draftData(t, "d2@example.org"), "d2@example.org")
	h.enqueue(model.SaveDraft(never))
	h.enqueue(model.Delete(never))
	must(t, s.RunActions(ctx()))
	if len(h.imap.Messages("Drafts")) != 1 || len(h.pending()) != 0 {
		t.Errorf("drafts %d, %d queued", len(h.imap.Messages("Drafts")), len(h.pending()))
	}

	// 4. Wherever the connection drops, a change is replayed once, a report too.
	for after := 1; after <= 6; after++ {
		h.imap.Deliver(msg{subject: "drop me", id: "drop@example.org"}.bytes(), "INBOX")
		must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
		id := byTitle()["drop me"]
		h.enqueue(model.Delete(id))
		s.Disconnect()
		h.imap.DropNextConnection(after)
		again := h.syncer()
		before := len(h.imap.Messages("Trash"))
		_ = again.RunActions(ctx())
		must(t, again.RunActions(ctx()))
		if got := len(h.imap.Messages("Trash")); got != before+1 || len(h.pending()) != 0 {
			t.Fatalf("a drop after %d commands: %d in Trash (was %d), %d queued", after, got, before, len(h.pending()))
		}
		s = again
		must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
		h.enqueue(model.Delete(id))
		must(t, s.RunActions(ctx()))
	}
	for after := 1; after <= 7; after++ {
		h.imap.Deliver(msg{subject: "pills", id: "pills@example.org"}.bytes(), "INBOX", "$NotJunk")
		must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
		id := byTitle()["pills"]
		h.enqueue(model.MoveReported(id, model.FolderJunk, model.ReportPhishing))
		s.Disconnect()
		h.imap.DropNextConnection(after)
		again := h.syncer()
		before := len(h.imap.Messages("Junk"))
		_ = again.RunActions(ctx())
		must(t, again.RunActions(ctx()))
		junk := h.imap.Messages("Junk")
		if len(junk) != before+1 || len(h.pending()) != 0 || !hasKeywords(junk[len(junk)-1].Flags, []string{"$Junk", "$Phishing"}, []string{"$NotJunk"}) {
			t.Fatalf("a drop after %d commands: %d in Junk (was %d), %d queued", after, len(junk), before, len(h.pending()))
		}
		s = again
	}

	// 5. A report is judged by the keywords of its own folder; junk reported where it is stays.
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderJunk).ID))
	junkRows := h.rows(model.FolderJunk)
	h.enqueue(model.Move(junkRows[0].ID, model.FolderInbox))
	must(t, s.RunActions(ctx()))
	if hasKeywords(h.imap.Messages("Junk")[0].Flags, nil, nil) && len(h.imap.Messages("INBOX")) == 0 {
		t.Error("junk was not moved to the Inbox")
	}
	var back imapserver.Message
	for _, m := range h.imap.Messages("INBOX") {
		if strings.Contains(string(m.Data), "pills") {
			back = m
		}
	}
	if !hasKeywords(back.Flags, []string{"$NotJunk"}, []string{"$Junk", "$Phishing"}) {
		t.Errorf("the mail moved out of Junk carries %v", back.Flags)
	}

	// 6. A change for a message renumbered away waits, untied from the old number; one never found
	// is given up and said so, its folder's modseq forgotten; one whose message is gone here is
	// done; a message gone on the server does not stop the changes behind it.
	h.imap.AddFolder("Work", "")
	must(t, s.SyncFolders(ctx()))
	h.imap.Deliver(msg{subject: "deleted elsewhere", id: "a@example.org"}.bytes(), "Work")
	work := h.folderAt("Work").ID
	must(t, s.SyncFolder(ctx(), work))
	lost := h.rowsIn(work)[0]
	h.enqueue(model.SetFlagged(lost.ID, true))
	h.renumberedUnder("Work", lost.UID, 9_999)
	must(t, s.RunActions(ctx()))
	if p := h.pending(); len(p) != 1 || p[0].SourceUID != 0 {
		t.Fatalf("queued %+v", p)
	}
	for range maxAttempts - 2 {
		must(t, s.RunActions(ctx()))
	}
	if h.folderAt("Work").HighestModSeq == 0 {
		t.Fatal("the modseq was forgotten too soon")
	}
	must(t, s.RunActions(ctx()))
	h.journal.saidGivenUp(t, gaveUpNote)
	if len(h.pending()) != 0 || h.folderAt("Work").HighestModSeq != 0 {
		t.Errorf("given up: %d queued, modseq %d", len(h.pending()), h.folderAt("Work").HighestModSeq)
	}
	for _, m := range h.imap.Messages("Work") {
		if len(m.Flags) != 0 {
			t.Errorf("the bystander was flagged: %v", m.Flags)
		}
	}
	must(t, s.SyncFolder(ctx(), work))
	gone := h.imap.Deliver(mail("goes"), "Work")
	h.imap.Deliver(mail("stays"), "Work")
	must(t, s.SyncFolder(ctx(), work))
	var goes, stays model.MessageRow
	for _, r := range h.rowsIn(work) {
		switch r.Subject {
		case "goes":
			goes = r
		case "stays":
			stays = r
		}
	}
	h.enqueue(model.Move(goes.ID, model.FolderArchive))
	h.enqueue(model.SetRead(goes.ID, true))
	h.enqueue(model.SetFlagged(stays.ID, true))
	h.removeOnServer("Work", gone)
	must(t, s.RunActions(ctx()))
	if len(h.pending()) != 0 || !slices.Contains(flagsOf(h.imap.Messages("Work"), "stays"), `\Flagged`) {
		t.Errorf("a gone message stopped the queue: %d queued", len(h.pending()))
	}

	// 7. A change queued for a message that has since left the store is done as nothing to do.
	h.enqueue(model.SetFlagged(stays.ID, false))
	must(t, h.store.RemoveMessage(ctx(), stays.ID))
	must(t, s.RunActions(ctx()))
	if len(h.pending()) != 0 {
		t.Errorf("%d queued for a message gone here", len(h.pending()))
	}
}

func flagsOf(msgs []imapserver.Message, word string) []string {
	for _, m := range msgs {
		if strings.Contains(string(m.Data), word) {
			return m.Flags
		}
	}
	return nil
}

// TestChangesTheServerRefusesOrCannotTake is what the queue does with servers of other means:
// without MOVE or UIDPLUS, refusing a flag for good, keeping no keywords, and while a large send
// is under way.
func TestChangesTheServerRefusesOrCannotTake(t *testing.T) {
	t.Parallel()
	// A server without MOVE copies and marks; without UIDPLUS it never expunges what is not ours.
	for _, opts := range []imapserver.Options{{NoMove: true}, {NoUIDPlus: true}, {NoMove: true, NoUIDPlus: true}} {
		h := newHarness(t, harnessOptions{imap: opts})
		mine := h.imap.Deliver(msg{subject: "mine", id: "m@example.org"}.bytes(), "INBOX")
		h.imap.Deliver(msg{subject: "marked by another client", id: "o@example.org"}.bytes(), "INBOX")
		h.imap.Deliver(mail("in Trash"), "Trash")
		h.imap.Deliver(mail("also in Trash"), "Trash")
		s := h.synced()
		must(t, s.SyncFolder(ctx(), h.folder(model.FolderTrash).ID))
		var mineRow model.MessageRow
		for _, r := range h.rows(model.FolderInbox) {
			if r.Subject == "mine" {
				mineRow = r
			}
		}
		h.enqueue(model.Delete(mineRow.ID))
		h.enqueue(model.SetFlagged(mineRow.ID, true))
		side := h.side("INBOX")
		_, err := side.Move(ctx(), []uint32{mine}, "Trash")
		must(t, err)
		side.Logout(ctx())
		must(t, s.RunActions(ctx()))
		// Without UIDPLUS the original is left marked, never expunged beside another client's.
		wantInbox := 1
		if opts.NoUIDPlus && opts.NoMove {
			wantInbox = 2
		}
		if len(h.pending()) != 0 || len(h.imap.Messages("INBOX")) != wantInbox {
			t.Errorf("%+v: %d queued, %d in the Inbox", opts, len(h.pending()), len(h.imap.Messages("INBOX")))
		}
		// A delete in Trash is for good where the server can expunge only what it names.
		var bin model.MessageRow
		for _, r := range h.rows(model.FolderTrash) {
			if r.Subject == "in Trash" {
				bin = r
			}
		}
		h.enqueue(model.Delete(bin.ID))
		must(t, s.RunActions(ctx()))
		before := len(h.imap.Messages("Trash"))
		if !opts.NoUIDPlus && before != 2 { // mine and the other in Trash
			t.Errorf("%+v: %d in Trash after a delete for good", opts, before)
		}
	}

	// A flag refused for good is undone at once, nothing left queued to hold up later changes; a
	// report with no keywords kept still moves.
	h := newHarness(t)
	h.imap.AddFolder("Junk", `\Junk`)
	h.imap.Deliver(mail("a"), "INBOX")
	h.imap.Deliver(mail("cheap pills"), "INBOX")
	s := h.synced()
	var a, pills model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		if r.Subject == "a" {
			a = r.ID
		} else {
			pills = r.ID
		}
	}
	h.imap.RefuseStores()
	h.enqueue(model.SetRead(a, true))
	if got, _ := h.message(a); !got.IsRead {
		t.Fatal("not read here")
	}
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	if got, _ := h.message(a); got.IsRead {
		t.Error("read here though the server refused")
	}
	h.enqueue(model.Move(pills, model.FolderJunk))
	s.Disconnect()
	must(t, h.syncer().RunActions(ctx()))
	if len(h.pending()) != 0 || len(h.imap.Messages("Junk")) != 1 || slices.Contains(h.flagsIn("Junk"), "$Junk") {
		t.Errorf("a move with its keywords refused: %d queued, flags %v", len(h.pending()), h.imap.Messages("Junk"))
	}

	// While SMTP takes a message the queue holds no IMAP connection; a mark-read queued while a
	// large copy is filed in Sent reaches the server before the upload ends.
	l := newHarness(t)
	l.imap.Deliver(mail("to read"), "INBOX")
	data := draftData(t, "")
	serverDraft := l.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`)
	ls := l.synced()
	id := l.localDraft(serverDraft, data, "draft1@example.org")
	var mu sync.Mutex
	held := -1
	l.smtp.OnMailFrom(func() {
		b := ls.brokerNow()
		b.mu.Lock()
		defer b.mu.Unlock()
		mu.Lock()
		defer mu.Unlock()
		held = b.ownerOut
	})
	l.imap.HoldAppends()
	defer l.imap.ReleaseAppends()
	l.enqueue(model.Send(id))
	done := make(chan error, 1)
	go func() { done <- ls.RunActions(ctx()) }()
	wait.Until(t, "the copy for Sent to go up", func() bool {
		return slices.ContainsFunc(l.imap.ServedCommands(), func(c string) bool { return strings.Contains(c, " APPEND ") })
	})
	l.enqueue(model.SetRead(l.rows(model.FolderInbox)[0].ID, true))
	wait.Until(t, "the mark-read to reach the server while the upload is held", func() bool {
		m := l.imap.Messages("INBOX")
		return len(m) == 1 && slices.Contains(m[0].Flags, `\Seen`)
	})
	l.imap.ReleaseAppends()
	must(t, wait.Recv(t, "the send", done))
	mu.Lock()
	defer mu.Unlock()
	if held != 0 || len(l.smtp.Received()) != 1 || len(l.imap.Messages("Sent")) != 1 || len(l.pending()) != 0 {
		t.Errorf("the queue held %d connections during SMTP; sent %d, filed %d, %d queued", held,
			len(l.smtp.Received()), len(l.imap.Messages("Sent")), len(l.pending()))
	}
}
