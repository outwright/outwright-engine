// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

func rawOf(word string) []byte {
	return []byte("From: bo@example.org\r\nSubject: Hej\r\n\r\n" + word + "\r\n")
}

// A group of bodies is written at once, each as SetBody writes one: its words found by search,
// and its twins (the same mail in another folder, without a body) given it too.
func TestSetBodiesOneTransactionKeepsTwins(t *testing.T) {
	f := newFixture(t)
	inbox := f.upsert(f.inbox.ID, msg{uid: 1, emailID: "gm:1"}, msg{uid: 2}, msg{uid: 3})
	archive := f.upsert(f.archive.ID, msg{uid: 1, emailID: "gm:1"})
	words := []string{"tulpanlök", "krukväxt", "vattenkanna"}
	var ws []BodyWrite
	for i, id := range inbox {
		ws = append(ws, BodyWrite{ID: id, Raw: rawOf(words[i]), Facts: BodyFacts{IndexText: words[i], Read: true}})
	}
	f.must(f.s.SetBodies(ctx, ws))
	for _, id := range append(slices.Clone(inbox), archive[0]) {
		if m, _ := f.message(id); !m.HasBody {
			t.Errorf("message %d holds no body", id)
		}
	}
	for _, w := range words {
		if len(f.search(w)) == 0 {
			t.Errorf("search finds no %q", w)
		}
	}
	if raw, err := f.s.Body(ctx, archive[0]); err != nil || string(raw) != string(rawOf(words[0])) {
		t.Errorf("the twin's body %q %v", raw, err)
	}
}

