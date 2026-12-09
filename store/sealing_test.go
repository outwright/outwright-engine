// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"bytes"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// sealedFixture is a store with a sealer set, fingerprints made when indexes.
func sealedFixture(t *testing.T, indexes bool) (*fixture, *fakeSealer) {
	t.Helper()
	f := newFixture(t)
	x := &fakeSealer{key: 7, indexes: indexes}
	f.s.SetSealer(x)
	return f, x
}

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

// opened are the facts of a protected message decrypted on reading it.
func opened() BodyFacts {
	return BodyFacts{Read: true, Protected: true, Decrypted: true, Subject: "Inner budget",
		Preview: "Secret preview of the budget", IndexText: "the zebrafinch budget for spring"}
}

// encrypting asks a draft to be encrypted.
func encrypting() *model.ProtectionRequirement {
	return &model.ProtectionRequirement{Protection: "test", Recipients: []string{"b@example.org"}, Kind: model.ProtectEncrypt}
}

// A decrypted message's subject, preview and words are stored encrypted: none of them reaches the
// row's plain columns, the search index or its vocabulary.
func TestADecryptedBodyIsStoredEncrypted(t *testing.T) {
	f, _ := sealedFixture(t, true)
	id := f.upsert(f.inbox.ID, msg{uid: 1, subject: "Encrypted message"})[0]
	f.setBody(id, []byte("-----BEGIN PGP MESSAGE-----"), opened())
	got := f.stored(id)
	if got.subject != "Encrypted message" || got.preview != "" {
		t.Fatalf("plain columns hold %q, %q", got.subject, got.preview)
	}
	if got.sealedSubject == nil || bytes.Contains(got.sealedSubject, []byte("Inner")) || got.sealedPreview == nil {
		t.Fatalf("not stored encrypted: %q", got.sealedSubject)
	}
	for _, w := range []string{"inner", "secret", "zebrafinch", "spring"} {
		if f.indexHolds(w) {
			t.Fatalf("the index holds %q", w)
		}
	}
	if f.fileHolds("zebrafinch") || f.fileHolds("Secret preview") {
		t.Fatal("decrypted text is in the file")
	}
}

// Fingerprints are made only while the sealer makes them (Plus); the rest is stored encrypted
// either way.
func TestFingerprintsOnlyWithIndexes(t *testing.T) {
	for _, indexes := range []bool{false, true} {
		f, _ := sealedFixture(t, indexes)
		id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
		f.setBody(id, []byte("x"), opened())
		got := f.stored(id)
		if got.sealedSubject == nil || (got.words > 0) != indexes {
			t.Fatalf("indexes %v: %d fingerprints, sealed %v", indexes, got.words, got.sealedSubject != nil)
		}
	}
}

// A draft to be encrypted is never held plain: not its body, subject, preview or words.
func TestAnEncryptedDraftIsNeverPlain(t *testing.T) {
	f, _ := sealedFixture(t, true)
	raw := []byte("Subject: Zebrafinch plans\r\n\r\nThe quokka meeting is moved.\r\n")
	id, err := f.keep(Draft{Row: model.MessageRow{Thread: "d1", Subject: "Zebrafinch plans", Preview: "The quokka meeting",
		InboxClass: model.InboxFocused}, Body: raw, Facts: BodyFacts{Read: true, IndexText: "The quokka meeting is moved.",
		Preview: "The quokka meeting", RefreshPreview: true}, Protection: encrypting(), Then: model.ActionSaveDraft})
	f.must(err)
	got := f.stored(id)
	if got.bodyNull || len(got.body) != 0 || got.sealedBody == nil || got.subject != "" || got.preview != "" {
		t.Fatalf("held plain: %+v", got)
	}
	for _, w := range []string{"zebrafinch", "quokka"} {
		if f.indexHolds(w) || f.fileHolds(w) {
			t.Fatalf("%q is held plain", w)
		}
	}
	if got.words == 0 {
		t.Fatal("no fingerprints")
	}
}

