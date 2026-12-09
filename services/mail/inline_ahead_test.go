// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"encoding/base64"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/store"
)

// inlinePGP is a plain text message whose text is inline OpenPGP (RFC 9580 §6.2): nothing in its
// Content-Type says it is encrypted.
func inlinePGP(subject string) []byte {
	return []byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: " + subject + "\r\nDate: " +
		daysAgo(1).Format(time.RFC1123Z) + "\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" +
		"-----BEGIN PGP MESSAGE-----\r\n\r\nhQEMA0xxxxxxxxxxAQf/example\r\n=abcd\r\n-----END PGP MESSAGE-----\r\n")
}

// Inline OpenPGP mail is never decrypted for a message not opened: neither one kept whole as it
// came with its sync nor one fetched ahead is handed to a protection to open, and both are held
// closed.
func TestInlinePGPIsNotDecryptedAtSyncOrFetchingAhead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(inlinePGP("Small"), "INBOX")
	h.imap.Deliver(beyondSample(inlinePGP("Padded")), "INBOX")
	p := newFake(t)
	p.handlesAny = true
	s := h.syncerWith(protections(p))
	t.Cleanup(s.Retire)
	inbox := h.folder(model.FolderInbox).ID
	must(t, s.SyncFolder(ctx(), inbox))
	var ids []model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		if !r.HasBody {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) != 1 {
		t.Fatalf("%d messages left to fetch ahead, want the padded one", len(ids))
	}
	if _, err := s.FetchAhead(ctx(), inbox, ids, aheadAsk{Limit: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if told := p.toldAccounts(); len(told) != 0 {
		t.Errorf("a protection was asked to open inline PGP mail not opened: %v", told)
	}
	for _, r := range h.rows(model.FolderInbox) {
		if !r.HasBody || r.IsDecrypted || !r.IsProtected {
			t.Errorf("%q held %+v, want its body closed", r.Subject, r)
		}
	}
}

// exchangePGP is PGP/MIME as Exchange and Outlook.com rewrite it: a multipart/mixed of an empty
// text, the version part and the armored message as a file, base64 as they send it.
func exchangePGP(subject string) []byte {
	armor := base64.StdEncoding.EncodeToString([]byte("-----BEGIN PGP MESSAGE-----\r\n\r\nhQEMA0xxxxxxxxxxAQf/example\r\n=abcd\r\n-----END PGP MESSAGE-----\r\n"))
	return []byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: " + subject + "\r\nDate: " +
		daysAgo(1).Format(time.RFC1123Z) + "\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"b\"\r\n\r\n" +
		"--b\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n\r\n" +
		"--b\r\nContent-Type: application/pgp-encrypted\r\nContent-Disposition: attachment\r\n\r\nVersion: 1\r\n" +
		"--b\r\nContent-Type: application/octet-stream; name=\"encrypted.asc\"\r\nContent-Disposition: attachment; filename=\"encrypted.asc\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + armor + "\r\n--b--\r\n")
}

// unnamedEnveloped is S/MIME enveloped mail whose Content-Type names neither its smime-type nor a
// file: only its DER says it is encrypted, as older clients send it.
func unnamedEnveloped(subject string) []byte {
	return []byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: " + subject + "\r\nDate: " +
		daysAgo(1).Format(time.RFC1123Z) + "\r\nMIME-Version: 1.0\r\nContent-Type: application/pkcs7-mime\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\nMIAGCSqGSIb3DQEHA6CAMIACAQA=\r\n")
}

// Mail in every shape a protection would open without the owner (PGP/MIME as Exchange rewrites
// it, S/MIME whose type only its DER tells) is neither decrypted when kept whole at its sync nor
// when fetched ahead: both are held closed, and no protection is asked.
func TestEveryEncryptedShapeIsHeldClosedAtSyncAndFetchingAhead(t *testing.T) {
	t.Parallel()
	for name, shaped := range map[string]func(string) []byte{"exchange": exchangePGP, "unnamed s/mime": unnamedEnveloped} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.imap.Deliver(shaped("Small"), "INBOX")
			h.imap.Deliver(beyondSample(shaped("Padded")), "INBOX")
			p := newFake(t)
			p.handlesAny = true
			s := h.syncerWith(protections(p))
			t.Cleanup(s.Retire)
			inbox := h.folder(model.FolderInbox).ID
			must(t, s.SyncFolder(ctx(), inbox))
			var ids []model.MessageID
			for _, r := range h.rows(model.FolderInbox) {
				if !r.HasBody {
					ids = append(ids, r.ID)
				}
			}
			if len(ids) != 1 {
				t.Fatalf("%d messages left to fetch ahead, want the padded one", len(ids))
			}
			if _, err := s.FetchAhead(ctx(), inbox, ids, aheadAsk{Limit: 1 << 20}); err != nil {
				t.Fatal(err)
			}
			if told := p.toldAccounts(); len(told) != 0 {
				t.Errorf("a protection was asked to open mail not opened: %v", told)
			}
			for _, r := range h.rows(model.FolderInbox) {
				if !r.HasBody || r.IsDecrypted || !r.IsProtected {
					t.Errorf("%q held %+v, want its body closed", r.Subject, r)
				}
			}
		})
	}
}

