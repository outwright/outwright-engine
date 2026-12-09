// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"strings"
	"testing"
)

// decodeForTest stands in for the decoder the composition gives the upkeep (mime.FileName): it
// knows one encoded name.
func decodeForTest(name string) string {
	return strings.ReplaceAll(name, "=?UTF-8?Q?=C3=85r.pdf?=", "År.pdf")
}

// #232: the names a sync kept before they were decoded are decoded once by the upkeep, group by
// group; a name without encoded words stays as it is.
func TestTheUpkeepDecodesTheNamesKept(t *testing.T) {
	f := newFixture(t)
	smallFillGroups(f.s, 2)
	ids := f.upsert(f.inbox.ID, manyMsgs(1, 5)...)
	for _, id := range ids {
		f.must(f.s.SetAttachments(ctx, id, []Attachment{
			{Section: "2", Type: "application/pdf", Name: "=?UTF-8?Q?=C3=85r.pdf?=", Size: 9},
			{Section: "3", Type: "text/csv", Name: "plain.csv", Size: 9},
		}))
	}
	// As a store the migration found with mail in it.
	_, err := f.s.db.Exec(`UPDATE store_fill SET at = 0, until = (SELECT MAX(id) FROM message), done = 0 WHERE step = ?`, fillNames)
	f.must(err)
	f.must(f.s.RunUpkeep(ctx, UpkeepOptions{DecodeName: decodeForTest}))
	for _, id := range ids {
		got, err := f.s.Attachments(ctx, id)
		f.must(err)
		if len(got) != 2 || got[0].Name != "År.pdf" || got[1].Name != "plain.csv" {
			t.Fatalf("message %d: %+v", id, got)
		}
	}
	if r, err := fillRangeOf(ctx, f.s.db, fillNames); err != nil || !r.done {
		t.Fatalf("fill %+v %v", r, err)
	}
}

// Without a decoder the upkeep leaves the names for a later run that has one.
func TestTheUpkeepWithoutADecoderLeavesTheNames(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, manyMsgs(1, 1)...)[0]
	f.must(f.s.SetAttachments(ctx, id, []Attachment{{Section: "2", Type: "application/pdf", Name: "=?UTF-8?Q?=C3=85r.pdf?=", Size: 9}}))
	_, err := f.s.db.Exec(`UPDATE store_fill SET at = 0, until = (SELECT MAX(id) FROM message), done = 0 WHERE step = ?`, fillNames)
	f.must(err)
	f.must(f.s.RunUpkeep(ctx, UpkeepOptions{}))
	if r, err := fillRangeOf(ctx, f.s.db, fillNames); err != nil || r.done {
		t.Fatalf("fill %+v %v", r, err)
	}
}

// A name the kept list lacks is filled in from the body read whole; one it has stays.
func TestAnAttachmentsMissingNameIsFilledIn(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, manyMsgs(1, 1)...)[0]
	f.must(f.s.SetAttachments(ctx, id, []Attachment{
		{Section: "2", Type: "application/pdf", Size: 9},
		{Section: "3", Type: "text/csv", Name: "kept.csv", Size: 9},
	}))
	f.must(f.s.NameAttachments(ctx, id, map[string]string{"2": "årsbok.pdf", "3": "other.csv"}))
	got, err := f.s.Attachments(ctx, id)
	f.must(err)
	if len(got) != 2 || got[0].Name != "årsbok.pdf" || got[1].Name != "kept.csv" {
		t.Fatalf("%+v", got)
	}
}

// A JMAP or Graph account's names came decoded from its server: the upkeep leaves them as they are.
func TestTheUpkeepLeavesTheNamesOfAnAccountNotOverIMAP(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, manyMsgs(1, 1)...)[0]
	f.must(f.s.SetAttachments(ctx, id, []Attachment{{Section: "p2", Type: "application/pdf", Name: "=?UTF-8?Q?=C3=85r.pdf?=", Size: 9}}))
	_, err := f.s.db.Exec(`UPDATE account SET data = json_set(data, '$.mailVia', 'jmap')`)
	f.must(err)
	_, err = f.s.db.Exec(`UPDATE store_fill SET at = 0, until = (SELECT MAX(id) FROM message), done = 0 WHERE step = ?`, fillNames)
	f.must(err)
	f.must(f.s.RunUpkeep(ctx, UpkeepOptions{DecodeName: decodeForTest}))
	got, err := f.s.Attachments(ctx, id)
	f.must(err)
	if len(got) != 1 || got[0].Name != "=?UTF-8?Q?=C3=85r.pdf?=" {
		t.Fatalf("%+v", got)
	}
}