// A draft switched to encrypted and back is stored as asked each time: no plain text while
// encrypted, no old encrypted value left once plain.
func TestADraftSwitchedToEncryptedAndBackKeepsNoStaleValue(t *testing.T) {
	f, _ := sealedFixture(t, true)
	row := model.MessageRow{Thread: "d1", Subject: "Quokka", InboxClass: model.InboxFocused}
	draft := func(id model.MessageID, p *model.ProtectionRequirement, text string) model.MessageID {
		t.Helper()
		r := row
		r.ID, r.Preview = id, text
		got, err := f.keep(Draft{Row: r, Body: []byte("Subject: Quokka\r\n\r\n" + text), Facts: BodyFacts{Read: true,
			IndexText: text, Preview: text, RefreshPreview: true}, Protection: p, Then: model.ActionSaveDraft})
		f.must(err)
		return got
	}
	id := draft(0, nil, "plain wombat")
	id = draft(id, encrypting(), "sealed numbat")
	if f.fileHolds("wombat") || f.fileHolds("numbat") || f.indexHolds("numbat") {
		t.Fatal("plain text held while encrypted")
	}
	id = draft(id, nil, "plain bilby")
	got := f.stored(id)
	if got.sealedBody != nil || got.sealedSubject != nil || got.sealedPreview != nil || got.words != 0 {
		t.Fatalf("an encrypted value stayed: %+v", got)
	}
	if !bytes.Contains(got.body, []byte("bilby")) || got.preview != "plain bilby" {
		t.Fatalf("not stored plain: %+v", got)
	}
}