// The owner's own write waits for at most the group of bodies being written: a second group
// asked for meanwhile goes after it.
func TestOwnerWriteWaitsAtMostOneGroup(t *testing.T) {
	f := newFixtureConns(t, 4) // writers side by side, each reading as it goes
	var rows []msg
	for i := range 81 {
		rows = append(rows, msg{uid: uint32(i + 1)})
	}
	ids := f.upsert(f.inbox.ID, rows...)
	owner, first, second := ids[80], ids[:40], ids[40:80]
	// The order the writes commit in, as SQLite saw it.
	_, err := f.s.db.ExecContext(ctx, `CREATE TABLE commit_log (seq INTEGER PRIMARY KEY, what TEXT);
		CREATE TRIGGER owner_read AFTER UPDATE OF is_read ON message WHEN NEW.id = `+fmt.Sprint(int64(owner))+`
		BEGIN INSERT INTO commit_log (what) VALUES ('owner'); END;
		CREATE TRIGGER second_group AFTER UPDATE OF body ON message WHEN NEW.id = `+fmt.Sprint(int64(second[0]))+`
		BEGIN INSERT INTO commit_log (what) VALUES ('second'); END;
		CREATE TRIGGER first_group AFTER UPDATE OF body ON message WHEN NEW.id = `+fmt.Sprint(int64(first[0]))+`
		BEGIN INSERT INTO commit_log (what) VALUES ('first'); END;`)
	f.must(err)
	group := func(ids []model.MessageID) []BodyWrite {
		var ws []BodyWrite
		for _, id := range ids {
			ws = append(ws, BodyWrite{ID: id, Raw: append(rawOf("ord"), make([]byte, 200_000)...), Facts: BodyFacts{IndexText: "ord"}})
		}
		return ws
	}
	// The first group held in the gate until the owner's write and then the second group wait.
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.s.WatchGate(func(e GateEvent) {
		if e.Op == "set bodies" && !e.Leave {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
	})
	t.Cleanup(func() { f.s.WatchGate(nil) })
	var wg sync.WaitGroup
	wg.Go(func() { f.must(f.s.SetBodies(ctx, group(first))) })
	<-entered
	wg.Go(func() {
		_, err := f.s.Enqueue(ctx, model.SetRead(owner, true))
		f.must(err)
	})
	wait.Until(t, "the queued change waiting at the gate", func() bool { return f.s.gate.waiters(classOrdinary) > 0 })
	wg.Go(func() { f.must(f.s.SetBodies(ctx, group(second))) })
	wait.Until(t, "the second group waiting at the gate", func() bool { return f.s.gate.waiters(classGroup) > 0 })
	close(release)
	wait.Returns(t, "the writes done", wg.Wait)
	var order []string
	rowsOut, err := f.s.db.QueryContext(ctx, `SELECT what FROM commit_log ORDER BY seq`)
	f.must(err)
	for rowsOut.Next() {
		var w string
		f.must(rowsOut.Scan(&w))
		order = append(order, w)
	}
	f.must(rowsOut.Close())
	if i := slices.Index(order, "owner"); i < 0 || i > slices.Index(order, "second") {
		t.Errorf("commits in the order %v: the owner waited for a second group", order)
	}
}

// Parts held while the body was not are let go of once the whole body is kept.
func TestPartsDroppedWhenBodyKept(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	parts := []Part{{Section: "1", Data: []byte("text first")}, {Section: "2", Data: []byte("decoded"), Decoded: true}}
	f.must(f.s.SetParts(ctx, id, parts))
	got, err := f.s.Parts(ctx, id)
	f.must(err)
	if !reflect.DeepEqual(got, parts) {
		t.Fatalf("parts %+v, want %+v", got, parts)
	}
	f.must(f.s.SetBodies(ctx, []BodyWrite{{ID: id, Raw: rawOf("whole")}}))
	if got, err := f.s.Parts(ctx, id); err != nil || len(got) != 0 {
		t.Errorf("parts after the body %+v %v", got, err)
	}
	f.must(f.s.SetParts(ctx, id, parts))
	f.must(f.s.SetBody(ctx, id, rawOf("whole"), BodyFacts{}))
	if got, err := f.s.Parts(ctx, id); err != nil || len(got) != 0 {
		t.Errorf("parts after SetBody %+v %v", got, err)
	}
}

func TestAttachmentsRoundTrip(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1})[0]
	list := []Attachment{{Section: "2", Type: "application/pdf", Name: "minutes.pdf", Size: 5 << 20},
		{Section: "1.2", Type: "image/png", Name: "logo.png", Size: 2048, Inline: true}}
	f.must(f.s.SetAttachments(ctx, id, list))
	got, err := f.s.Attachments(ctx, id)
	f.must(err)
	if !reflect.DeepEqual(got, list) {
		t.Errorf("attachments %+v, want %+v", got, list)
	}
	f.must(f.s.SetAttachments(ctx, id, list[:1]))
	if got, _ := f.s.Attachments(ctx, id); len(got) != 1 {
		t.Errorf("attachments set again %+v", got)
	}
}

// Every keyword a message carries is kept by its uid; the flags kept in columns of their own
// (\Seen, \Flagged) are not keywords.
func TestKeywordsRoundTrip(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2})
	f.must(f.s.SetKeywords(ctx, f.inbox.ID, map[uint32][]string{1: {"$Junk", `\Flagged`, "$Phishing", `\Seen`}, 2: nil}))
	m, _ := f.message(ids[0])
	if !slices.Equal(m.Keywords, []string{"$Junk", "$Phishing"}) {
		t.Errorf("keywords %v", m.Keywords)
	}
	if m, _ := f.message(ids[1]); len(m.Keywords) != 0 {
		t.Errorf("a message without keywords has %v", m.Keywords)
	}
}

// A message's size and the header block it came with are kept as the server gave them.
func TestSizeAndHeaderKept(t *testing.T) {
	f := newFixture(t)
	r := msg{uid: 1}.row()
	r.Size, r.Header = 4321, []byte("From: bo@example.org\r\nAuthentication-Results: mx.example.org; dmarc=pass\r\n\r\n")
	ids, err := f.s.UpsertMessages(ctx, f.inbox.ID, []model.MessageRow{r})
	f.must(err)
	m, _ := f.message(ids[0])
	if m.Size != 4321 {
		t.Errorf("size %d", m.Size)
	}
	if h, err := f.s.Header(ctx, ids[0]); err != nil || string(h) != string(r.Header) {
		t.Errorf("header %q %v", h, err)
	}
}

