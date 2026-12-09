// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// recountAddresses is every address of every message, lowercased and trimmed: the sender's (role
// 1) and each recipient's, To and Cc (role 2).
const recountAddresses = `WITH a AS (
		SELECT m.id, m.date, m.folder, lower(trim(m.from_email)) AS address, 1 AS role FROM message m
		UNION ALL
		SELECT m.id, m.date, m.folder, lower(trim(json_extract(j.value, '$.email'))), 2 FROM message m, json_each(m.to_json) j
		UNION ALL
		SELECT m.id, m.date, m.folder, lower(trim(json_extract(j.value, '$.email'))), 2 FROM message m, json_each(m.cc_json) j
	), pm AS (
		SELECT address, date, id, folder, MAX(role = 1) + 2 * MAX(role = 2) AS role FROM a
		WHERE address IS NOT NULL AND address != '' GROUP BY address, id
	)`

// recountPersonMessages is the address to message table as the messages make it.
const recountPersonMessages = recountAddresses + `
	SELECT address || '|' || date || '|' || id || '|' || role FROM pm ORDER BY 1`

// recountPeople is each person as the messages make them: the Sent mail to them, the Inbox mail
// from them, and the date of the newest mail with them.
const recountPeople = recountAddresses + `
	SELECT pm.address || '|' || SUM(f.kind = 'sent' AND pm.role & 2 != 0) || '|' || SUM(f.kind = 'inbox' AND pm.role & 1 != 0)
		|| '|' || MAX(pm.date)
	FROM pm JOIN folder f ON f.id = pm.folder GROUP BY pm.address ORDER BY 1`

const keptPersonMessages = `SELECT address || '|' || date || '|' || message || '|' || role FROM person_message ORDER BY 1`

// recountNames is every name each person's mail gives them.
const recountNames = recountAddresses + `, n AS (
		SELECT lower(trim(m.from_email)) AS address, m.from_name AS name FROM message m
		UNION SELECT lower(trim(json_extract(j.value, '$.email'))), json_extract(j.value, '$.name') FROM message m, json_each(m.to_json) j
		UNION SELECT lower(trim(json_extract(j.value, '$.email'))), json_extract(j.value, '$.name') FROM message m, json_each(m.cc_json) j
	)
	SELECT DISTINCT address || '|' || name FROM n WHERE address IS NOT NULL AND address != '' AND name IS NOT NULL AND name != ''
	ORDER BY 1`

const keptNames = `SELECT address || '|' || name FROM person_name ORDER BY 1`

const keptPeople = `SELECT address || '|' || sent || '|' || received || '|' || last_date FROM person ORDER BY 1`

// recountCopies is each message and whether oneCopy hides it.
const recountCopies = `SELECT m.id || '|' || (NOT ` + oneCopyCondition + `) FROM message m ORDER BY m.id`

const keptCopies = `SELECT id || '|' || extra_copy FROM message ORDER BY id`

// peopleAsRecount fails the test when the people kept differ from a recount of the messages.
func peopleAsRecount(t *testing.T, s *Store, after string) {
	t.Helper()
	if want, got := lines(t, s, recountPersonMessages), lines(t, s, keptPersonMessages); !slices.Equal(want, got) {
		t.Fatalf("after %s the people's messages differ from a recount:\n%s", after, difference(want, got))
	}
	if want, got := lines(t, s, recountPeople), lines(t, s, keptPeople); !slices.Equal(want, got) {
		t.Fatalf("after %s the people differ from a recount:\n%s", after, difference(want, got))
	}
	// A name stays while its person does, so the kept names hold every name the mail gives.
	if want, got := lines(t, s, recountNames), lines(t, s, keptNames); !isSubset(want, got) {
		t.Fatalf("after %s the people's names miss some the mail gives:\n%s", after, difference(want, got))
	}
}

// copiesAsRecount fails the test when the copies kept hidden differ from what oneCopy hides.
func copiesAsRecount(t *testing.T, s *Store, after string) {
	t.Helper()
	if want, got := lines(t, s, recountCopies), lines(t, s, keptCopies); !slices.Equal(want, got) {
		t.Fatalf("after %s the copies differ from oneCopy's:\n%s", after, difference(want, got))
	}
}