// A sent copy files the encrypted copy as its body, never the draft held encrypted, and keeps its
// subject and preview encrypted.
func TestSettleSendFilesTheEncryptedCopy(t *testing.T) {
	f, _ := sealedFixture(t, true)
	raw := []byte("Subject: Quokka\r\n\r\nThe draft text\r\n")
	id, err := f.keep(Draft{Row: model.MessageRow{Thread: "d1", Subject: "Quokka", Preview: "The draft text",
		InboxClass: model.InboxFocused}, Body: raw, Facts: BodyFacts{Read: true, IndexText: "The draft text"},
		Protection: encrypting(), Then: model.ActionSend})
	f.must(err)
	action := f.pending()[0].ID
	ciphertext := []byte("Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"\r\n\r\nX")
	_, err = f.s.SettleSend(ctx, action, id, ciphertext, time.Unix(1_700_000_000, 0), true)
	f.must(err)
	body, err := f.s.Body(ctx, id)
	f.must(err)
	if !bytes.Equal(body, ciphertext) {
		t.Fatalf("Sent holds %q", body)
	}
	got := f.stored(id)
	if got.sealedBody != nil || got.sealedSubject == nil || got.subject != "" || got.preview != "" {
		t.Fatalf("held %+v", got)
	}
}

// The header sync of an opened protected message, the server's outer subject again, never puts the
// decrypted values back in plain text nor drops them.
func TestHeaderSyncNeverUnsealsARow(t *testing.T) {
	f, _ := sealedFixture(t, true)
	id := f.upsert(f.inbox.ID, msg{uid: 1, subject: "Encrypted message"})[0]
	f.setBody(id, []byte("x"), opened())
	before := f.stored(id)
	f.upsert(f.inbox.ID, msg{uid: 1, subject: "Encrypted message", read: true})
	after := f.stored(id)
	if !bytes.Equal(before.sealedSubject, after.sealedSubject) || after.preview != "" || after.words != before.words {
		t.Fatalf("before %+v after %+v", before, after)
	}
	if f.indexHolds("inner") {
		t.Fatal("the index holds the decrypted subject")
	}
}

// The send path writes a draft held encrypted again (a new Message-ID, its body read as a plain
// message): it stays encrypted.
func TestTheSendPathsRewriteStaysSealed(t *testing.T) {
	f, _ := sealedFixture(t, true)
	raw := []byte("Subject: Quokka\r\n\r\nThe numbat text\r\n")
	id, err := f.keep(Draft{Row: model.MessageRow{Thread: "d1", Subject: "Quokka", InboxClass: model.InboxFocused},
		Body: raw, Facts: BodyFacts{Read: true, IndexText: "The numbat text"}, Protection: encrypting(),
		Then: model.ActionSaveDraft})
	f.must(err)
	row := model.MessageRow{ID: id, Thread: "d1", Subject: "Quokka", Preview: "The numbat text",
		InboxClass: model.InboxFocused, MessageIDHeader: "new@example.org"}
	_, err = f.s.UpsertMessages(ctx, f.archive.ID, []model.MessageRow{row})
	f.must(err)
	f.setBody(id, append(raw, "more"...), BodyFacts{Read: true, IndexText: "The numbat text more",
		Preview: "The numbat text more", RefreshPreview: true})
	got := f.stored(id)
	if got.sealedBody == nil || len(got.body) != 0 || got.subject != "" || got.preview != "" {
		t.Fatalf("held plain: %+v", got)
	}
	if f.fileHolds("numbat") || f.indexHolds("quokka") {
		t.Fatal("plain text held")
	}
}

// A protected row moved and written back with its opened values (a Graph move) stays encrypted.
func TestAnOpenedRowWrittenBackStaysSealed(t *testing.T) {
	f, _ := sealedFixture(t, true)
	r := msg{uid: 3}.row()
	r.Subject, r.Preview, r.IsProtected, r.IsDecrypted = "Inner wombat", "Secret wombat", true, true
	id, err := f.s.UpsertMessages(ctx, f.archive.ID, []model.MessageRow{r})
	f.must(err)
	got := f.stored(id[0])
	if got.sealedSubject == nil || got.subject != "" || got.preview != "" || f.fileHolds("wombat") {
		t.Fatalf("held plain: %+v", got)
	}
}

// Without a sealer (the open build) the store holds what it is given, as it always did.
func TestWithoutASealerWritesAsToday(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	f.setBody(id, []byte("x"), opened())
	got := f.stored(id)
	if got.subject != "Inner budget" || got.sealedSubject != nil || !f.indexHolds("zebrafinch") {
		t.Fatalf("held %+v", got)
	}
}

// A message kept encrypted reads as it always did: the list, the conversation, the message and a
// search show its decrypted subject and preview.
func TestAnEncryptedRowReadsAsToday(t *testing.T) {
	f, _ := sealedFixture(t, true)
	id := f.upsert(f.inbox.ID, msg{uid: 1, thread: "t1", subject: "Encrypted message", from: "bo@example.org"})[0]
	f.setBody(id, []byte("x"), opened())
	check := func(where string, m model.MessageRow) {
		t.Helper()
		if m.Subject != "Inner budget" || m.Preview != "Secret preview of the budget" || !m.IsDecrypted {
			t.Fatalf("%s: %q %q", where, m.Subject, m.Preview)
		}
	}
	m, ok := f.message(id)
	if !ok {
		t.Fatal("gone")
	}
	check("message", m)
	list := f.list(ListQuery{Folder: f.inbox.ID})
	if len(list) != 1 {
		t.Fatalf("list %d", len(list))
	}
	check("list", list[0])
	thread, err := f.s.Thread(ctx, f.account.ID, "t1", f.inbox.ID)
	f.must(err)
	check("thread", thread[0])
	found, err := f.s.Search(ctx, "", "bo", SearchFilter{}, 10)
	f.must(err)
	if len(found) != 1 {
		t.Fatalf("search %d", len(found))
	}
	check("search", found[0])
}

// A draft kept encrypted reads back as the message written, for the send path and the editor.
func TestAnEncryptedDraftBodyReadsBack(t *testing.T) {
	f, _ := sealedFixture(t, true)
	raw := []byte("Subject: Quokka\r\n\r\nThe text\r\n")
	id, err := f.keep(Draft{Row: model.MessageRow{Thread: "d1", Subject: "Quokka", InboxClass: model.InboxFocused},
		Body: raw, Facts: BodyFacts{Read: true, IndexText: "The text"}, Protection: encrypting(), Then: model.ActionSaveDraft})
	f.must(err)
	body, err := f.s.Body(ctx, id)
	f.must(err)
	m, _ := f.message(id)
	if !bytes.Equal(body, raw) || m.Subject != "Quokka" || !m.HasBody {
		t.Fatalf("read %q %q %v", body, m.Subject, m.HasBody)
	}
}

// A value that cannot be opened (another device's key) is missing, never shown: the row shows its
// outer subject and no preview, a draft has no body.
func TestAValueThatCannotBeOpenedIsMissing(t *testing.T) {
	f, x := sealedFixture(t, true)
	id := f.upsert(f.inbox.ID, msg{uid: 1, subject: "Encrypted message"})[0]
	f.setBody(id, []byte("x"), opened())
	draft, err := f.keep(Draft{Row: model.MessageRow{Thread: "d1", Subject: "Quokka", InboxClass: model.InboxFocused},
		Body: []byte("Subject: Quokka\r\n\r\nT"), Protection: encrypting(), Then: model.ActionSaveDraft})
	f.must(err)
	x.broken = true
	m, _ := f.message(id)
	if m.Subject != "Encrypted message" || m.Preview != "" || bytes.Contains([]byte(m.Subject), sealedMark) {
		t.Fatalf("shown %q %q", m.Subject, m.Preview)
	}
	if body, err := f.s.Body(ctx, draft); body != nil || !errors.Is(err, ErrSealedLost) {
		t.Fatalf("draft body %q %v", body, err)
	}
}

// openedMessage is a protected message of the inbox, opened, its words fingerprinted when indexes.
func (f *fixture) openedMessage(uid uint32, from string) model.MessageID {
	f.t.Helper()
	id := f.upsert(f.inbox.ID, msg{uid: uid, subject: "Encrypted message", from: from})[0]
	f.setBody(id, []byte("x"), opened())
	return id
}

func (f *fixture) found(q MailSearch) []model.MessageID {
	f.t.Helper()
	return ids(f.find(q, Cursor{}, 10))
}

// Search finds an encrypted message by a whole word of its text, not by the start of one; the
// search language does the same.
func TestSearchFindsAnEncryptedMessageByAWholeWord(t *testing.T) {
	f, _ := sealedFixture(t, true)
	id := f.openedMessage(1, "bo@example.org")
	if got := ids(f.search("zebrafinch")); len(got) != 1 || got[0] != id {
		t.Fatalf("whole word: %v", got)
	}
	if got := f.search("zebraf"); len(got) != 0 {
		t.Fatalf("start of a word: %v", got)
	}
	if got := f.found(MailSearch{Text: "Spring budget"}); len(got) != 1 {
		t.Fatalf("search language: %v", got)
	}
}

// A sender's name and a word of the protected text find the message together.
func TestSearchMixesSenderAndProtectedWord(t *testing.T) {
	f, _ := sealedFixture(t, true)
	f.openedMessage(1, "bo@example.org")
	if got := f.search("bo zebrafinch"); len(got) != 1 {
		t.Fatalf("search: %v", got)
	}
	if got := f.found(MailSearch{Text: "zebrafinch", From: []string{"Bo"}}); len(got) != 1 {
		t.Fatalf("search language: %v", got)
	}
}

// subject: matches a word of the protected subject and not one only in its text.
func TestSubjectKeyMatchesOnlyAProtectedSubject(t *testing.T) {
	f, _ := sealedFixture(t, true)
	f.openedMessage(1, "bo@example.org")
	if got := f.found(MailSearch{Subject: []string{"inner"}}); len(got) != 1 {
		t.Fatalf("subject word: %v", got)
	}
	if got := f.found(MailSearch{Subject: []string{"zebrafinch"}}); len(got) != 0 {
		t.Fatalf("text word as subject: %v", got)
	}
}

// Without fingerprints (no Plus) a protected message is found by its sender and its outer subject,
// never by its contents.
func TestWithoutFingerprintsSearchFindsBySenderAndOuterSubject(t *testing.T) {
	f, _ := sealedFixture(t, false)
	f.openedMessage(1, "bo@example.org")
	if got := f.search("zebrafinch"); len(got) != 0 {
		t.Fatalf("contents: %v", got)
	}
	if got := f.search("encrypted"); len(got) != 1 {
		t.Fatalf("outer subject: %v", got)
	}
	if got := f.search("bo"); len(got) != 1 {
		t.Fatalf("sender: %v", got)
	}
}

// Word suggestions never offer a word of protected mail.
func TestSuggestionsOfferNoProtectedWord(t *testing.T) {
	f, _ := sealedFixture(t, true)
	f.openedMessage(1, "bo@example.org")
	got, err := f.s.SuggestedWords(ctx, "zebr", 10)
	f.must(err)
	if len(got) != 0 {
		t.Fatalf("offered %v", got)
	}
}

// keyedSealer is a sealer that says whether its key loaded.
type keyedSealer struct {
	*fakeSealer
	loaded bool
}

func (k keyedSealer) KeyLoaded() bool { return k.loaded }

// Rows held plain from before the store had a sealer are stored encrypted, a batch at a time,
// until none is left.
func TestSealHeldStoresPlainRowsEncrypted(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	f.setBody(id, []byte("x"), opened())
	draft, err := f.keep(Draft{Row: model.MessageRow{Thread: "d1", Subject: "Quokka", InboxClass: model.InboxFocused},
		Body: []byte("Subject: Quokka\r\n\r\nThe numbat text"), Facts: BodyFacts{Read: true, IndexText: "The numbat text"},
		Protection: encrypting(), Then: model.ActionSaveDraft})
	f.must(err)
	plain := f.upsert(f.inbox.ID, msg{uid: 2, subject: "Plain wombat"})[0]
	f.s.SetSealer(&fakeSealer{key: 7, indexes: true})
	n, err := f.s.SealHeld(ctx, 1)
	f.must(err)
	if n != 1 {
		t.Fatalf("first batch %d", n)
	}
	for n > 0 {
		n, err = f.s.SealHeld(ctx, 1)
		f.must(err)
	}
	for _, w := range []string{"zebrafinch", "inner", "numbat", "quokka"} {
		if f.indexHolds(w) || f.fileHolds(w) {
			t.Fatalf("%q held plain", w)
		}
	}
	if got := f.stored(plain); got.sealedSubject != nil || got.subject != "Plain wombat" {
		t.Fatalf("plain mail touched: %+v", got)
	}
	m, _ := f.message(id)
	body, err := f.s.Body(ctx, draft)
	f.must(err)
	if m.Subject != "Inner budget" || !bytes.Contains(body, []byte("numbat")) || len(f.search("zebrafinch")) != 1 {
		t.Fatalf("read %q %q", m.Subject, body)
	}
}

// Values that cannot be opened are named only when the key loaded: a locked secret store names
// none.
func TestUnopenableNeedsALoadedKey(t *testing.T) {
	f := newFixture(t)
	f.s.SetSealer(&fakeSealer{key: 7, indexes: true})
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	f.setBody(id, []byte("x"), opened())
	f.upsert(f.inbox.ID, msg{uid: 2})
	other := &fakeSealer{key: 8, indexes: true}
	f.s.SetSealer(keyedSealer{other, false})
	got, _, err := f.s.Unopenable(ctx, 0, 10)
	f.must(err)
	if len(got) != 0 {
		t.Fatalf("locked: %v", got)
	}
	f.s.SetSealer(keyedSealer{other, true})
	got, _, err = f.s.Unopenable(ctx, 0, 10)
	f.must(err)
	if len(got) != 1 || got[0].ID != id || got[0].Draft {
		t.Fatalf("loaded: %+v", got)
	}
	f.must(f.s.DropSealed(ctx, id, false))
	m, _ := f.message(id)
	if got := f.stored(id); got.sealedSubject != nil || got.words != 0 || m.IsDecrypted {
		t.Fatalf("kept %+v", got)
	}
}

// plainEra is a protected message opened before the store had a sealer, held plain, and the
// sealer then set.
func plainEra(t *testing.T) (*fixture, model.MessageID) {
	t.Helper()
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1, subject: "Encrypted message"})[0]
	f.setBody(id, []byte("x"), opened())
	f.s.SetSealer(&fakeSealer{key: 7, indexes: true})
	return f, id
}