// Inbox, Sent and Archive are kept up to date unless the owner says otherwise; every other folder
// is synced when opened.
func TestDefaultSyncModeByKind(t *testing.T) {
	f := newFixture(t)
	for _, folder := range f.folders(f.account.ID) {
		got, err := f.s.FolderSyncMode(ctx, folder.ID)
		f.must(err)
		want := ModeOnOpen
		if folder.Kind == model.FolderInbox || folder.Kind == model.FolderSent || folder.Kind == model.FolderArchive {
			want = ModeKept
		}
		if got != want {
			t.Errorf("%s: %q, want %q", folder.Kind, got, want)
		}
	}
	f.must(f.s.SetFolderSyncMode(ctx, f.inbox.ID, ModeNone))
	f.must(f.s.SetFolderSyncMode(ctx, f.trash.ID, ModeKept))
	if got, _ := f.s.FolderSyncMode(ctx, f.inbox.ID); got != ModeNone {
		t.Errorf("the Inbox set to none: %q", got)
	}
	if got, _ := f.s.FolderSyncMode(ctx, f.trash.ID); got != ModeKept {
		t.Errorf("Trash set to kept: %q", got)
	}
	if err := f.s.SetFolderSyncMode(ctx, f.inbox.ID, "sometimes"); err == nil {
		t.Error("a mode that is none of the three was taken")
	}
}

// A mail whose twin in another folder holds its body is not fetched again.
func TestBodiesToFetchSkipsTwinHeld(t *testing.T) {
	f := newFixture(t)
	inbox := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 10, emailID: "gm:1"}, msg{uid: 2, minutes: 20})
	archive := f.upsert(f.archive.ID, msg{uid: 1, minutes: 10, emailID: "gm:1"})
	f.must(f.s.SetBody(ctx, archive[0], rawOf("held"), BodyFacts{}))
	got, err := f.s.BodiesToFetch(ctx, f.account.ID, minutes(0), minutes(100), 10, nil, 10)
	f.must(err)
	if !slices.Equal(got, []model.MessageID{inbox[1]}) {
		t.Errorf("bodies to fetch %v, want %v", got, inbox[1:])
	}
}

// Only folders kept up to date have their bodies fetched ahead.
func TestBodiesToFetchOnlyKeptFolders(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, append(standardFolders(f.account.ID),
		model.Folder{Path: "Projects", Name: "Projects", Kind: model.FolderOther, UIDValidity: 1})))
	f.inbox = f.folderOf(f.account.ID, model.FolderInbox)
	var projects model.FolderID
	for _, folder := range f.folders(f.account.ID) {
		if folder.Path == "Projects" {
			projects = folder.ID
		}
	}
	inbox := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 10})
	other := f.upsert(projects, msg{uid: 1, minutes: 20})
	got, err := f.s.BodiesToFetch(ctx, f.account.ID, minutes(0), minutes(100), 10, nil, 10)
	f.must(err)
	if !slices.Equal(got, inbox) {
		t.Errorf("bodies to fetch %v, want only the Inbox's %v", got, inbox)
	}
	f.must(f.s.SetFolderSyncMode(ctx, projects, ModeKept))
	f.must(f.s.SetFolderSyncMode(ctx, f.inbox.ID, ModeOnOpen))
	got, err = f.s.BodiesToFetch(ctx, f.account.ID, minutes(0), minutes(100), 10, nil, 10)
	f.must(err)
	if !slices.Equal(got, other) {
		t.Errorf("bodies to fetch %v, want only Projects' %v", got, other)
	}
}