// peopleStore is a mailStore whose mail goes between a few people, in a few copies.
type peopleStore struct {
	*mailStore
	// before writes the messages as the store did before it kept whether each is in the search
	// index (a store made before searchedMigration has no column for it).
	before bool
}

var (
	peopleAddresses = []string{"bo@example.org", "BO@example.org", " ann@example.org", "cy@example.org", "Di@Example.org",
		"anna@example.org", ""}
	peopleNames = []string{"", "Bo", "Ann A", "Cy"}
	emailIDs    = []string{"", "e1", "e2", "e3", "e4"}
)

func newPeopleStore(t *testing.T, seed uint64, n int) *peopleStore {
	t.Helper()
	return newPeopleStoreAs(t, seed, n, false)
}

// newPeopleStoreAs is newPeopleStore, its messages written as before searchedMigration when before.
func newPeopleStoreAs(t *testing.T, seed uint64, n int, before bool) *peopleStore {
	t.Helper()
	p := &peopleStore{mailStore: newMailStore(t, seed, 0), before: before}
	for range n {
		p.insert()
	}
	return p
}

func (p *peopleStore) address() model.Address {
	return model.Address{Name: peopleNames[p.rnd.IntN(len(peopleNames))], Email: peopleAddresses[p.rnd.IntN(len(peopleAddresses))]}
}

func (p *peopleStore) addresses() []model.Address {
	var out []model.Address
	for range p.rnd.IntN(4) {
		out = append(out, p.address())
	}
	return out
}

func (p *peopleStore) insert() {
	p.t.Helper()
	folder := p.anyFolder()
	p.uid++
	r := model.MessageRow{UID: p.uid, Thread: model.ThreadID(p.threadOf()), From: p.address(), To: p.addresses(),
		Cc: p.addresses(), Subject: "Hej", Date: minutes(float64(p.rnd.IntN(500))), InboxClass: model.InboxFocused,
		EmailID: emailIDs[p.rnd.IntN(len(emailIDs))]}
	if p.before {
		p.must(upsertAsBefore(p.s, folder.ID, r))
		return
	}
	_, err := p.s.UpsertMessages(ctx, folder.ID, []model.MessageRow{r})
	p.must(err)
}

// upsertAsBefore is UpsertMessages of one row as the store wrote it before searchedMigration:
// every message in the search index at once, with nothing kept of it on the row.
func upsertAsBefore(s *Store, folder model.FolderID, r model.MessageRow) error {
	_, err := s.upsertInGroups(ctx, "upsert messages", folder, 1,
		func(tx execer, account string, _ int, joins *threadJoins) (int64, error) {
			r.Account, r.Folder = model.AccountID(account), folder
			id, err := storeRow(ctx, tx, r)
			if err != nil {
				return 0, err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM message_fts WHERE rowid = ?`, id); err != nil {
				return 0, err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO message_fts (rowid, subject, sender_name, sender_address, preview, body)
				SELECT id, subject, from_name, from_email, preview, '' FROM message WHERE id = ?`, id); err != nil {
				return 0, err
			}
			return id, keepReferences(ctx, tx, id, r, joins)
		})
	return err
}

