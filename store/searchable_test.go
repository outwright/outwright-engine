// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// What search finds (#237): a message on its way in (the sync fetches its body ahead) is found once
// its body is here; one kept without its body on purpose is found by what is stored once it waits
// no more; Junk is never found.

// waiting upserts m into folder as a sync does that fetches its body ahead.
func (f *fixture) waiting(folder model.FolderID, m msg) model.MessageID {
	f.t.Helper()
	r := m.row()
	r.AwaitsBody = true
	ids, err := f.s.UpsertMessages(ctx, folder, []model.MessageRow{r})
	f.must(err)
	return ids[0]
}

// foundBy is the messages a search of the words finds, by words and by FindMail.
func (f *fixture) foundBy(text string) []model.MessageID {
	f.t.Helper()
	return ids(f.search(text))
}

// A message on its way in is not found until its body is here, then by its subject and its body.
func TestAMessageOnItsWayInIsFoundOnceItsBodyCame(t *testing.T) {
	f := newFixture(t)
	id := f.waiting(f.inbox.ID, msg{uid: 1, subject: "Zebrafinch quarterly"})
	if got := f.foundBy("zebrafinch"); len(got) != 0 {
		t.Fatalf("found on its way in: %v", got)
	}
	// A later sync of it (its flags) keeps it waiting.
	f.waiting(f.inbox.ID, msg{uid: 1, subject: "Zebrafinch quarterly", read: true})
	if got := f.foundBy("zebrafinch"); len(got) != 0 {
		t.Fatalf("found after a sync of its flags: %v", got)
	}
	f.setBody(id, []byte("Subject: Zebrafinch quarterly\r\n\r\nThe numbat budget\r\n"),
		BodyFacts{Read: true, IndexText: "The numbat budget"})
	for _, word := range []string{"zebrafinch", "numbat"} {
		if got := f.foundBy(word); !slices.Equal(got, []model.MessageID{id}) {
			t.Fatalf("%q finds %v once its body came", word, got)
		}
	}
}

// A message a sync keeps without fetching its body ahead is found by what is stored at once.
func TestAMessageNotFetchedAheadIsFoundAtOnce(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1, subject: "Zebrafinch quarterly"})[0]
	if got := f.foundBy("zebrafinch"); !slices.Equal(got, []model.MessageID{id}) {
		t.Fatalf("found %v", got)
	}
}

// A message that waited for its body and will not be fetched ahead after all (older than the
// window, too large, its twin's body held, or fetching ahead held off) is found by what is stored
// once the wait is settled; one still to be fetched stays out.
func TestAMessageThatWillNotBeFetchedIsFoundOnceTheWaitIsSettled(t *testing.T) {
	f := newFixture(t)
	old := f.waiting(f.inbox.ID, msg{uid: 1, subject: "Zebrafinch old", minutes: 1})
	large := f.waiting(f.inbox.ID, msg{uid: 2, subject: "Zebrafinch large", minutes: 50})
	f.must(f.s.MarkTooLarge(ctx, large, 10))
	soon := f.waiting(f.inbox.ID, msg{uid: 3, subject: "Zebrafinch soon", minutes: 60})
	f.must(f.s.IndexWaiting(ctx, f.account.ID, WaitingRule{Since: minutes(10), Now: minutes(100), CapMB: 10}))
	got := f.foundBy("zebrafinch")
	slices.Sort(got)
	if want := []model.MessageID{old, large}; !slices.Equal(got, want) {
		t.Fatalf("found %v, want %v (not %v, still to be fetched)", got, want, soon)
	}
	// Fetching ahead held off: everything waiting is found.
	f.must(f.s.IndexWaiting(ctx, f.account.ID, WaitingRule{Since: minutes(10), Now: minutes(100), CapMB: 10, All: true}))
	if got := f.foundBy("zebrafinch"); len(got) != 3 {
		t.Fatalf("found %v once held off", got)
	}
}