// Fetching ahead's piece of a folder keeps its total as its bodies come: the ring shows a
// fraction, not a count alone.
func TestFetchingAheadKeepsItsFoldersTotal(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.ahead()
	ids := h.hold(
		heldRow{kind: model.FolderInbox, uid: 1, days: 1},
		heldRow{kind: model.FolderInbox, uid: 2, days: 2},
		heldRow{kind: model.FolderInbox, uid: 3, days: 3},
	)
	board := activity.New(time.Now, nil, nil)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Board = board })
	var seen []activity.Work
	s.answer = func(id model.MessageID) (int, error) {
		if id == ids[2] {
			seen = board.Work(h.account.ID)
		}
		return 0, nil
	}
	c.prefetch(ctx(), s)
	i := slices.IndexFunc(seen, func(w activity.Work) bool { return w.Kind == activity.KindFetchAhead })
	if i < 0 {
		t.Fatalf("fetching ahead not on the board: %+v", seen)
	}
	if w := seen[i]; w.Done != 2 || w.Total != 3 {
		t.Errorf("fetching ahead at %d of %d, want 2 of 3", w.Done, w.Total)
	}
}

// Stopping the coordinator ends the whole message's fetch that follows an open shown from its
// parts, even before the coordinator was started: Stop does not wait for a slow server.
func TestStopEndsTheWholeFetchAfterAnOpen(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(withAttachment("Minutes", "The minutes are attached.", 5<<20, false), "INBOX")
	c, _ := h.coordinator()
	c.RefreshAll(ctx())
	id := h.rows(model.FolderInbox)[0].ID
	h.imap.HoldBodies()
	defer h.imap.ReleaseBodies()
	openedSoon(t, c, id)
	// The bodies are held: a Stop that waited for the whole message's fetch would never return.
	wait.Returns(t, "Stop, which waited for the whole message's fetch", c.Stop)
}

// A body the owner's open kept while its group was on its way is not counted as fetching ahead's:
// neither its bytes nor the message.
func TestABodyTheOwnerHeldMeanwhileIsNotCountedAsFetchedAhead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(2, 100)
	s := h.synced()
	rows := h.rows(model.FolderInbox)
	data := h.imap.Messages("INBOX")
	// The owner's open got there first.
	must(t, h.store.SetBody(ctx(), rows[0].ID, data[0].Data, store.BodyFacts{Read: true}))
	group := []aheadBody{{row: rows[0], raw: data[0].Data}, {row: rows[1], raw: data[1].Data}}
	ks, err := keepAheadGroup(ctx(), h.store, s.protections, h.account, model.FolderInbox, group, func(Change) {})
	must(t, err)
	if len(ks[0].ids) != 0 || ks[0].bytes != 0 {
		t.Errorf("the owner's body counted as fetched ahead: %+v", ks[0])
	}
	if len(ks[1].ids) != 1 || ks[1].bytes != len(data[1].Data) {
		t.Errorf("the body fetched ahead counted as %+v", ks[1])
	}
}

// What a sync's batch brings besides its rows (each message's attachment list, the small messages
// that came whole) is written in one go for the batch: the writes do not grow with its messages.
func TestASyncBatchWritesWhatCameInOneGo(t *testing.T) {
	commitsFor := func(n int) int64 {
		h := newHarness(t, harnessOptions{store: stillClock})
		for i := range n {
			h.imap.Deliver(withAttachment(fmt.Sprintf("Minutes %d", i), "Attached.", 200, false), "INBOX")
		}
		s := h.syncer()
		t.Cleanup(s.Retire)
		must(t, s.SyncFolders(ctx()))
		before := h.store.Commits()
		must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
		for _, r := range h.rows(model.FolderInbox) {
			if !r.HasBody || !r.HasAttachment {
				t.Fatalf("%q not kept whole with its attachment: %+v", r.Subject, r)
			}
		}
		return h.store.Commits() - before
	}
	few, many := commitsFor(2), commitsFor(12)
	if many != few {
		t.Errorf("a batch of 2 took %d writes, of 12 %d: the writes grow with the messages", few, many)
	}
}