// change makes one random change of the messages and the folders, and names it.
func (p *peopleStore) change() string {
	p.t.Helper()
	id, account, folder, ok := p.anyMessage()
	op := p.rnd.IntN(10)
	if !ok {
		op = 0
	}
	if op == 8 && p.keepKinds {
		op = 0
	}
	switch op {
	case 0, 1:
		p.insert()
		return "an insert"
	case 2:
		p.must(p.s.RemoveMessage(ctx, model.MessageID(id)))
		return "a delete"
	case 3:
		folders := p.folders[model.AccountID(account)]
		to := folders[p.rnd.IntN(len(folders))]
		p.uid++
		p.exec(`UPDATE message SET folder = ?, uid = ? WHERE id = ?`, int64(to.ID), p.uid, id)
		return "a move"
	case 4:
		p.exec(`UPDATE message SET email_id = ? WHERE id = ?`, emailIDs[p.rnd.IntN(len(emailIDs))], id)
		return "an email id change"
	case 5:
		p.exec(`UPDATE message SET date = ? WHERE id = ?`, minutes(float64(p.rnd.IntN(500))).UnixNano(), id)
		return "a date change"
	case 6:
		p.exec(`UPDATE message SET to_json = ?, cc_json = ? WHERE id = ?`, encodeAddresses(p.addresses()),
			encodeAddresses(p.addresses()), id)
		return "a change of recipients"
	case 7:
		a := p.address()
		p.exec(`UPDATE message SET from_email = ?, from_name = ? WHERE id = ?`, a.Email, a.Name, id)
		return "a change of sender"
	case 8:
		kinds := []model.FolderKind{model.FolderInbox, model.FolderSent, model.FolderArchive, model.FolderOther}
		p.exec(`UPDATE folder SET kind = ? WHERE id = ?`, string(kinds[p.rnd.IntN(len(kinds))]), folder)
		return "a folder's kind changed"
	default:
		p.must(p.s.UpdateFlags(ctx, model.MessageID(id), p.rnd.IntN(2) == 0, p.rnd.IntN(2) == 0))
		return "flags from the server"
	}
}

// filled runs the upkeep to its end: a folder whose kind changed has the people, or the copies,
// made again.
func filled(t *testing.T, s *Store) {
	t.Helper()
	mustOK(t, s.RunUpkeep(ctx, UpkeepOptions{}))
	for _, step := range []string{fillPeople, fillCopies} {
		done, err := fillDone(ctx, s.db, step)
		mustOK(t, err)
		if !done {
			t.Fatalf("the %s fill is not done after the upkeep", step)
		}
	}
}

// Whatever changes the messages, the people and the address to message table kept on write are
// what a recount of the messages gives.
func TestPeopleMatchARecount(t *testing.T) {
	t.Parallel()
	peopleMatchARecount(t, 21, 50)
}

// peopleMatchARecount is TestPeopleMatchARecount over the given number of random changes, chosen
// by seed.
func peopleMatchARecount(t *testing.T, seed uint64, changes int) {
	t.Helper()
	p := newPeopleStore(t, seed, 200)
	filled(t, p.s)
	peopleAsRecount(t, p.s, "the store was filled")
	for i := range changes {
		what := p.change()
		filled(t, p.s)
		peopleAsRecount(t, p.s, fmt.Sprintf("change %d, %s", i, what))
	}
}

// Whatever changes the messages, the copies kept hidden are those oneCopy hides.
func TestExtraCopyMatchesOneCopy(t *testing.T) {
	t.Parallel()
	extraCopyMatchesOneCopy(t, 22, 50)
}

// extraCopyMatchesOneCopy is TestExtraCopyMatchesOneCopy over the given number of random changes,
// chosen by seed.
func extraCopyMatchesOneCopy(t *testing.T, seed uint64, changes int) {
	t.Helper()
	p := newPeopleStore(t, seed, 200)
	filled(t, p.s)
	copiesAsRecount(t, p.s, "the store was filled")
	for i := range changes {
		what := p.change()
		filled(t, p.s)
		copiesAsRecount(t, p.s, fmt.Sprintf("change %d, %s", i, what))
	}
}

// While the people and the copies are filled again, group by group, with the messages changing
// between the groups, each ends as a recount: no message counted twice or missed.
func TestPeopleAndCopiesFillWhileMailChanges(t *testing.T) {
	t.Parallel()
	peopleAndCopiesFillWhileMailChanges(t, 23, 100)
}

// peopleAndCopiesFillWhileMailChanges is TestPeopleAndCopiesFillWhileMailChanges over a store of n
// messages, its changes chosen by seed.
func peopleAndCopiesFillWhileMailChanges(t *testing.T, seed uint64, n int) {
	t.Helper()
	p := newPeopleStore(t, seed, n)
	// A folder's kind changed starts the fills again, which the recount's test covers.
	p.keepKinds = true
	refill(t, p.s)
	smallFillGroups(p.s, 7)
	for step := 0; ; step++ {
		if step > 5000 {
			t.Fatal("the fills never ended")
		}
		people, err := p.s.peopleStep(ctx)
		mustOK(t, err)
		copies, err := p.s.copiesStep(ctx)
		mustOK(t, err)
		if people && copies {
			break
		}
		for range 2 {
			p.change()
		}
	}
	peopleAsRecount(t, p.s, "the fill")
	copiesAsRecount(t, p.s, "the fill")
}

