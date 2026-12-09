// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"os"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// fakeSealer stands for the full build's sealer: what it seals reads as no text (each byte turned
// over), bound to its row, and opened only by a sealer of the same key.
type fakeSealer struct {
	key     byte
	indexes bool
	broken  bool // Open fails, as for a value sealed under another device's key
}

var sealedMark = []byte("SEALED:")

func (x *fakeSealer) Seal(row int64, plain []byte) ([]byte, error) {
	out := append([]byte{}, sealedMark...)
	out = binary.BigEndian.AppendUint64(out, uint64(row))
	out = append(out, x.key)
	for _, b := range plain {
		out = append(out, ^b)
	}
	return out, nil
}

func (x *fakeSealer) Open(row int64, sealed []byte) ([]byte, bool) {
	n := len(sealedMark) + 9
	if x.broken || len(sealed) < n || !bytes.HasPrefix(sealed, sealedMark) ||
		binary.BigEndian.Uint64(sealed[len(sealedMark):]) != uint64(row) || sealed[n-1] != x.key {
		return nil, false
	}
	out := make([]byte, 0, len(sealed)-n)
	for _, b := range sealed[n:] {
		out = append(out, ^b)
	}
	return out, true
}

func (x *fakeSealer) Words(field WordField, text string) [][]byte {
	var out [][]byte
	for _, w := range SearchWords(text) {
		h := sha256.Sum256(append([]byte{byte(field), x.key}, w...))
		out = append(out, h[:])
	}
	return out
}

func (x *fakeSealer) Indexes() bool { return x.indexes }

// fileHolds is whether the store's file or its write-ahead log holds text anywhere, deleted pages
// included.
func (f *fixture) fileHolds(text string) bool {
	f.t.Helper()
	if _, err := f.s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		f.t.Fatal(err)
	}
	for _, p := range []string{f.path, f.path + "-wal"} {
		b, err := os.ReadFile(p)
		if err != nil && !os.IsNotExist(err) {
			f.t.Fatal(err)
		}
		if bytes.Contains(bytes.ToLower(b), bytes.ToLower([]byte(text))) {
			return true
		}
	}
	return false
}

// A message removed leaves none of its words in the file: neither in the freed page nor in the
// search index.
func TestARemovedMessageLeavesNoWordInTheFile(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1, subject: "Zebrafinch quarterly"})[0]
	if !f.fileHolds("zebrafinch") {
		t.Fatal("the subject never reached the file")
	}
	f.must(f.s.RemoveMessage(ctx, id))
	if f.fileHolds("zebrafinch") {
		t.Fatal("the removed subject is still in the file")
	}
}

// A message whose body came after its row (fetched ahead, or opened) and was then removed leaves
// none of its words in the file: not its subject, nor the preview the sync made, nor its body's.
func TestAMessageRemovedAfterItsBodyCameLeavesNoWordInTheFile(t *testing.T) {
	f := newFixture(t)
	held := func(uid uint32, subject, preview string) model.MessageID {
		r := msg{uid: uid, subject: subject}.row()
		r.Preview = preview
		ids, err := f.s.UpsertMessages(ctx, f.inbox.ID, []model.MessageRow{r})
		f.must(err)
		return ids[0]
	}
	// One body changes the preview the sync made (a word of it its body does not hold), the other
	// keeps it.
	id, other := held(1, "Zebrafinch quarterly", "Wombat partial quoll"), held(2, "Zebrafinch weekly", "Wombat partial")
	f.setBody(id, []byte("Subject: x\r\n\r\nWombat partial numbat\r\n"), BodyFacts{Read: true,
		IndexText: "Wombat partial numbat", Preview: "Wombat partial numbat", RefreshPreview: true})
	f.setBody(other, []byte("Subject: x\r\n\r\nWombat partial\r\n"), BodyFacts{Read: true,
		IndexText: "Wombat partial", Preview: "Wombat partial", RefreshPreview: true})
	if !f.fileHolds("numbat") {
		t.Fatal("the body's words never reached the file")
	}
	f.must(f.s.RemoveMessage(ctx, id))
	f.must(f.s.RemoveMessage(ctx, other))
	for _, word := range []string{"zebrafinch", "wombat", "numbat", "quoll"} {
		if f.fileHolds(word) {
			t.Fatalf("%q of a removed message is still in the file", word)
		}
	}
}

// Search's words are split and folded as the index splits and folds them, so a word found in plain
// mail is the same word in sealed mail.
func TestSearchWordsSplitAndFoldAsTheIndexDoes(t *testing.T) {
	got := SearchWords("Café e-mail, CAFE! naïve 2026")
	want := []string{"cafe", "e", "mail", "naive", "2026"}
	if len(got) != len(want) {
		t.Fatalf("got %q", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %q", got)
		}
	}
}
