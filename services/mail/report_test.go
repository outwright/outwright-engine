// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"fmt"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// junkHarness is a harness whose server has a Junk folder, synced, and one message delivered to
// from with flags.
func junkHarness(t *testing.T, from string, flags ...string) (*harness, *Syncer, model.MessageID) {
	t.Helper()
	h := newHarness(t)
	h.imap.AddFolder("Junk", `\Junk`)
	h.imap.Deliver(mail("cheap pills"), from, flags...)
	s := h.synced()
	kind := model.FolderInbox
	if from == "Junk" {
		kind = model.FolderJunk
		must(t, s.SyncFolder(ctx(), h.folder(model.FolderJunk).ID))
	}
	return h, s, h.rows(kind)[0].ID
}

// flagsIn is the flags of the one message in path on the server.
func (h *harness) flagsIn(path string) []string {
	h.t.Helper()
	msgs := h.imap.Messages(path)
	if len(msgs) != 1 {
		h.t.Fatalf("%d messages in %s", len(msgs), path)
	}
	return msgs[0].Flags
}

func hasKeywords(flags []string, on []string, off []string) bool {
	for _, k := range on {
		if !slices.Contains(flags, k) {
			return false
		}
	}
	for _, k := range off {
		if slices.Contains(flags, k) {
			return false
		}
	}
	return true
}

// TestAReportSetsItsKeywordsOnTheServer: junk and phishing move to Junk with $Junk (and
// $Phishing), not junk to the Inbox with $NotJunk, each clearing the opposite.
func TestAReportSetsItsKeywordsOnTheServer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		from    string
		flags   []string
		action  func(model.MessageID) model.Action
		to      string
		on, off []string
	}{
		{"junk", "INBOX", []string{"$NotJunk"}, func(id model.MessageID) model.Action { return model.Move(id, model.FolderJunk) },
			"Junk", []string{"$Junk"}, []string{"$NotJunk", "$Phishing"}},
		{"phishing", "INBOX", []string{"$NotJunk"}, func(id model.MessageID) model.Action {
			return model.MoveReported(id, model.FolderJunk, model.ReportPhishing)
		}, "Junk", []string{"$Junk", "$Phishing"}, []string{"$NotJunk"}},
		{"not junk", "Junk", []string{"$Junk", "$Phishing"}, func(id model.MessageID) model.Action {
			return model.Move(id, model.FolderInbox)
		}, "INBOX", []string{"$NotJunk"}, []string{"$Junk", "$Phishing"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, s, id := junkHarness(t, c.from, c.flags...)
			h.enqueue(c.action(id))
			must(t, s.RunActions(ctx()))
			if len(h.pending()) != 0 {
				t.Fatal("still queued")
			}
			if flags := h.flagsIn(c.to); !hasKeywords(flags, c.on, c.off) {
				t.Fatalf("flags %v", flags)
			}
		})
	}
}

// TestAServerThatKeepsNoKeywordsStillGetsTheMove: PERMANENTFLAGS without \* means no STORE, and a
// STORE refused leaves the move to go ahead.
func TestAServerThatKeepsNoKeywordsStillGetsTheMove(t *testing.T) {
	t.Parallel()
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprint(refuse), func(t *testing.T) {
			h, s, id := junkHarness(t, "INBOX")
			if refuse {
				h.imap.RefuseStores()
			} else {
				h.imap.SayPermanentFlags(`\Seen \Flagged \Deleted`)
			}
			s.Disconnect()
			s = h.syncer()
			h.enqueue(model.Move(id, model.FolderJunk))
			must(t, s.RunActions(ctx()))
			if len(h.pending()) != 0 || len(h.imap.Messages("Junk")) != 1 || len(h.imap.Messages("INBOX")) != 0 {
				t.Fatal("not moved")
			}
			if flags := h.flagsIn("Junk"); slices.Contains(flags, "$Junk") {
				t.Fatalf("flags %v", flags)
			}
		})
	}
}

// TestAReportWhereTheMailIsSetsOnlyItsKeywords: phishing on a mail in Junk stays in Junk with
// $Phishing added.
func TestAReportWhereTheMailIsSetsOnlyItsKeywords(t *testing.T) {
	t.Parallel()
	h, s, id := junkHarness(t, "Junk", "$Junk")
	h.enqueue(model.MoveReported(id, model.FolderJunk, model.ReportPhishing))
	must(t, s.RunActions(ctx()))
	if len(h.pending()) != 0 {
		t.Fatal("still queued")
	}
	if flags := h.flagsIn("Junk"); !hasKeywords(flags, []string{"$Junk", "$Phishing"}, nil) {
		t.Fatalf("flags %v", flags)
	}
}

// TestAReportIsReplayedAfterADrop: wherever the connection drops, the retry ends with the mail in
// Junk once and its keywords right.
func TestAReportIsReplayedAfterADrop(t *testing.T) {
	t.Parallel()
	for after := 1; after <= 7; after++ {
		t.Run(fmt.Sprint(after), func(t *testing.T) {
			h, first, id := junkHarness(t, "INBOX", "$NotJunk")
			h.enqueue(model.MoveReported(id, model.FolderJunk, model.ReportPhishing))
			first.Disconnect()
			h.imap.DropNextConnection(after)
			s := h.syncer()
			_ = s.RunActions(ctx())
			must(t, s.RunActions(ctx()))
			if len(h.pending()) != 0 || len(h.imap.Messages("INBOX")) != 0 {
				t.Fatal("not replayed")
			}
			if flags := h.flagsIn("Junk"); !hasKeywords(flags, []string{"$Junk", "$Phishing"}, []string{"$NotJunk"}) {
				t.Fatalf("flags %v", flags)
			}
		})
	}
}

// TestAReportJudgesKeywordsByItsOwnFolder: after a folder change leaves the selected folder by
// selecting the Inbox (no UNSELECT), a report on an Inbox message is judged by the Inbox's
// PERMANENTFLAGS, not by the folder selected before.
func TestAReportJudgesKeywordsByItsOwnFolder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Junk", `\Junk`)
	h.imap.AddFolder("Work", "")
	h.imap.WithholdUnselect()
	h.imap.SayPermanentFlagsIn("Junk", `\Seen \Flagged \Deleted`)
	h.imap.Deliver(mail("in junk"), "Junk")
	h.imap.Deliver(mail("in the inbox"), "INBOX")
	s := h.synced()
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderJunk).ID))
	work := h.folderAt("Work")
	must(t, s.SyncFolder(ctx(), work.ID))
	h.enqueue(model.MoveReported(h.rows(model.FolderJunk)[0].ID, model.FolderJunk, model.ReportPhishing))
	_, err := h.store.RenameFolder(ctx(), work.ID, "Jobs", "Jobs", nil, "")
	must(t, err)
	h.enqueue(model.MoveReported(h.rows(model.FolderInbox)[0].ID, model.FolderInbox, model.ReportNotJunk))
	must(t, s.RunActions(ctx()))
	if len(h.pending()) != 0 {
		t.Fatal("still queued")
	}
	if flags := h.flagsIn("INBOX"); !slices.Contains(flags, "$NotJunk") {
		t.Fatalf("flags %v", flags)
	}
}
