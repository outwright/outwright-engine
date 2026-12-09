// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"testing"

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

// An opened protected message held plain from before is stored encrypted by the sealing job, and
// is still read and found.
func TestSealingStoresWhatIsHeldPlain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	ps := protections(newFake(t))
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(ps, id, encryptedMime("..."))
	h.store.SetSealer(testSealer{key: 1, loaded: true})
	RunSealing(ctx(), h.store, ps)
	if got, _ := h.store.SealHeld(ctx(), 10); got != 0 {
		t.Fatalf("%d left plain", got)
	}
	if row, _ := h.message(id); row.Subject != "Budget" {
		t.Fatalf("subject %q", row.Subject)
	}
	if got := h.found("quarterly"); len(got) != 1 {
		t.Fatalf("found %v", got)
	}
}

// A value stored under another key is repaired from the raw message held: decrypted again and
// stored under this key.
func TestRepairDecryptsAgainFromTheRawMessage(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	ps := protections(newFake(t))
	h.store.SetSealer(testSealer{key: 1, loaded: true})
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(ps, id, encryptedMime("..."))
	h.store.SetSealer(testSealer{key: 2, loaded: true})
	RunSealing(ctx(), h.store, ps)
	if row, _ := h.message(id); row.Subject != "Budget" || !row.IsDecrypted {
		t.Fatalf("subject %q decrypted %v", row.Subject, row.IsDecrypted)
	}
}

// A locked secret store (no key loaded) repairs nothing: what is stored stays as it is.
func TestALockedKeychainRepairsNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	ps := protections(newFake(t))
	h.store.SetSealer(testSealer{key: 1, loaded: true})
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(ps, id, encryptedMime("..."))
	h.store.SetSealer(testSealer{key: 2, loaded: false})
	RunSealing(ctx(), h.store, ps)
	h.store.SetSealer(testSealer{key: 1, loaded: true})
	if row, _ := h.message(id); row.Subject != "Budget" {
		t.Fatalf("dropped: %q", row.Subject)
	}
}

// A draft whose body is the server's encrypted copy (fetched again) is opened and sent.
func TestADraftHeldEncryptedOnTheServerIsOpenedToSend(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	fake := sealed(Submission{Wire: []byte("ONE"), Recipients: []string{"bo@example.org"}})
	fake.inner = draftData(t, "")
	s := h.syncerWith(protections(fake))
	id := h.queued(encryptFor(false))
	must(t, h.store.SetBody(ctx(), id, encryptedMime("..."), store.BodyFacts{}))
	must(t, s.RunActions(ctx()))
	if got := h.smtp.Received(); len(got) != 1 || !bytes.HasPrefix(got[0].Data, []byte("ONE")) {
		t.Fatalf("received %d", len(got))
	}
	if row, _ := h.message(id); row.NotSent != "" {
		t.Fatalf("not sent: %q", row.NotSent)
	}
}

// Starting the engine runs the sealing job: what was held plain is stored encrypted.
func TestStartStoresWhatIsHeldPlain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	ps := protections(newFake(t))
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(ps, id, encryptedMime("..."))
	h.store.SetSealer(testSealer{key: 1, loaded: true})
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Protections = ps })
	must(t, c.Start(ctx()))
	// Read without the key, the subject is there only while it is still held plain.
	keyless, err := store.Open(h.path)
	must(t, err)
	t.Cleanup(func() { _ = keyless.Close() })
	wait.Until(t, "the subject to be sealed", func() bool {
		row, err := keyless.Message(ctx(), id)
		must(t, err)
		return row.Subject == ""
	})
}

// A draft whose server copy no protection here can open is never sent as its ciphertext: the
// owner is told it cannot be read.
func TestADraftThatCannotBeOpenedIsNotSentAsCiphertext(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	s := h.syncerWith(NewProtections())
	id := h.queued(&model.ProtectionRequirement{Protection: "test", Recipients: sendRecipients, Kind: model.ProtectSign})
	must(t, h.store.SetBody(ctx(), id, encryptedMime("..."), store.BodyFacts{}))
	_ = s.RunActions(ctx())
	if got := h.smtp.Received(); len(got) != 0 {
		t.Fatalf("sent %d", len(got))
	}
	if row, _ := h.message(id); row.NotSent != model.DraftUnreadable {
		t.Fatalf("not sent: %q", row.NotSent)
	}
}

// A send of a draft kept encrypted waits while this device's key is away (a locked keychain): it
// stays queued and nothing goes.
func TestASendWaitsWhileTheKeyIsAway(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	fake := sealed(Submission{Wire: []byte("ONE"), Recipients: []string{"bo@example.org"}})
	s := h.syncerWith(protections(fake))
	h.store.SetSealer(testSealer{key: 1, loaded: true})
	id := h.queued(encryptFor(false))
	must(t, h.store.SetBody(ctx(), id, draftData(t, ""), store.BodyFacts{Read: true}))
	h.store.SetSealer(testSealer{key: 2, loaded: false})
	_ = s.RunActions(ctx())
	if got := h.smtp.Received(); len(got) != 0 {
		t.Fatalf("sent %d", len(got))
	}
	if row, _ := h.message(id); row.NotSent != "" || len(h.pending()) != 1 {
		t.Fatalf("not sent %q, queued %d", row.NotSent, len(h.pending()))
	}
}

// When Plus starts, mail opened and kept encrypted before gets its fingerprints and is found.
func TestFingerprintsAreMadeWhenPlusStarts(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.synced()
	ps := protections(newFake(t))
	h.store.SetSealer(testSealer{key: 1, loaded: true, noIndex: true})
	id := h.upsertInbox(h.inboxRow(1, "...", "t1", false))
	h.keepBody(ps, id, encryptedMime("..."))
	if got := h.found("quarterly"); len(got) != 0 {
		t.Fatalf("found before Plus: %v", got)
	}
	h.store.SetSealer(testSealer{key: 1, loaded: true})
	RunSealing(ctx(), h.store, ps)
	if got := h.found("quarterly"); len(got) != 1 {
		t.Fatalf("found %v", got)
	}
}