// A header sync reaching a row held plain before the sealing job does stores it encrypted first:
// the decrypted subject is neither left plain nor lost.
func TestAHeaderSyncBeforeTheJobSealsTheRowFirst(t *testing.T) {
	f, id := plainEra(t)
	f.upsert(f.inbox.ID, msg{uid: 1, subject: "Encrypted message", read: true})
	if f.indexHolds("inner") || f.fileHolds("Inner budget") || f.fileHolds("Secret preview") {
		t.Fatal("the decrypted values stayed plain")
	}
	if m, _ := f.message(id); m.Subject != "Inner budget" || m.Preview != "Secret preview of the budget" {
		t.Fatalf("read %q %q", m.Subject, m.Preview)
	}
	if n, err := f.s.SealHeld(ctx, 10); err != nil || n != 0 {
		t.Fatalf("left %d %v", n, err)
	}
}

// A draft to be encrypted, held plain from before and written again before the job reaches it,
// is stored encrypted whole, its body too.
func TestADraftRewrittenBeforeTheJobIsSealedWhole(t *testing.T) {
	f := newFixture(t)
	id, err := f.keep(Draft{Row: model.MessageRow{Thread: "d1", Subject: "Quokka", InboxClass: model.InboxFocused},
		Body: []byte("Subject: Quokka\r\n\r\nThe numbat text"), Protection: encrypting(), Then: model.ActionSaveDraft})
	f.must(err)
	f.s.SetSealer(&fakeSealer{key: 7, indexes: true})
	_, err = f.s.UpsertMessages(ctx, f.archive.ID, []model.MessageRow{{ID: id, Thread: "d1", Subject: "Quokka",
		InboxClass: model.InboxFocused, MessageIDHeader: "new@example.org"}})
	f.must(err)
	if got := f.stored(id); got.sealedBody == nil || len(got.body) != 0 || f.fileHolds("numbat") {
		t.Fatalf("held plain: %+v", got)
	}
}

