// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

func (h *harness) modseq(kind model.FolderKind) uint64 { return h.folder(kind).HighestModSeq }

// ResyncSyncTests.anUnchangedFolderMakesNoFlagFetch
func TestAnUnchangedFolderMakesNoFlagFetch(t *testing.T) {
	t.Parallel()
	for _, o := range []resyncOffer{offerQResync, offerCondstoreOnly} {
		t.Run(string(o), func(t *testing.T) {
			h := newHarness(t)
			h.offer(o)
			h.imap.Deliver(mail("a"), "INBOX")
			h.imap.Deliver(mail("b"), "INBOX")
			s := h.synced()
			h.imap.ForgetServedCommands()
			must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
			served := h.imap.ServedCommands()
			if len(served) == 0 || slices.ContainsFunc(served, func(c string) bool { return strings.Contains(c, "FLAGS") }) {
				t.Errorf("served %v", served)
			}
			if n := len(h.rows(model.FolderInbox)); n != 2 {
				t.Errorf("%d rows", n)
			}
		})
	}
}

// ResyncSyncTests.aRenumberedFolderStillStartsOver
func TestARenumberedFolderStillStartsOver(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(mail("a"), "INBOX")
	s := h.synced()
	h.imap.Renumber("INBOX", 4242)
	h.imap.Deliver(mail("b"), "INBOX")
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	if got := sortedSubjects(h.rows(model.FolderInbox)); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("subjects = %v", got)
	}
	f := h.folder(model.FolderInbox)
	if f.UIDValidity != 4242 || f.HighestModSeq != h.imap.HighestModSeq("INBOX") {
		t.Errorf("folder = %+v", f)
	}
}

// ResyncSyncTests.aFailedReconcileForgetsTheModSeq
func TestAFailedReconcileForgetsTheModSeq(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.offer(offerCondstoreOnly)
	uid := h.imap.Deliver(mail("a"), "INBOX")
	s := h.synced()
	if h.modseq(model.FolderInbox) == 0 {
		t.Fatal("no modseq remembered")
	}
	// The connection drops after the SELECT: the reconcile's first command, for the flag changed
	// after the sync selectAt runs, finds it gone.
	s.Disconnect()
	at := selectAt(t, h, s)
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Seen`}, []uint32{uid}, true))
	side.Logout(ctx())
	h.imap.DropNextConnection(at)
	if err := s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID); err == nil {
		t.Fatal("the sync went through")
	}
	if m := h.modseq(model.FolderInbox); m != 0 {
		t.Errorf("modseq %d kept", m)
	}
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	if !h.rows(model.FolderInbox)[0].IsRead {
		t.Error("not read")
	}
}

// selectAt is how many commands a fresh connection of s sends up to and with its SELECT of the
// Inbox, found by a sync of its own.
func selectAt(t *testing.T, h *harness, s *Syncer) int {
	t.Helper()
	h.imap.ForgetServedCommands()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	s.Disconnect()
	// The LOGOUTs of connections a disconnect let go reach the server beside the sync's commands.
	served := slices.DeleteFunc(h.imap.ServedCommands(), func(c string) bool { return strings.Contains(c, "LOGOUT") })
	i := slices.IndexFunc(served, func(c string) bool { return strings.Contains(c, "SELECT") })
	if i < 0 {
		t.Fatalf("no SELECT in %v", served)
	}
	return i + 1
}

// ResyncSyncTests.aModSeqThatWentBackRunsTheFullReconcile
func TestAModSeqThatWentBackRunsTheFullReconcile(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	uid := h.imap.Deliver(mail("a"), "INBOX")
	for _, s := range []string{"b", "c", "d"} {
		h.imap.Deliver(mail(s), "INBOX")
	}
	s := h.synced()
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Seen`}, []uint32{uid}, true))
	side.Logout(ctx())
	h.imap.RewindModSeq("INBOX")
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	if !h.rows(model.FolderInbox)[0].IsRead {
		t.Error("not read")
	}
}