// A person's name is the newest one their mail gives them.
func TestAPersonsNameIsTheNewestGiven(t *testing.T) {
	f := newFixture(t)
	r := func(uid uint32, name string, at float64) model.MessageRow {
		row := msg{uid: uid, minutes: at}.row()
		row.From = model.Address{Name: name, Email: "Bo@Example.org"}
		return row
	}
	_, err := f.s.UpsertMessages(ctx, f.inbox.ID, []model.MessageRow{r(1, "Bo Old", 1), r(2, "Bo New", 3), r(3, "", 4), r(4, "Bo Older", 2)})
	f.must(err)
	people, err := f.s.People(ctx, 10)
	f.must(err)
	if len(people) == 0 || people[0].Address.Email != "bo@example.org" || people[0].Address.Name != "Bo New" || people[0].Received != 4 {
		t.Fatalf("people %+v", people)
	}
}

// The people are those mail was exchanged with, the most first, then by address; until their
// fill is done the store says so, and the caller reads the mail as before.
func TestPeopleAreRankedAndWaitForTheirFill(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID, msg{uid: 1, from: "cy@example.org", minutes: 1}, msg{uid: 2, from: "bo@example.org", minutes: 2},
		msg{uid: 3, from: "bo@example.org", minutes: 3}, msg{uid: 4, from: "ann@example.org", minutes: 4})
	f.upsert(f.sent.ID, msg{uid: 1, from: "anna@example.org", to: []string{"cy@example.org", "di@example.org"}, minutes: 5})
	f.upsert(f.trash.ID, msg{uid: 1, from: "ed@example.org", minutes: 6})
	people, err := f.s.People(ctx, 10)
	f.must(err)
	var got []string
	for _, p := range people {
		got = append(got, fmt.Sprintf("%s %d %d", p.Address.Email, p.Sent, p.Received))
	}
	want := []string{"bo@example.org 0 2", "cy@example.org 1 1", "ann@example.org 0 1", "di@example.org 1 0"}
	if !slices.Equal(got, want) {
		t.Fatalf("people %v", got)
	}
	refill(t, f.s)
	if _, err := f.s.People(ctx, 10); err != ErrNotFilled {
		t.Fatalf("unfilled people: %v", err)
	}
	filled(t, f.s)
	again, err := f.s.People(ctx, 10)
	f.must(err)
	if len(again) != len(people) {
		t.Fatalf("filled again: %+v", again)
	}
}

// A store made before the people and the copies were kept reads them from the messages once
// migrated, and has them filled by the upkeep.
func TestAStoreFromBeforePeopleIsFilled(t *testing.T) {
	all := migrations
	migrations = all[:slices.Index(all, peopleMigration())]
	t.Cleanup(func() { migrations = all })
	p := newPeopleStoreAs(t, 24, 200, true)
	path := p.path
	mustOK(t, p.s.Close())
	migrations = all
	p.s = open(t, path)
	for _, step := range []string{fillPeople, fillCopies} {
		if done, err := fillDone(ctx, p.s.db, step); err != nil || done {
			t.Fatalf("the %s fill is done (%v) before the upkeep", step, err)
		}
	}
	if _, err := p.s.People(ctx, 10); err != ErrNotFilled {
		t.Fatalf("people before the fill: %v", err)
	}
	q := MailSearch{Text: "hej"}
	before, err := p.s.FindMail(ctx, q, Cursor{}, 500)
	mustOK(t, err)
	filled(t, p.s)
	peopleAsRecount(t, p.s, "the fill")
	copiesAsRecount(t, p.s, "the fill")
	after, err := p.s.FindMail(ctx, q, Cursor{}, 500)
	mustOK(t, err)
	if !slices.Equal(ids(before), ids(after)) {
		t.Fatalf("found %v before the fill, %v after", ids(before), ids(after))
	}
}

// isSubset is whether every line of want is in got.
func isSubset(want, got []string) bool {
	for _, w := range want {
		if !slices.Contains(got, w) {
			return false
		}
	}
	return true
}