// A draft whose body cannot be opened says why: the key is away (wait), or this device's key
// cannot open it (lost).
func TestTheBodyOfADraftThatCannotBeOpenedSaysWhy(t *testing.T) {
	f, _ := sealedFixture(t, true)
	id, err := f.keep(Draft{Row: model.MessageRow{Thread: "d1", Subject: "Quokka", InboxClass: model.InboxFocused},
		Body: []byte("Subject: Quokka\r\n\r\nT"), Protection: encrypting(), Then: model.ActionSaveDraft})
	f.must(err)
	f.s.SetSealer(keyedSealer{&fakeSealer{key: 8}, false})
	if _, err := f.s.Body(ctx, id); !errors.Is(err, ErrSealedLocked) {
		t.Fatalf("locked: %v", err)
	}
	f.s.SetSealer(keyedSealer{&fakeSealer{key: 8}, true})
	if _, err := f.s.Body(ctx, id); !errors.Is(err, ErrSealedLost) {
		t.Fatalf("lost: %v", err)
	}
}

// A draft whose send or save is queued is never let go of: its send says it cannot be read instead.
func TestUnopenableLeavesADraftWithAQueuedChange(t *testing.T) {
	f, _ := sealedFixture(t, true)
	_, err := f.keep(Draft{Row: model.MessageRow{Thread: "d1", Subject: "Quokka", InboxClass: model.InboxFocused},
		Body: []byte("Subject: Quokka\r\n\r\nT"), Protection: encrypting(), Then: model.ActionSend})
	f.must(err)
	f.s.SetSealer(keyedSealer{&fakeSealer{key: 8}, true})
	got, _, err := f.s.Unopenable(ctx, 0, 10)
	f.must(err)
	if len(got) != 0 {
		t.Fatalf("named %+v", got)
	}
}