// ResyncSyncTests.aFolderWithoutModSeqKeepsTheFullReconcile
func TestAFolderWithoutModSeqKeepsTheFullReconcile(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.WithholdModSeq("INBOX")
	uid := h.imap.Deliver(mail("a"), "INBOX")
	s := h.synced()
	if m := h.modseq(model.FolderInbox); m != 0 {
		t.Fatalf("modseq %d", m)
	}
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Flagged`}, []uint32{uid}, true))
	side.Logout(ctx())
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	if !h.rows(model.FolderInbox)[0].IsFlagged || h.modseq(model.FolderInbox) != 0 {
		t.Error("the flag did not come")
	}
}

// ResyncSyncTests.anEmptyFolderStillRemembersItsModSeq
func TestAnEmptyFolderStillRemembersItsModSeq(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	trash := h.folder(model.FolderTrash).ID
	must(t, s.SyncFolder(ctx(), trash))
	if h.modseq(model.FolderTrash) == 0 {
		t.Error("no modseq")
	}
	h.imap.Deliver(mail("thrown away"), "Trash")
	must(t, s.SyncFolder(ctx(), trash))
	if got := subjects(h.rows(model.FolderTrash)); !slices.Equal(got, []string{"thrown away"}) {
		t.Errorf("trash = %v", got)
	}
}

// ResyncSyncTests.idleInboxSeesARemovalUnderQResync
func TestAnIdleSeesARemovalUnderQResync(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	uid := h.imap.Deliver(mail("a"), "INBOX")
	s := h.synced()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.imap.WaitUntilIdling()
		side := h.side("INBOX")
		_ = side.SetFlags(ctx(), []string{`\Deleted`}, []uint32{uid}, true)
		_ = side.Expunge(ctx(), []uint32{uid})
		side.Logout(ctx())
	}()
	changed, err := s.Idle(ctx(), h.folder(model.FolderInbox).ID)
	must(t, err)
	if !changed {
		t.Error("no change seen")
	}
	<-done
}

// ResyncSyncTests.aRefusedQResyncSelectForgetsTheModSeq
func TestARefusedQResyncSelectForgetsTheModSeq(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	uid := h.imap.Deliver(mail("a"), "INBOX")
	s := h.synced()
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Seen`}, []uint32{uid}, true))
	side.Logout(ctx())
	h.imap.RefuseNextQResyncSelect()
	if err := s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID); err == nil {
		t.Fatal("the refused SELECT went through")
	}
	if m := h.modseq(model.FolderInbox); m != 0 {
		t.Errorf("modseq %d kept", m)
	}
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	if !h.rows(model.FolderInbox)[0].IsRead {
		t.Error("not read")
	}
}

// ResyncSyncTests.anEmptyFolderIsSelectedWithoutAQResyncPoint
func TestAnEmptyFolderIsSelectedWithoutAQResyncPoint(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncer()
	must(t, s.SyncFolders(ctx()))
	trash := h.folder(model.FolderTrash).ID
	must(t, s.SyncFolder(ctx(), trash))
	h.imap.ForgetServedCommands()
	must(t, s.SyncFolder(ctx(), trash))
	var selects []string
	for _, c := range h.imap.ServedCommands() {
		if strings.Contains(c, "SELECT") {
			selects = append(selects, c)
		}
	}
	if len(selects) == 0 || slices.ContainsFunc(selects, func(c string) bool { return strings.Contains(c, "QRESYNC") }) {
		t.Errorf("selects = %v", selects)
	}
}

// ResyncSyncTests.theQResyncSelectAsksOnlyAboutTheHeldSpan
func TestTheQResyncSelectAsksOnlyAboutTheHeldSpan(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(msg{subject: "too old to hold", date: daysAgo(200)}.bytes(), "INBOX")
	h.imap.Deliver(mail("a"), "INBOX")
	h.imap.Deliver(mail("b"), "INBOX")
	s := h.synced()
	h.imap.ForgetServedCommands()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	i := slices.IndexFunc(h.imap.ServedCommands(), func(c string) bool { return strings.Contains(c, "QRESYNC") })
	if i < 0 || !strings.HasSuffix(h.imap.ServedCommands()[i], " 2:3))") {
		t.Errorf("served %v", h.imap.ServedCommands())
	}
}

