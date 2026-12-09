// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// draftData is a draft as the composer writes it: To Bo, Cc Cy, Bcc Dee.
func draftData(t *testing.T, messageID string) []byte {
	t.Helper()
	if messageID == "" {
		messageID = "draft1@example.org"
	}
	b, err := mime.Write(mime.Outgoing{
		From: mime.Address{Name: "Göran", Email: "jk@example.org"},
		To:   []mime.Address{{Name: "Bo", Email: "bo@example.org"}}, Cc: []mime.Address{{Email: "cy@example.org"}},
		Bcc: []mime.Address{{Email: "dee@example.org"}}, Subject: "Plans", TextBody: "See you at noon",
		Date: fixedNow, MessageID: messageID,
	}, true)
	must(t, err)
	return b
}

// localDraft is a draft row in Drafts numbered uid (0: never saved to the server), holding data.
func (h *harness) localDraft(uid uint32, data []byte, header string) model.MessageID {
	h.t.Helper()
	drafts := h.folder(model.FolderDrafts)
	ids, err := h.store.UpsertMessages(ctx(), drafts.ID, []model.MessageRow{{
		UID: uid, Thread: "draft1@example.org", From: model.Address{Email: "jk@example.org"},
		To: []model.Address{{Email: "bo@example.org"}}, Subject: "Plans", Date: fixedNow, IsRead: true,
		InboxClass: model.InboxFocused, ThreadCount: 1, MessageIDHeader: header,
	}})
	must(h.t, err)
	h.keepBody(nil, ids[0], data)
	return ids[0]
}

func (h *harness) draft(uid uint32) model.MessageID {
	return h.localDraft(uid, draftData(h.t, ""), "draft1@example.org")
}

func (h *harness) message(id model.MessageID) (model.MessageRow, bool) {
	h.t.Helper()
	r, err := h.store.Message(ctx(), id)
	if errors.Is(err, store.ErrNoSuchMessage) {
		return model.MessageRow{}, false
	}
	must(h.t, err)
	return r, true
}

func texts(msgs []imapserver.Message) []string {
	var out []string
	for _, m := range msgs {
		out = append(out, string(m.Data))
	}
	return out
}

// ActionTests.deleteMovesToTrashOnServer
func TestADeleteMovesToTrashOnTheServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("bin me"), "INBOX")
	s := h.synced()
	id := h.rows(model.FolderInbox)[0].ID
	h.enqueue(model.Delete(id))
	must(t, s.RunActions(ctx()))
	trash := h.imap.Messages("Trash")
	if len(h.imap.Messages("INBOX")) != 0 || len(trash) != 1 || len(h.pending()) != 0 {
		t.Fatalf("inbox %d, trash %d, queued %d", len(h.imap.Messages("INBOX")), len(trash), len(h.pending()))
	}
	// Settled with the uid the server gave it.
	if rows := h.rows(model.FolderTrash); len(rows) != 1 || rows[0].UID != trash[0].UID || rows[0].ID != id {
		t.Errorf("trash rows = %+v", rows)
	}
}

// ActionTests.archiveCreatesFolderWhenMissing
func TestArchivingMakesTheFolderWhenMissing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("keep for later"), "INBOX")
	s := h.synced()
	archive := h.folder(model.FolderArchive)
	id := h.rows(model.FolderInbox)[0].ID
	h.enqueue(model.Move(id, model.FolderArchive))
	must(t, s.RunActions(ctx()))
	if len(h.imap.Messages("INBOX")) != 0 || len(h.imap.Messages(archive.Path)) != 1 || len(h.pending()) != 0 {
		t.Fatal("not archived")
	}
	must(t, s.SyncFolders(ctx()))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderArchive).ID))
	if rows := h.rows(model.FolderArchive); len(rows) != 1 || rows[0].ID != id {
		t.Errorf("archive rows = %+v", rows)
	}
}