// An encrypted draft the server holds encrypted takes each new subject written, and written plain
// again shows its subject plain.
func TestADraftTheServerHoldsEncryptedTakesItsNewSubject(t *testing.T) {
	f, _ := sealedFixture(t, true)
	write := func(id model.MessageID, subject string, p *model.ProtectionRequirement) model.MessageID {
		t.Helper()
		got, err := f.keep(Draft{Row: model.MessageRow{ID: id, Thread: "d1", Subject: subject, InboxClass: model.InboxFocused},
			Body: []byte("Subject: " + subject + "\r\n\r\nT"), Protection: p, Then: model.ActionSaveDraft})
		f.must(err)
		return got
	}
	id := write(0, "Quokka", encrypting())
	f.must(f.s.MarkProtected(ctx, id))
	write(id, "Kiwi", encrypting())
	if m, _ := f.message(id); m.Subject != "Kiwi" {
		t.Fatalf("encrypted: %q", m.Subject)
	}
	write(id, "Wombat", nil)
	m, _ := f.message(id)
	if got := f.stored(id); m.Subject != "Wombat" || got.subject != "Wombat" || m.IsProtected {
		t.Fatalf("plain: %q %+v", m.Subject, got)
	}
}

// Fingerprints made stay while the key is away: a header sync then never wipes them.
func TestFingerprintsStayWhileTheKeyIsAway(t *testing.T) {
	f, x := sealedFixture(t, true)
	id := f.openedMessage(1, "bo@example.org")
	before := f.stored(id).words
	f.s.SetSealer(awaySealer{x})
	f.upsert(f.inbox.ID, msg{uid: 1, subject: "Encrypted message", read: true})
	if got := f.stored(id).words; got != before {
		t.Fatalf("fingerprints %d, were %d", got, before)
	}
}