// A file kept without a name whose body is held (a structure's RFC 2231 name an earlier sync did
// not read) is named from its body by the upkeep, once, as an opened one is; a name kept stays.
func TestTheUpkeepNamesAHeldBodysFilesKeptWithoutOne(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, manyMsgs(1, 2)...)
	f.must(f.s.SetAttachments(ctx, ids[0], []Attachment{
		{Section: "2", Type: "application/pdf", Size: 9},
		{Section: "3", Type: "text/csv", Name: "kept.csv", Size: 9},
	}))
	f.must(f.s.SetBody(ctx, ids[0], rawOf("whole"), BodyFacts{}))
	// Not held: left for its opening.
	f.must(f.s.SetAttachments(ctx, ids[1], []Attachment{{Section: "2", Type: "application/pdf", Size: 9}}))
	_, err := f.s.db.Exec(`UPDATE store_fill SET at = 0, until = (SELECT MAX(id) FROM message), done = 0 WHERE step = ?`, fillNames)
	f.must(err)
	read := 0
	names := func(raw []byte) map[string]string {
		read++
		return map[string]string{"2": "årsbok.pdf", "3": "other.csv"}
	}
	f.must(f.s.RunUpkeep(ctx, UpkeepOptions{DecodeName: decodeForTest, NamesFromBody: names}))
	got, err := f.s.Attachments(ctx, ids[0])
	f.must(err)
	if len(got) != 2 || got[0].Name != "årsbok.pdf" || got[1].Name != "kept.csv" {
		t.Fatalf("held %+v", got)
	}
	if got, _ := f.s.Attachments(ctx, ids[1]); len(got) != 1 || got[0].Name != "" {
		t.Errorf("not held %+v", got)
	}
	if read != 1 {
		t.Errorf("%d bodies read, want the one held", read)
	}
}

// A protected message's body is never read for names (what is held of it is not what its
// structure's sections name); a file sent inline with its name (as some clients send a PDF) is
// named too; bodies past what one group reads are named in the groups after.
func TestTheUpkeepNamesFromBodiesInBoundedGroupsAndNeverAProtectedOne(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, manyMsgs(1, 4)...)
	for _, id := range ids {
		f.must(f.s.SetAttachments(ctx, id, []Attachment{{Section: "2", Type: "application/pdf", Inline: true, Size: 9}}))
	}
	large := []byte("From: bo@example.org\r\nSubject: Hej\r\n\r\n" + strings.Repeat("x", moveBytes) + "\r\n")
	f.must(f.s.SetBody(ctx, ids[0], large, BodyFacts{}))
	f.must(f.s.SetBody(ctx, ids[1], large, BodyFacts{}))
	f.must(f.s.SetBody(ctx, ids[2], []byte("From: x\r\nSubject: Inner\r\n\r\nPGP inner"), BodyFacts{Read: true, Protected: true,
		Decrypted: true, Subject: "Inner", Preview: "Secret", IndexText: "secret"}))
	f.must(f.s.SetBody(ctx, ids[3], rawOf("small"), BodyFacts{}))
	_, err := f.s.db.Exec(`UPDATE store_fill SET at = 0, until = (SELECT MAX(id) FROM message), done = 0 WHERE step = ?`, fillNames)
	f.must(err)
	var read [][]byte
	names := func(raw []byte) map[string]string {
		read = append(read, raw)
		return map[string]string{"2": "årsbok.pdf"}
	}
	f.must(f.s.RunUpkeep(ctx, UpkeepOptions{DecodeName: decodeForTest, NamesFromBody: names}))
	for i, id := range ids {
		got, err := f.s.Attachments(ctx, id)
		f.must(err)
		want := "årsbok.pdf"
		if i == 2 {
			want = ""
		}
		if len(got) != 1 || got[0].Name != want {
			t.Errorf("message %d: %+v", i, got)
		}
	}
	for _, raw := range read {
		if strings.Contains(string(raw), "PGP inner") {
			t.Fatal("a protected message's body was read for names")
		}
	}
	if len(read) != 3 {
		t.Errorf("%d bodies read, want the three not protected", len(read))
	}
}