// ResyncSyncTests.theCondstoreFetchAsksOnlyAboutTheHeldSpan
func TestTheCondstoreFetchAsksOnlyAboutTheHeldSpan(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.offer(offerCondstoreOnly)
	h.imap.Deliver(msg{subject: "too old to hold", date: daysAgo(200)}.bytes(), "INBOX")
	h.imap.Deliver(mail("a"), "INBOX")
	h.imap.Deliver(mail("b"), "INBOX")
	s := h.synced()
	side := h.side("INBOX")
	must(t, side.SetFlags(ctx(), []string{`\Seen`}, []uint32{3}, true))
	side.Logout(ctx())
	h.imap.ForgetServedCommands()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	served := h.imap.ServedCommands()
	i := slices.IndexFunc(served, func(c string) bool { return strings.Contains(c, "CHANGEDSINCE") })
	if i < 0 || !strings.Contains(served[i], "UID FETCH 2:3 ") {
		t.Errorf("served %v", served)
	}
	rows := h.rows(model.FolderInbox)
	if !rows[len(rows)-1].IsRead {
		t.Error("not read")
	}
}

// ResyncSyncTests.manyRemovedElsewhereLeaveAnOrdinaryFolder
func TestManyRemovedElsewhereLeaveAnOrdinaryFolder(t *testing.T) {
	t.Parallel()
	for _, o := range allOffers {
		t.Run(string(o), func(t *testing.T) {
			h := newHarness(t)
			h.offer(o)
			h.imap.AddFolder("Support", "")
			var uids []uint32
			for day := range 30 {
				uids = append(uids, h.imap.Deliver(msg{subject: fmt.Sprintf("case %d", day), date: daysAgo(float64(day*10 + 1))}.bytes(), "Support"))
			}
			s := h.syncer()
			must(t, s.SyncFolders(ctx()))
			support := h.folderAt("Support").ID
			must(t, s.SyncFolder(ctx(), support))
			for {
				more, err := s.Older(ctx(), support, 50)
				must(t, err)
				if !more {
					break
				}
			}
			if n := len(h.rowsIn(support)); n != 30 {
				t.Fatalf("held %d", n)
			}
			var gone, kept []uint32
			for i, uid := range uids {
				if i%2 == 0 {
					gone = append(gone, uid)
				} else {
					kept = append(kept, uid)
				}
			}
			side := h.side("Support")
			_, err := side.Move(ctx(), gone[:8], "Trash")
			must(t, err)
			must(t, side.SetFlags(ctx(), []string{`\Deleted`}, gone[8:], true))
			must(t, side.Expunge(ctx(), gone[8:]))
			side.Logout(ctx())
			must(t, s.SyncFolder(ctx(), support))
			index, err := h.store.FolderIndexRange(ctx(), support, 1, math.MaxUint32, math.MaxInt)
			must(t, err)
			if got := uidsOf(index); !slices.Equal(got, kept) {
				t.Errorf("held %v, want %v", got, kept)
			}
		})
	}
}

// ResyncSyncTests.changesSaidBeforeClosedReachTheFolder: against a server that says what changed
// before [CLOSED] (Stalwart v0.16), with UNSELECT offered or not.
func TestChangesSaidBeforeClosedReachTheFolder(t *testing.T) {
	t.Parallel()
	for _, unselect := range []bool{true, false} {
		t.Run(fmt.Sprint(unselect), func(t *testing.T) {
			h := newHarness(t)
			h.imap.AnswerResyncBeforeClosed()
			if !unselect {
				h.imap.WithholdUnselect()
			}
			h.imap.AddFolder("Support", "")
			var uids []uint32
			for i := range 4 {
				uids = append(uids, h.imap.Deliver(mail(fmt.Sprintf("case %d", i)), "Support"))
			}
			s := h.syncer()
			must(t, s.SyncFolders(ctx()))
			support := h.folderAt("Support").ID
			must(t, s.SyncFolder(ctx(), support))
			side := h.side("Support")
			_, err := side.Move(ctx(), uids[:1], "Trash")
			must(t, err)
			must(t, side.SetFlags(ctx(), []string{`\Seen`}, uids[1:2], true))
			side.Logout(ctx())
			must(t, s.SyncFolder(ctx(), support))
			held, err := h.store.FolderIndexRange(ctx(), support, 1, math.MaxUint32, math.MaxInt)
			must(t, err)
			if got := uidsOf(held); !slices.Equal(got, uids[1:]) {
				t.Errorf("held %v", got)
			}
			if r, err := h.store.Message(ctx(), held[uids[1]]); err != nil || !r.IsRead {
				t.Error("not read")
			}
		})
	}
}