// awaySealer is a sealer whose key is away: it seals and fingerprints nothing.
type awaySealer struct{ *fakeSealer }

func (awaySealer) Seal(int64, []byte) ([]byte, error) { return nil, errors.New("locked") }
func (awaySealer) Open(int64, []byte) ([]byte, bool)  { return nil, false }
func (awaySealer) Words(WordField, string) [][]byte   { return nil }
func (awaySealer) KeyLoaded() bool                    { return false }

// A protected row keeps the outer subject the server shows, so one whose stored values cannot be
// opened still shows it.
func TestAnUnopenableRowShowsTheOuterSubject(t *testing.T) {
	f, id := plainEra(t)
	n, err := f.s.SealHeld(ctx, 10)
	f.must(err)
	if n != 1 {
		t.Fatalf("sealed %d", n)
	}
	f.upsert(f.inbox.ID, msg{uid: 1, subject: "Encrypted message", read: true})
	f.s.SetSealer(&fakeSealer{key: 7, broken: true})
	if m, _ := f.message(id); m.Subject != "Encrypted message" {
		t.Fatalf("shown %q", m.Subject)
	}
}

// With a sealer, the last word kept is the one searched by its start, as without one.
func TestTheLastKeptWordIsSearchedByItsStart(t *testing.T) {
	f, _ := sealedFixture(t, true)
	f.upsert(f.inbox.ID, msg{uid: 1, subject: "Budget numbers"})
	if got := f.search(`numb "`); len(got) != 1 {
		t.Fatalf("found %v", got)
	}
}

// Once the job has stored what was held plain and the log is checkpointed, neither the file nor its
// log holds the decrypted text.
func TestSealHeldLeavesNoPlainTextInTheLog(t *testing.T) {
	f, _ := plainEra(t)
	for {
		n, err := f.s.SealHeld(ctx, 10)
		f.must(err)
		if n == 0 {
			break
		}
	}
	f.must(f.s.Checkpoint(ctx))
	for _, p := range []string{f.path, f.path + "-wal"} {
		b, _ := os.ReadFile(p)
		if bytes.Contains(bytes.ToLower(b), []byte("zebrafinch")) {
			t.Fatalf("%s holds the decrypted text", p)
		}
	}
}

// scanSealedValuesSeeds are FuzzScanSealedValues's seeds, run as unit cases by
// TestScanSealedValuesSeeds.
func scanSealedValuesSeeds(_ testing.TB, add func(subject []byte, preview []byte)) {
	add([]byte("SEALED:"), []byte{})
	add([]byte{}, []byte("SEALED:\x00\x00\x00\x00\x00\x00\x00\x01\x07abc"))
}

func TestScanSealedValuesSeeds(t *testing.T) {
	scanSealedValuesSeeds(t, func(subject []byte, preview []byte) { checkScanSealedValues(t, subject, preview) })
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
