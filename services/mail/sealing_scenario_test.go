// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/fakes/logs"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// testSealer stands for the full build's sealer: values bound to their row and its key, opened by
// the same key only; loaded says whether its key loaded.
type testSealer struct {
	key     byte
	loaded  bool
	noIndex bool
}

func (x testSealer) Seal(row int64, plain []byte) ([]byte, error) {
	out := binary.BigEndian.AppendUint64([]byte{x.key}, uint64(row))
	for _, b := range plain {
		out = append(out, ^b)
	}
	return out, nil
}

func (x testSealer) Open(row int64, sealed []byte) ([]byte, bool) {
	if len(sealed) < 9 || sealed[0] != x.key || binary.BigEndian.Uint64(sealed[1:9]) != uint64(row) {
		return nil, false
	}
	out := make([]byte, 0, len(sealed)-9)
	for _, b := range sealed[9:] {
		out = append(out, ^b)
	}
	return out, true
}

func (x testSealer) Words(field store.WordField, text string) [][]byte {
	var out [][]byte
	for _, w := range store.SearchWords(text) {
		h := sha256.Sum256(append([]byte{byte(field), x.key}, w...))
		out = append(out, h[:])
	}
	return out
}

func (x testSealer) Indexes() bool   { return !x.noIndex }
func (x testSealer) KeyLoaded() bool { return x.loaded }

// failingSealer is a sealer that cannot encrypt: every Seal fails.
type failingSealer struct{ testSealer }

func (failingSealer) Seal(int64, []byte) ([]byte, error) { return nil, errors.New("no key") }

// encryptedMime is a message whose top level is multipart/encrypted (RFC 1847).
func encryptedMime(subject string) []byte {
	return []byte("From: bo@example.org\r\nSubject: " + subject + "\r\n" +
		"Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=\"b\"\r\n\r\n" +
		"--b\r\nContent-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n" +
		"--b\r\nContent-Type: application/octet-stream; name=\"encrypted.asc\"\r\n" +
		"Content-Disposition: attachment; filename=\"encrypted.asc\"\r\n\r\n-----BEGIN-----\r\n--b--\r\n")
}

// heldProtected is an encrypted message in the Inbox, opened through ps and kept as a fetched body is.
func (h *harness) heldProtected(ps *Protections, uid uint32) model.MessageID {
	h.t.Helper()
	ids, err := h.store.UpsertMessages(ctx(), h.folder(model.FolderInbox).ID, []model.MessageRow{{UID: uid, Thread: model.ThreadID("t" + string(rune('0'+uid))),
		From: model.Address{Email: "bo@example.org"}, Subject: "...", Preview: "preview", Date: fixedNow, InboxClass: model.InboxFocused}})
	must(h.t, err)
	h.keepBody(ps, ids[0], encryptedMime("..."))
	return ids[0]
}