// Junk is never searched: not by its words, not by filters alone, not one moved into it; one moved
// out of it is found again, by its body's words when it holds its body.
func TestJunkIsNeverSearched(t *testing.T) {
	f := newFixture(t)
	junk := f.withJunk()
	inJunk := f.upsert(junk.ID, msg{uid: 1, subject: "Zebrafinch prize"})[0]
	moved := f.upsert(f.inbox.ID, msg{uid: 2, subject: "Zebrafinch invoice"})[0]
	f.setBody(moved, []byte("Subject: Zebrafinch invoice\r\n\r\nThe numbat total\r\n"),
		BodyFacts{Read: true, IndexText: "The numbat total"})
	_, err := f.s.Enqueue(ctx, model.Move(moved, model.FolderJunk))
	f.must(err)
	if got := f.foundBy("zebrafinch"); len(got) != 0 {
		t.Fatalf("Junk found by its words: %v", got)
	}
	unread := true
	if got := ids(f.find(MailSearch{Unread: &unread}, Cursor{}, 10)); slices.Contains(got, inJunk) || slices.Contains(got, moved) {
		t.Fatalf("Junk found by a filter: %v", got)
	}
	if f.indexHolds("zebrafinch") || f.indexHolds("numbat") {
		t.Fatal("Junk's words are in the search index")
	}
	_, err = f.s.Enqueue(ctx, model.Move(moved, model.FolderInbox))
	f.must(err)
	f.must(f.s.IndexWaiting(ctx, f.account.ID, WaitingRule{Since: minutes(0), Now: minutes(100), CapMB: 10}))
	waiting, err := f.s.WaitingWithBodies(ctx, f.account.ID, 10)
	f.must(err)
	if !slices.Equal(waiting, []model.MessageID{moved}) {
		t.Fatalf("held bodies waiting to be indexed %v", waiting)
	}
	f.must(f.s.IndexBodies(ctx, []IndexText{{ID: moved, Text: "The numbat total"}}))
	for _, word := range []string{"zebrafinch", "numbat"} {
		if got := f.foundBy(word); !slices.Equal(got, []model.MessageID{moved}) {
			t.Fatalf("%q finds %v once moved out of Junk", word, got)
		}
	}
}

// A store from before this change holds Junk's entries in the index: settling the waits takes them
// out.
func TestJunksEntriesFromBeforeAreTakenOut(t *testing.T) {
	f := newFixture(t)
	junk := f.withJunk()
	id := f.upsert(junk.ID, msg{uid: 1, subject: "Zebrafinch prize"})[0]
	_, err := f.s.db.ExecContext(ctx, `INSERT INTO message_fts (rowid, subject, sender_name, sender_address, preview, body)
		VALUES (?, 'Zebrafinch prize', 'Bo', 'bo@example.org', '', '')`, int64(id))
	f.must(err)
	_, err = f.s.db.ExecContext(ctx, `UPDATE message SET indexed = 1 WHERE id = ?`, int64(id))
	f.must(err)
	f.must(f.s.IndexWaiting(ctx, f.account.ID, WaitingRule{Since: minutes(0), Now: minutes(100), CapMB: 10}))
	if f.indexHolds("zebrafinch") {
		t.Fatal("Junk's entry is still in the index")
	}
}

// An encrypted message in Junk opened before the store had a sealer (its decrypted values held
// plain) has no search entry once a sealer stores them encrypted, and its row says so.
func TestAnEncryptedMessageInJunkSealedLaterHasNoSearchEntry(t *testing.T) {
	f := newFixture(t)
	junk := f.withJunk()
	id := f.upsert(junk.ID, msg{uid: 1, subject: "Encrypted message"})[0]
	f.setBody(id, []byte("x"), opened())
	f.s.SetSealer(&fakeSealer{key: 7, indexes: true})
	n, err := f.s.SealHeld(ctx, 10)
	f.must(err)
	if n == 0 {
		t.Fatal("nothing sealed")
	}
	var entries, indexed int
	f.must(f.s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_fts WHERE rowid = ?`, int64(id)).Scan(&entries))
	f.must(f.s.db.QueryRowContext(ctx, `SELECT indexed FROM message WHERE id = ?`, int64(id)).Scan(&indexed))
	if entries != 0 || indexed != 0 {
		t.Fatalf("%d search entries, indexed %d", entries, indexed)
	}
}
