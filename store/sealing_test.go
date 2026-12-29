// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// stored is what the row holds as it is on disk, its body, header and sealed body where they are
// kept (message_body, else the row).
type stored struct {
	subject, preview                   string
	body, sealedSubject, sealedPreview []byte
	sealedBody                         []byte
	bodyNull                           bool
	words                              int
}

func (f *fixture) stored(id model.MessageID) stored {
	f.t.Helper()
	var (
		s    stored
		body []byte
	)
	err := f.s.db.QueryRowContext(ctx, `SELECT m.subject, m.preview, COALESCE(b.body, m.body), m.sealed_subject,
		m.sealed_preview, COALESCE(b.sealed_body, m.sealed_body), (SELECT COUNT(*) FROM sealed_word WHERE message = m.id),
		COALESCE(b.body, m.body) IS NULL FROM message m LEFT JOIN message_body b ON b.id = m.id WHERE m.id = ?`, int64(id)).
		Scan(&s.subject, &s.preview, &body, &s.sealedSubject, &s.sealedPreview, &s.sealedBody, &s.words, &s.bodyNull)
	f.must(err)
	s.body = body
	return s
}

// indexHolds is whether the search index (its entries or its vocabulary) holds word.
func (f *fixture) indexHolds(word string) bool {
	f.t.Helper()
	var n int
	f.must(f.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_vocab WHERE term = ?`, word).Scan(&n))
	if n > 0 {
		return true
	}
	f.must(f.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_fts WHERE subject LIKE ?1 OR preview LIKE ?1
		OR body LIKE ?1`, "%"+word+"%").Scan(&n))
	return n > 0
}

func (f *fixture) setBody(id model.MessageID, raw []byte, facts BodyFacts) {
	f.t.Helper()
	f.must(f.s.SetBody(ctx, id, raw, facts))
}

// encrypting asks a draft to be encrypted.
func encrypting() *model.ProtectionRequirement {
	return &model.ProtectionRequirement{Protection: "test", Recipients: []string{"b@example.org"}, Kind: model.ProtectEncrypt}
}

// scanSealedValuesSeeds are FuzzScanSealedValues's seeds, run as unit cases by
// TestScanSealedValuesSeeds.
func scanSealedValuesSeeds(_ testing.TB, add func(subject []byte, preview []byte)) {
	add([]byte("SEALED:"), []byte{})
	add([]byte{}, []byte("SEALED:\x00\x00\x00\x00\x00\x00\x00\x01\x07abc"))
}

func checkScanSealedValues(t *testing.T, subject []byte, preview []byte) {
	s, _ := sealedFixture(t, true)
	id := s.upsert(s.inbox.ID, msg{uid: 1})[0]
	s.setBody(id, []byte("x"), opened())
	if _, err := s.s.db.ExecContext(ctx, `UPDATE message SET sealed_subject = ?, sealed_preview = ? WHERE id = ?`,
		subject, preview, int64(id)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.s.Message(ctx, id); err != nil {
		t.Fatal(err)
	}
}

// sealedFixture is a store with a sealer set, fingerprints made when indexes.
func sealedFixture(t *testing.T, indexes bool) (*fixture, *fakeSealer) {
	t.Helper()
	f := newFixture(t)
	x := &fakeSealer{key: 7, indexes: indexes}
	f.s.SetSealer(x)
	return f, x
}

// opened are the facts of a protected message decrypted on reading it.
func opened() BodyFacts {
	return BodyFacts{Read: true, Protected: true, Decrypted: true, Subject: "Inner budget",
		Preview: "Secret preview of the budget", IndexText: "the zebrafinch budget for spring"}
}