// found is what a search of the words finds, in every account.
func (h *harness) found(text string) []model.MessageID {
	h.t.Helper()
	rows, err := h.store.Search(ctx(), "", text, storeFilter(), 10)
	must(h.t, err)
	var out []model.MessageID
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// TestDecryptedMailIsStoredEncrypted is the rule that decrypted mail is never stored decrypted: what
// is held plain is stored encrypted by the sealing job and still read and found, what another key
// sealed is decrypted again from the raw message held, a locked keychain repairs nothing, the
// fingerprints come when Plus starts, the job runs at start and says when it fails, and a send of
// a draft kept encrypted opens it, waits while the key is away, and is never its ciphertext.
func TestDecryptedMailIsStoredEncrypted(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	opens := newFake(t)
	ps := protections(opens)
	roadmap := newFake(t)
	roadmap.inner = innerMessage(t, "Roadmap", "Zeppelin schedule", nil)

	if !t.Run("an opened message held plain from before is stored encrypted, and is still read and found", func(t *testing.T) {
		id := h.heldProtected(ps, 1)
		h.store.SetSealer(testSealer{key: 1, loaded: true})
		must(t, RunSealing(ctx(), h.store, ps))
		if got, _ := h.store.SealHeld(ctx(), 10); got != 0 {
			t.Fatalf("%d left plain", got)
		}
		if row, _ := h.message(id); row.Subject != "Budget" {
			t.Fatalf("subject %q", row.Subject)
		}
		if got := h.found("quarterly"); len(got) != 1 {
			t.Fatalf("found %v", got)
		}
	}) {
		return
	}

	if !t.Run("a value another key sealed is decrypted again from the raw message held and stored under this key", func(t *testing.T) {
		h.store.SetSealer(testSealer{key: 1, loaded: true})
		id := h.heldProtected(ps, 2)
		h.store.SetSealer(testSealer{key: 2, loaded: true})
		must(t, RunSealing(ctx(), h.store, ps))
		if row, _ := h.message(id); row.Subject != "Budget" || !row.IsDecrypted {
			t.Fatalf("subject %q decrypted %v", row.Subject, row.IsDecrypted)
		}
	}) {
		return
	}

	if !t.Run("a locked keychain, no key loaded, repairs nothing", func(t *testing.T) {
		h.store.SetSealer(testSealer{key: 2, loaded: true})
		id := h.heldProtected(ps, 3)
		h.store.SetSealer(testSealer{key: 3, loaded: false})
		must(t, RunSealing(ctx(), h.store, ps))
		h.store.SetSealer(testSealer{key: 2, loaded: true})
		if row, _ := h.message(id); row.Subject != "Budget" {
			t.Fatalf("dropped: %q", row.Subject)
		}
	}) {
		return
	}

	if !t.Run("mail kept encrypted before Plus got its fingerprints when Plus starts, and is found", func(t *testing.T) {
		h.store.SetSealer(testSealer{key: 2, loaded: true, noIndex: true})
		plan := protections(roadmap)
		h.heldProtected(plan, 4)
		if got := h.found("zeppelin"); len(got) != 0 {
			t.Fatalf("found before Plus: %v", got)
		}
		h.store.SetSealer(testSealer{key: 2, loaded: true})
		must(t, RunSealing(ctx(), h.store, plan))
		if got := h.found("zeppelin"); len(got) != 1 {
			t.Fatalf("found %v", got)
		}
	}) {
		return
	}

	if !t.Run("starting the engine runs the sealing job, and a sealing that fails says so, once", func(t *testing.T) {
		h.store.SetSealer(nil)
		id := h.heldProtected(ps, 5)
		h.store.SetSealer(testSealer{key: 2, loaded: true})
		c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Protections = ps })
		h.start(c)
		// Read without the key, the subject is there only while it is still held plain.
		keyless, err := store.Open(h.path)
		must(t, err)
		t.Cleanup(func() { _ = keyless.Close() })
		wait.Until(t, "the subject to be sealed", func() bool {
			row, err := keyless.Message(ctx(), id)
			must(t, err)
			return row.Subject == ""
		})
		// The sends below are the test's own, never the started engine's.
		c.Stop()
		wait.Returns(t, "the coordinator's goroutines to end", c.Wait)
		h.store.SetSealer(nil)
		h.heldProtected(ps, 6)
		h.store.SetSealer(failingSealer{testSealer{key: 2, loaded: true}})
		if err := RunSealing(ctx(), h.store, ps); err == nil {
			t.Error("a sealing that could not store encrypted answered no error")
		}
		failures := logs.New()
		fc, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Log = failures.Logger(); cfg.Protections = ps })
		fc.seal(ctx())
		if n := failures.Count(); n != 1 {
			t.Errorf("%d failures logged for one failed sealing", n)
		}
	}) {
		return
	}

	t.Run("a draft the server kept encrypted is opened to send, never sent as its ciphertext, and a send waits while the key is away", func(t *testing.T) {
		h.store.SetSealer(testSealer{key: 1, loaded: true})
		sent := len(h.smtp.Received())
		fake := sealed(Submission{Wire: []byte("ONE"), Recipients: []string{"bo@example.org"}})
		fake.inner = draftData(t, "")
		s := h.syncerWith(protections(fake))
		id := h.queued(encryptFor(false))
		must(t, h.store.SetBody(ctx(), id, encryptedMime("..."), store.BodyFacts{}))
		must(t, s.RunActions(ctx()))
		if got := h.smtp.Received(); len(got) != sent+1 || !bytes.HasPrefix(got[len(got)-1].Data, []byte("ONE")) {
			t.Fatalf("received %d, was %d", len(got), sent)
		}
		if row, _ := h.message(id); row.NotSent != "" {
			t.Fatalf("not sent: %q", row.NotSent)
		}
		// No protection here opens the draft's server copy: it is not sent, and the owner is told.
		sent = len(h.smtp.Received())
		bare := h.syncerWith(NewProtections())
		unreadable := h.queued(&model.ProtectionRequirement{Protection: "test", Recipients: sendRecipients, Kind: model.ProtectSign})
		must(t, h.store.SetBody(ctx(), unreadable, encryptedMime("..."), store.BodyFacts{}))
		_ = bare.RunActions(ctx())
		if len(h.smtp.Received()) != sent {
			t.Fatalf("sent %d as ciphertext", len(h.smtp.Received())-sent)
		}
		if row, _ := h.message(unreadable); row.NotSent != model.DraftUnreadable {
			t.Fatalf("not sent: %q", row.NotSent)
		}
		// While the key is away the send waits, queued, and goes once the key is back.
		again := sealed(Submission{Wire: []byte("TWO"), Recipients: []string{"bo@example.org"}})
		waiting := h.syncerWith(protections(again))
		held := h.queued(encryptFor(false))
		must(t, h.store.SetBody(ctx(), held, draftData(t, ""), store.BodyFacts{Read: true}))
		h.store.SetSealer(testSealer{key: 2, loaded: false})
		sent = len(h.smtp.Received())
		_ = waiting.RunActions(ctx())
		if len(h.smtp.Received()) != sent {
			t.Fatalf("sent %d while the key was away", len(h.smtp.Received())-sent)
		}
		if row, _ := h.message(held); row.NotSent != "" || len(h.pending()) < 1 {
			t.Fatalf("not sent %q, queued %d", row.NotSent, len(h.pending()))
		}
	})
}