// ActionTests.aMissingFolderIsMadeUnderTheInboxWhereTheServerKeepsThem
func TestAMissingFolderIsMadeUnderTheInboxWhereTheServerKeepsThem(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{bare: true})
	h.imap.KeepFoldersUnderInbox(true)
	for _, f := range []string{"Sent", "Drafts", "Trash"} {
		h.imap.AddFolder("INBOX."+f, `\`+f)
	}
	h.imap.Deliver(mail("keep for later"), "INBOX")
	s := h.synced()
	h.enqueue(model.Move(h.rows(model.FolderInbox)[0].ID, model.FolderArchive))
	must(t, s.RunActions(ctx()))
	if len(h.imap.Messages("INBOX")) != 0 || len(h.imap.Messages("INBOX.Archive")) != 1 || len(h.pending()) != 0 {
		t.Error("not archived under the Inbox")
	}
}

// ActionTests.aServerWithOnlyAnInboxGetsItsFolderWhereItsNamespaceSays
func TestAServerWithOnlyAnInboxGetsItsFolderWhereItsNamespaceSays(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{bare: true})
	h.imap.KeepFoldersUnderInbox(true)
	h.imap.Deliver(mail("keep for later"), "INBOX")
	s := h.synced()
	h.enqueue(model.Move(h.rows(model.FolderInbox)[0].ID, model.FolderArchive))
	must(t, s.RunActions(ctx()))
	if len(h.imap.Messages("INBOX.Archive")) != 1 || len(h.pending()) != 0 {
		t.Error("not archived where the namespace says")
	}
}

// ActionTests.aFolderMadeAtTheWrongPlaceMovesWithWhatWaitsOnIt
func TestAFolderMadeAtTheWrongPlaceMovesWithWhatWaitsOnIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{bare: true})
	h.imap.KeepFoldersUnderInbox(false)
	h.imap.Deliver(mail("keep for later"), "INBOX")
	s := h.synced()
	h.enqueue(model.Move(h.rows(model.FolderInbox)[0].ID, model.FolderArchive))
	if err := s.RunActions(ctx()); err == nil {
		t.Fatal("the server made a folder outside the Inbox")
	}
	h.imap.AddFolder("INBOX.Sent", `\Sent`)
	must(t, s.SyncFolders(ctx()))
	must(t, s.RunActions(ctx()))
	if len(h.imap.Messages("INBOX.Archive")) != 1 || len(h.pending()) != 0 {
		t.Error("not archived")
	}
	folders, err := h.store.Folders(ctx(), h.account.ID)
	must(t, err)
	var archives []string
	for _, f := range folders {
		if f.Kind == model.FolderArchive {
			archives = append(archives, f.Path)
		}
	}
	if !slices.Equal(archives, []string{"INBOX.Archive"}) {
		t.Errorf("archives = %v", archives)
	}
}

// ActionTests.aDropWhileSavingADraftStillLeavesOneCopy
func TestADropWhileSavingADraftStillLeavesOneCopy(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	data := draftData(t, "")
	saved := h.imap.Deliver(data, "Drafts", `\Draft`, `\Seen`)
	s := h.synced()
	id := h.localDraft(saved, data, "draft1@example.org")
	h.enqueue(model.SaveDraft(id))
	h.imap.DropAtAppend("Drafts", true)
	_ = s.RunActions(ctx())
	s.Disconnect()
	must(t, s.RunActions(ctx()))
	drafts := h.imap.Messages("Drafts")
	row, _ := h.message(id)
	if len(drafts) != 1 || row.UID != drafts[0].UID || len(h.pending()) != 0 {
		t.Errorf("drafts %d, row uid %d", len(drafts), row.UID)
	}
}

// ActionTests.flagAndReadReachServer
func TestFlagAndReadReachTheServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("mark me"), "INBOX")
	s := h.synced()
	id := h.rows(model.FolderInbox)[0].ID
	h.enqueue(model.SetRead(id, true))
	h.enqueue(model.SetFlagged(id, true))
	must(t, s.RunActions(ctx()))
	if got := h.imap.Messages("INBOX")[0].Flags; !slices.Equal(got, []string{`\Flagged`, `\Seen`}) {
		t.Errorf("flags = %v", got)
	}
	h.enqueue(model.SetRead(id, false))
	must(t, s.RunActions(ctx()))
	if got := h.imap.Messages("INBOX")[0].Flags; !slices.Equal(got, []string{`\Flagged`}) || len(h.pending()) != 0 {
		t.Errorf("flags = %v", got)
	}
}

// ActionTests.saveDraftKeepsOneCopyOnTheServer
func TestSavingADraftKeepsOneCopyOnTheServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	id := h.draft(0)
	for range 2 {
		h.enqueue(model.SaveDraft(id))
		must(t, s.RunActions(ctx()))
		drafts := h.imap.Messages("Drafts")
		row, _ := h.message(id)
		if len(drafts) != 1 || !slices.Contains(drafts[0].Flags, `\Draft`) || row.UID != drafts[0].UID {
			t.Fatalf("drafts = %+v, row uid %d", drafts, row.UID)
		}
	}
}

// ActionTests.actionReplayedOnceAfterDrop
func TestAChangeIsReplayedOnceAfterADrop(t *testing.T) {
	t.Parallel()
	for after := 1; after <= 6; after++ {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			h := newHarness(t)
			h.imap.Deliver(mail("drop me"), "INBOX")
			first := h.synced()
			h.enqueue(model.Delete(h.rows(model.FolderInbox)[0].ID))
			first.Disconnect()
			h.imap.DropNextConnection(after)
			s := h.syncer()
			_ = s.RunActions(ctx())
			must(t, s.RunActions(ctx()))
			if len(h.imap.Messages("Trash")) != 1 || len(h.imap.Messages("INBOX")) != 0 || len(h.pending()) != 0 {
				t.Fatal("not replayed once")
			}
			must(t, s.SyncFolder(ctx(), h.folder(model.FolderTrash).ID))
			if n := len(h.rows(model.FolderTrash)); n != 1 {
				t.Errorf("%d in Trash here", n)
			}
		})
	}
}

// ActionTests.actionReplayedOnceAfterDropWithoutMove
func TestAChangeIsReplayedOnceAfterADropWithoutMove(t *testing.T) {
	t.Parallel()
	for after := 1; after <= 9; after++ {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			h := newHarness(t, harnessOptions{imap: imapserver.Options{NoMove: true}})
			h.imap.Deliver(msg{subject: "drop me by copy", id: "copy@example.org"}.bytes(), "INBOX")
			first := h.synced()
			must(t, first.SyncFolder(ctx(), h.folder(model.FolderTrash).ID))
			h.enqueue(model.Delete(h.rows(model.FolderInbox)[0].ID))
			first.Disconnect()
			h.imap.DropNextConnection(after)
			s := h.syncer()
			_ = s.RunActions(ctx())
			must(t, s.RunActions(ctx()))
			if len(h.imap.Messages("Trash")) != 1 || len(h.imap.Messages("INBOX")) != 0 || len(h.pending()) != 0 {
				t.Errorf("trash %d, inbox %d", len(h.imap.Messages("Trash")), len(h.imap.Messages("INBOX")))
			}
		})
	}
}

// renumberedUnder deletes uid from the folder elsewhere, delivers a bystander and renumbers it.
func (h *harness) renumberedUnder(folder string, uid uint32, validity uint32) {
	side := h.side(folder)
	must(h.t, side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{uid}, true))
	must(h.t, side.Expunge(ctx(), []uint32{uid}))
	side.Logout(ctx())
	h.imap.Deliver(msg{subject: "bystander", id: "c@example.org"}.bytes(), folder)
	h.imap.Renumber(folder, validity)
}

// ActionTests.queuedActionsFollowARenumberedFolder
func TestQueuedChangesFollowARenumberedFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	first := h.imap.Deliver(msg{subject: "deleted elsewhere", id: "a@example.org"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "bin me", id: "b@example.org"}.bytes(), "INBOX")
	s := h.synced()
	var id model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		if r.Subject == "bin me" {
			id = r.ID
		}
	}
	h.enqueue(model.Delete(id))
	if p := h.pending(); p[0].SourceUID != 2 {
		t.Fatalf("queued with uid %d", p[0].SourceUID)
	}
	// "bin me" is now uid 1 and the bystander has uid 2.
	h.renumberedUnder("INBOX", first, 9_999)
	must(t, s.RunActions(ctx()))
	inbox := h.imap.Messages("INBOX")
	if len(inbox) != 1 || !strings.Contains(string(inbox[0].Data), "bystander") ||
		len(h.imap.Messages("Trash")) != 1 || len(h.pending()) != 0 {
		t.Errorf("inbox %v", texts(inbox))
	}
}

// ActionTests.actionForAMessageGoneFromARenumberedFolderWaits
func TestAChangeForAMessageGoneFromARenumberedFolderWaits(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	only := h.imap.Deliver(msg{subject: "deleted elsewhere", id: "a@example.org"}.bytes(), "INBOX")
	s := h.synced()
	h.enqueue(model.SetFlagged(h.rows(model.FolderInbox)[0].ID, true))
	h.renumberedUnder("INBOX", only, 9_999)
	must(t, s.RunActions(ctx()))
	if len(h.imap.Messages("INBOX")[0].Flags) != 0 {
		t.Error("the bystander was flagged")
	}
	// Left queued, no longer tied to the old number.
	if p := h.pending(); len(p) != 1 || p[0].SourceUID != 0 {
		t.Errorf("queued %+v", p)
	}
}

// ActionTests.deleteMakesTrashWhenTheAccountHasNone
func TestADeleteMakesTrashWhenTheAccountHasNone(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{bare: true})
	h.imap.Deliver(mail("bin me"), "INBOX")
	h.imap.Deliver(mail("spam"), "INBOX")
	s := h.synced()
	rows := h.rows(model.FolderInbox)
	h.enqueue(model.Delete(rows[0].ID))
	h.enqueue(model.Move(rows[1].ID, model.FolderJunk))
	must(t, s.RunActions(ctx()))
	if len(h.imap.Messages(h.folder(model.FolderTrash).Path)) != 1 || len(h.imap.Messages(h.folder(model.FolderJunk).Path)) != 1 ||
		len(h.imap.Messages("INBOX")) != 0 || len(h.pending()) != 0 {
		t.Error("not moved")
	}
}

// ActionTests.cleanUpWithoutUIDPlusNeverExpungesOthers
func TestACleanUpWithoutUIDPlusNeverExpungesOthers(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{imap: imapserver.Options{NoMove: true, NoUIDPlus: true}})
	mine := h.imap.Deliver(msg{subject: "mine", id: "m@example.org"}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "marked by another client", id: "o@example.org"}.bytes(), "INBOX")
	s := h.synced()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderTrash).ID))
	h.enqueue(model.Delete(h.rows(model.FolderInbox)[0].ID))
	// Our copy reached Trash and the original was marked before a drop; another client marked a
	// message of its own meanwhile.
	side := h.side("INBOX")
	_, err := side.Move(ctx(), []uint32{mine}, "Trash")
	must(t, err)
	must(t, side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{2}, true))
	side.Logout(ctx())
	must(t, s.RunActions(ctx()))
	if len(h.imap.Messages("INBOX")) != 2 || len(h.imap.Messages("Trash")) != 1 || len(h.pending()) != 0 {
		t.Errorf("inbox %d, trash %d", len(h.imap.Messages("INBOX")), len(h.imap.Messages("Trash")))
	}
}

// ActionTests.moveAlreadyGoneFromSourceCountsAsDone
func TestAMoveAlreadyGoneFromItsSourceIsDone(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	uid := h.imap.Deliver(mail("moved elsewhere"), "INBOX")
	s := h.synced()
	h.enqueue(model.Delete(h.rows(model.FolderInbox)[0].ID))
	side := h.side("INBOX")
	_, err := side.Move(ctx(), []uint32{uid}, "Trash")
	must(t, err)
	side.Logout(ctx())
	must(t, s.RunActions(ctx()))
	if len(h.imap.Messages("Trash")) != 1 || len(h.pending()) != 0 {
		t.Fatal("not done")
	}
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderTrash).ID))
	if n := len(h.rows(model.FolderTrash)); n != 1 {
		t.Errorf("%d in Trash", n)
	}
}

// ActionTests.actionsOnAnUnsettledMoveFollowTheMessage
func TestChangesOnAnUnsettledMoveFollowTheMessage(t *testing.T) {
	t.Parallel()
	for _, uidPlus := range []bool{true, false} {
		t.Run(fmt.Sprint(uidPlus), func(t *testing.T) {
			h := newHarness(t, harnessOptions{imap: imapserver.Options{NoUIDPlus: !uidPlus}})
			h.imap.Deliver(msg{subject: "move then flag", id: "follow@example.org"}.bytes(), "INBOX")
			s := h.synced()
			id := h.rows(model.FolderInbox)[0].ID
			h.enqueue(model.Delete(id))
			h.enqueue(model.SetFlagged(id, true))
			if p := h.pending(); p[len(p)-1].SourceUID != 0 {
				t.Fatalf("queued with uid %d", p[len(p)-1].SourceUID)
			}
			must(t, s.RunActions(ctx()))
			trash := h.imap.Messages("Trash")
			if len(trash) != 1 || !slices.Contains(trash[0].Flags, `\Flagged`) || len(h.pending()) != 0 {
				t.Errorf("trash = %+v", trash)
			}
		})
	}
}

// ActionTests.permanentDeleteFromTrash
func TestADeleteInTrashIsForGood(t *testing.T) {
	t.Parallel()
	for _, uidPlus := range []bool{true, false} {
		t.Run(fmt.Sprint(uidPlus), func(t *testing.T) {
			h := newHarness(t, harnessOptions{imap: imapserver.Options{NoUIDPlus: !uidPlus}})
			h.imap.Deliver(mail("gone for good"), "Trash")
			h.imap.Deliver(mail("stays"), "Trash")
			s := h.synced()
			must(t, s.SyncFolder(ctx(), h.folder(model.FolderTrash).ID))
			h.enqueue(model.Delete(h.rows(model.FolderTrash)[0].ID))
			must(t, s.RunActions(ctx()))
			trash := h.imap.Messages("Trash")
			if uidPlus && len(trash) != 1 {
				t.Errorf("%d in Trash", len(trash))
			}
			// Without UIDPLUS a plain EXPUNGE could take other messages; it is left marked.
			if !uidPlus && (len(trash) != 2 || !slices.Contains(trash[0].Flags, `\Deleted`)) {
				t.Errorf("trash = %+v", trash)
			}
			if len(h.pending()) != 0 {
				t.Error("still queued")
			}
			must(t, s.SyncFolder(ctx(), h.folder(model.FolderTrash).ID))
			if got := subjects(h.rows(model.FolderTrash)); !slices.Equal(got, []string{"stays"}) {
				t.Errorf("trash here = %v", got)
			}
		})
	}
}

// ActionTests.actionsRunBeforeAFolderIsSynced
func TestChangesRunBeforeAFolderIsSynced(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("moving"), "INBOX")
	s := h.synced()
	h.enqueue(model.Delete(h.rows(model.FolderInbox)[0].ID))
	// Syncing the source first must not bring the message back.
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	if len(h.rows(model.FolderInbox)) != 0 || len(h.imap.Messages("Trash")) != 1 {
		t.Error("the message came back")
	}
}

// lostChange queues a flag for a message the server then loses under a renumbering.
func lostChange(h *harness) (*Syncer, model.MessageID) {
	h.imap.Deliver(msg{subject: "deleted elsewhere", id: "a@example.org"}.bytes(), "INBOX")
	s := h.synced()
	id := h.rows(model.FolderInbox)[0].ID
	h.enqueue(model.SetFlagged(id, true))
	h.renumberedUnder("INBOX", 1, 9_999)
	return s, id
}

// QueueTests.anActionThatIsNeverFoundIsGivenUpAndSaidSo
func TestAChangeThatIsNeverFoundIsGivenUpAndSaidSo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s, _ := lostChange(h)
	for range maxAttempts - 1 {
		must(t, s.RunActions(ctx()))
		if n := len(h.pending()); n != 1 {
			t.Fatalf("%d queued", n)
		}
	}
	if err := s.RunActions(ctx()); !errors.Is(err, ErrActionAbandoned) {
		t.Fatalf("err = %v", err)
	}
	if len(h.pending()) != 0 || len(h.imap.Messages("INBOX")[0].Flags) != 0 {
		t.Error("not given up")
	}
}

// QueueTests.aGivenUpFlagChangeForgetsTheFoldersModSeq
func TestAGivenUpFlagChangeForgetsTheFoldersModSeq(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s, _ := lostChange(h)
	for range maxAttempts - 1 {
		must(t, s.RunActions(ctx()))
	}
	if h.modseq(model.FolderInbox) == 0 {
		t.Fatal("forgotten too soon")
	}
	if err := s.RunActions(ctx()); !errors.Is(err, ErrActionAbandoned) {
		t.Fatalf("err = %v", err)
	}
	if h.modseq(model.FolderInbox) != 0 {
		t.Error("the modseq stayed")
	}
}

// QueueTests.anActionWhoseMessageIsGoneHereIsDone
func TestAChangeWhoseMessageIsGoneHereIsDone(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s, id := lostChange(h)
	must(t, h.store.RemoveMessage(ctx(), id))
	must(t, s.RunActions(ctx()))
	if n := len(h.pending()); n != 0 {
		t.Errorf("%d queued", n)
	}
}

// The plan's Review Focus: a queued change whose message is gone on the server is done as nothing
// to do, is not retried, and does not stop the changes behind it.
func TestAGoneMessageDoesNotStopTheQueue(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	gone := h.imap.Deliver(mail("deleted elsewhere"), "INBOX")
	h.imap.Deliver(mail("flag me"), "INBOX")
	s := h.synced()
	rows := h.rows(model.FolderInbox)
	h.enqueue(model.Move(rows[0].ID, model.FolderArchive))
	h.enqueue(model.SetRead(rows[0].ID, true))
	h.enqueue(model.SetFlagged(rows[1].ID, true))
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{gone}, true))
	must(t, side.Expunge(ctx(), []uint32{gone}))
	side.Logout(ctx())
	must(t, s.RunActions(ctx()))
	if n := len(h.pending()); n != 0 {
		t.Errorf("%d queued", n)
	}
	if inbox := h.imap.Messages("INBOX"); len(inbox) != 1 || !slices.Contains(inbox[0].Flags, `\Flagged`) {
		t.Errorf("inbox = %+v", inbox)
	}
	if n := len(h.imap.Messages("Archive")); n != 0 {
		t.Errorf("%d archived", n)
	}
}

// QueueTests.deletingADraftTheServerNeverHadIsDoneAtOnce
func TestDeletingADraftTheServerNeverHadIsDoneAtOnce(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	h.enqueue(model.Delete(h.draft(0)))
	must(t, s.RunActions(ctx()))
	if n := len(h.pending()); n != 0 {
		t.Errorf("%d queued", n)
	}
}

// QueueTests.aDraftDeletedBeforeItsSaveRanNeverReachesTheServer
func TestADraftDeletedBeforeItsSaveRanNeverReachesTheServer(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.synced()
	id := h.draft(0)
	h.enqueue(model.SaveDraft(id))
	h.enqueue(model.Delete(id))
	must(t, s.RunActions(ctx()))
	if len(h.pending()) != 0 || len(h.imap.Messages("Drafts")) != 0 || len(h.imap.Messages("Trash")) != 0 {
		t.Error("the draft reached the server")
	}
}

// ResyncSyncTests.aRefusedFlagChangeGoesBackToTheServersState
func TestARefusedFlagChangeGoesBackToTheServersState(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("a"), "INBOX")
	s := h.synced()
	id := h.rows(model.FolderInbox)[0].ID
	h.imap.RefuseStores()
	h.enqueue(model.SetRead(id, true))
	if !h.rows(model.FolderInbox)[0].IsRead {
		t.Fatal("not read here")
	}
	if err := s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID); !errors.Is(err, imap.ErrNo) {
		t.Fatalf("err = %v", err)
	}
	if h.rows(model.FolderInbox)[0].IsRead {
		t.Error("read here though the server refused")
	}
}

// QueueTests.aQueuedChangeReachesTheServerWithoutARefresh, at the queue: Do shows the change at
// once and Run takes it to the server.
func TestAChangeDoneReachesTheServerOnARun(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("flag me"), "INBOX")
	s := h.synced()
	var changed []model.AccountID
	q := &Queue{Store: h.store, Syncers: SyncerMap{h.account.ID: s}, Changed: func(a model.AccountID) { changed = append(changed, a) }}
	id := h.rows(model.FolderInbox)[0].ID
	n, err := q.Do(ctx(), model.SetFlagged(id, true))
	must(t, err)
	if n == 0 || !h.rows(model.FolderInbox)[0].IsFlagged || !slices.Equal(changed, []model.AccountID{h.account.ID}) {
		t.Fatalf("id %d, changed %v", n, changed)
	}
	must(t, q.Run(ctx(), h.account.ID))
	if !slices.Contains(h.imap.Messages("INBOX")[0].Flags, `\Flagged`) || len(h.pending()) != 0 {
		t.Error("not on the server")
	}
	if err := q.Run(ctx(), model.NewAccountID()); !errors.Is(err, ErrNoSyncer) {
		t.Errorf("err = %v", err)
	}
}

// QueueTests: a run with nothing queued opens no connection.
func TestARunWithNothingQueuedConnectsToNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	must(t, h.syncer().RunActions(ctx()))
	if n := h.imap.LoginAttempts(); n != 0 {
		t.Errorf("%d logins", n)
	}
}

// A move the server numbers without saying (no UIDPLUS) is followed to its new uid by its
// Message-ID, so a change queued behind it, run later, reaches the moved message.
func TestAChangeBehindAMoveWithoutUIDPlusReachesTheMovedMessage(t *testing.T) {
	t.Parallel()
	h := newHarness(t, harnessOptions{imap: imapserver.Options{NoUIDPlus: true}})
	h.imap.Deliver(msg{subject: "move me", id: "m1@example.org"}.bytes(), "INBOX")
	s := h.synced()
	id := h.rows(model.FolderInbox)[0].ID
	h.enqueue(model.Move(id, model.FolderTrash))
	h.enqueue(model.SetFlagged(id, true))
	// The move alone, as a run that ends after it.
	must(t, s.withLease(ctx(), RoleQueue, func(_ context.Context, c *imap.Client) error {
		r, err := s.newRunner(ctx(), c, func() bool { return true })
		if err != nil {
			return err
		}
		_, err = r.run(h.pending()[:1])
		return err
	}))
	must(t, s.RunActions(ctx()))
	trash := h.imap.Messages("Trash")
	if len(trash) != 1 || !slices.Contains(trash[0].Flags, `\Flagged`) || len(h.pending()) != 0 {
		t.Fatalf("trash %+v, %d queued", trash, len(h.pending()))
	}
}
