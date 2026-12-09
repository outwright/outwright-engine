// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

// The bodies to fetch ahead are the account's messages on the server held without one, since a
// time: the Inbox's first, newest first, read or not (the mail the owner is about to read is the
// newest, and an old unread one must not hold it up); then the other folders' the same way.
func TestBodiesToFetchAreTheInboxsNewestFirst(t *testing.T) {
	f := newFixture(t)
	inbox := f.upsert(f.inbox.ID,
		msg{uid: 1, minutes: 10, read: true},
		msg{uid: 2, minutes: 20},
		msg{uid: 3, minutes: 30, read: true},
		msg{uid: 4, minutes: 40},
		msg{uid: 5, minutes: 1}, // before since
		msg{uid: 6, minutes: 50},
	)
	archive := f.upsert(f.archive.ID, msg{uid: 1, minutes: 60, read: true}, msg{uid: 2, minutes: 15})
	f.must(f.s.SetBody(ctx, inbox[5], []byte("From: bo@example.org\r\n\r\nheld\r\n"), BodyFacts{}))
	other := f.addAccount("Bo", "bo@example.org", 1)
	f.upsert(f.folderOf(other.ID, model.FolderInbox).ID, msg{uid: 1, minutes: 70})

	got, err := f.s.BodiesToFetch(ctx, f.account.ID, minutes(5), minutes(5), 10, nil, 10)
	f.must(err)
	want := []model.MessageID{inbox[3], inbox[2], inbox[1], inbox[0], archive[0], archive[1]}
	if !slices.Equal(got, want) {
		t.Fatalf("bodies to fetch %v, want %v", got, want)
	}
	if got, _ := f.s.BodiesToFetch(ctx, f.account.ID, minutes(5), minutes(5), 10, nil, 2); !slices.Equal(got, want[:2]) {
		t.Fatalf("limited to 2: %v", got)
	}
}

// What every account's bodies held come to, in bytes.
func TestBodyBytesAreEveryBodyHeld(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, msg{uid: 1}, msg{uid: 2}, msg{uid: 3})
	if n, err := f.s.BodyBytes(ctx); err != nil || n != 0 {
		t.Fatalf("no bodies held: %d %v", n, err)
	}
	one := []byte("From: bo@example.org\r\n\r\none\r\n")
	two := []byte("From: bo@example.org\r\n\r\nthe second one\r\n")
	f.must(f.s.SetBody(ctx, ids[0], one, BodyFacts{}))
	other := f.addAccount("Bo", "bo@example.org", 1)
	oid := f.upsert(f.folderOf(other.ID, model.FolderInbox).ID, msg{uid: 1})[0]
	f.must(f.s.SetBody(ctx, oid, two, BodyFacts{}))
	if n, err := f.s.BodyBytes(ctx); err != nil || n != int64(len(one)+len(two)) {
		t.Fatalf("bodies held: %d %v, want %d", n, err, len(one)+len(two))
	}
}

// A mail held in two folders (one email_id) is one body: the other row is its twin until it has one.
func TestBodyTwinsAreTheSameMailElsewhereWithoutABody(t *testing.T) {
	f := newFixture(t)
	inbox := f.upsert(f.inbox.ID, msg{uid: 1, emailID: "gm:1"}, msg{uid: 2})
	archive := f.upsert(f.archive.ID, msg{uid: 1, emailID: "gm:1"}, msg{uid: 2, emailID: "gm:2"})
	trash := f.upsert(f.trash.ID, msg{uid: 1, emailID: "gm:1"})
	f.must(f.s.SetBody(ctx, trash[0], []byte("From: bo@example.org\r\n\r\nheld\r\n"), BodyFacts{}))
	other := f.addAccount("Bo", "bo@example.org", 1)
	f.upsert(f.folderOf(other.ID, model.FolderInbox).ID, msg{uid: 1, emailID: "gm:1"})

	if got, err := f.s.BodyTwins(ctx, inbox[0]); err != nil || !slices.Equal(got, archive[:1]) {
		t.Fatalf("twins %v %v, want %v", got, err, archive[:1])
	}
	if got, err := f.s.BodyTwins(ctx, inbox[1]); err != nil || len(got) != 0 {
		t.Fatalf("a mail without an email id has twins: %v %v", got, err)
	}
}

// A number setting outside its bounds is refused, and what was set stays.
func TestANumberSettingOutOfItsRangeIsRefused(t *testing.T) {
	f := newFixture(t)
	f.must(f.s.SetSyncWindowDays(ctx, 30))
	for _, days := range []int{0, -1, MaxSyncWindowDays + 1} {
		if err := f.s.SetSyncWindowDays(ctx, days); !errors.Is(err, ErrSettingOutOfRange) {
			t.Errorf("%d days: %v", days, err)
		}
	}
	if days, err := f.s.SyncWindowDays(ctx); err != nil || days != 30 {
		t.Errorf("the window after refusals: %d %v", days, err)
	}
	if err := f.s.SetFetchAheadMessageMB(ctx, MaxFetchAheadMessageMB+1); !errors.Is(err, ErrSettingOutOfRange) {
		t.Errorf("a message cap over the limit: %v", err)
	}
	if err := f.s.SetFetchAheadTotalMB(ctx, 0); !errors.Is(err, ErrSettingOutOfRange) {
		t.Errorf("no room at all: %v", err)
	}
}

// withKinds gives the fixture's account a Junk and a Drafts folder beside its own.
func (f *fixture) withKinds() (junk, drafts model.Folder) {
	f.t.Helper()
	folders := standardFolders(f.account.ID)
	folders = append(folders,
		model.Folder{Account: f.account.ID, Path: "Junk", Name: "Junk", Kind: model.FolderJunk, UIDValidity: 1},
		model.Folder{Account: f.account.ID, Path: "Drafts", Name: "Drafts", Kind: model.FolderDrafts, UIDValidity: 1},
		model.Folder{Account: f.account.ID, Path: "Projects", Name: "Projects", Kind: model.FolderOther, UIDValidity: 1})
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, folders))
	return f.folderOf(f.account.ID, model.FolderJunk), f.folderOf(f.account.ID, model.FolderDrafts)
}

// Junk (hostile), Trash and Drafts (held here) are not fetched ahead; the Inbox comes first, then
// Sent, then the other folders.
func TestBodiesToFetchLeaveJunkTrashAndDraftsAndPutSentSecond(t *testing.T) {
	f := newFixture(t)
	junk, drafts := f.withKinds()
	projects := f.folderOf(f.account.ID, model.FolderOther)
	// Only folders kept up to date are fetched ahead; Projects is made one, as an owner can.
	f.must(f.s.SetFolderSyncMode(ctx, projects.ID, ModeKept))
	f.upsert(junk.ID, msg{uid: 1, minutes: 90})
	f.upsert(f.trash.ID, msg{uid: 1, minutes: 90})
	f.upsert(drafts.ID, msg{uid: 1, minutes: 90})
	other := f.upsert(projects.ID, msg{uid: 1, minutes: 80})
	archive := f.upsert(f.archive.ID, msg{uid: 1, minutes: 70})
	sent := f.upsert(f.sent.ID, msg{uid: 1, minutes: 10, read: true})
	inbox := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 5, read: true})
	got, err := f.s.BodiesToFetch(ctx, f.account.ID, minutes(0), minutes(0), 10, nil, 10)
	f.must(err)
	if want := []model.MessageID{inbox[0], sent[0], other[0], archive[0]}; !slices.Equal(got, want) {
		t.Fatalf("bodies to fetch %v, want %v", got, want)
	}
}

// A mail in Trash and in an allowed folder is fetched by the allowed copy; one only in Junk and
// Trash is not fetched at all.
func TestAMailInJunkOrTrashIsFetchedOnlyByACopyElsewhere(t *testing.T) {
	f := newFixture(t)
	junk, _ := f.withKinds()
	f.upsert(f.trash.ID, msg{uid: 1, minutes: 10, emailID: "gm:1"}, msg{uid: 2, minutes: 10, emailID: "gm:2"})
	f.upsert(junk.ID, msg{uid: 1, minutes: 10, emailID: "gm:2"})
	archived := f.upsert(f.archive.ID, msg{uid: 1, minutes: 10, emailID: "gm:1"})
	got, err := f.s.BodiesToFetch(ctx, f.account.ID, minutes(0), minutes(0), 10, nil, 10)
	f.must(err)
	if !slices.Equal(got, archived) {
		t.Fatalf("bodies to fetch %v, want %v", got, archived)
	}
}

// The oldest body held of the accounts named goes first to make room; never one older than asked,
// of another account, of a draft, of mail not sent wherever it is, of a message with a change
// still waiting for its server (by its place or by its id), of a message not numbered on its
// server, or of one opened since spared; the row stays.
func TestTheOldestBodyGoesToMakeRoomAndTheProtectedStay(t *testing.T) {
	f := newFixture(t)
	_, drafts := f.withKinds()
	body := []byte("From: bo@example.org\r\n\r\nheld\r\n")
	keep := func(ids ...model.MessageID) {
		for _, id := range ids {
			f.must(f.s.SetBody(ctx, id, body, BodyFacts{}))
		}
	}
	draft := f.upsert(drafts.ID, msg{uid: 1, minutes: 1})
	changed := f.upsert(f.archive.ID, msg{uid: 1, minutes: 2})
	f.enqueue(model.SetFlagged(changed[0], true))
	renumbered := f.upsert(f.archive.ID, msg{uid: 2, minutes: 3})
	f.enqueue(model.SetFlagged(renumbered[0], true))
	_, err := f.s.db.Exec(`UPDATE pending_action SET source_uid = 0 WHERE json_extract(action, '$.message') = ?`, int64(renumbered[0]))
	f.must(err)
	unsent := f.upsert(f.sent.ID, msg{uid: 1, minutes: 4})
	_, err = f.s.db.Exec(`UPDATE message SET not_sent = 'refused' WHERE id = ?`, int64(unsent[0]))
	f.must(err)
	opened := f.upsert(f.archive.ID, msg{uid: 3, minutes: 5})
	other := f.addAccount("Bo", "bo@example.org", 1)
	hers := f.upsert(f.folderOf(other.ID, model.FolderInbox).ID, msg{uid: 1, minutes: 6})
	inbox := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 7}, msg{uid: 2, minutes: 50})
	keep(draft[0], changed[0], renumbered[0], unsent[0], opened[0], hers[0], inbox[0], inbox[1])
	f.must(f.s.MarkOpened(ctx, []model.MessageID{opened[0]}, minutes(100)))
	spared := minutes(90)
	mine := []model.AccountID{f.account.ID}

	if can, err := f.s.CanDrop(ctx, DropRule{Before: minutes(40), Now: minutes(1000), Accounts: mine, Spared: spared}); err != nil || !can {
		t.Fatalf("nothing to drop: %v %v", can, err)
	}
	freed, ok, err := f.s.DropOldestBody(ctx, DropRule{Before: minutes(40), Now: minutes(1000), Accounts: mine, Except: nil, Spared: spared})
	f.must(err)
	if !ok || freed.Bytes != int64(len(body)) || freed.Spared {
		t.Fatalf("dropped %+v %v", freed, ok)
	}
	if m, ok := f.message(inbox[0]); !ok || m.HasBody || m.Subject == "" {
		t.Fatalf("the oldest body free to go: %+v %v", m, ok)
	}
	if _, ok, err := f.s.DropOldestBody(ctx, DropRule{Before: minutes(40), Now: minutes(1000), Accounts: mine, Except: nil, Spared: spared}); ok || err != nil {
		t.Fatalf("dropped a protected body or a newer one: %v %v", ok, err)
	}
	if can, err := f.s.CanDrop(ctx, DropRule{Before: minutes(40), Now: minutes(1000), Accounts: mine, Spared: spared}); err != nil || can {
		t.Fatalf("something left to drop: %v %v", can, err)
	}
	for _, id := range []model.MessageID{draft[0], changed[0], renumbered[0], unsent[0], opened[0], hers[0], inbox[1]} {
		if m, _ := f.message(id); !m.HasBody {
			t.Errorf("%v lost its body", id)
		}
	}
	// The other account's, named, goes; one opened long enough ago goes too.
	if _, ok, _ := f.s.DropOldestBody(ctx, DropRule{Before: minutes(40), Now: minutes(1000), Accounts: []model.AccountID{other.ID}, Except: nil, Spared: spared}); !ok {
		t.Error("the other account's body did not go")
	}
	if _, ok, _ := f.s.DropOldestBody(ctx, DropRule{Before: minutes(40), Now: minutes(1000), Accounts: mine, Except: nil, Spared: minutes(200)}); !ok {
		t.Error("a body opened before the spared time stayed")
	}
}

// A row not numbered on its server (uid 0) keeps its body.
func TestABodyNotOnTheServerIsNeverDropped(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 1})[0]
	f.must(f.s.SetBody(ctx, id, []byte("From: bo@example.org\r\n\r\nheld\r\n"), BodyFacts{}))
	_, err := f.s.db.Exec(`UPDATE message SET uid = 0 WHERE id = ?`, int64(id))
	f.must(err)
	if _, ok, err := f.s.DropOldestBody(ctx, DropRule{Before: minutes(40), Now: minutes(1000), Accounts: []model.AccountID{f.account.ID}, Except: nil, Spared: minutes(0)}); ok || err != nil {
		t.Fatalf("dropped a body the server has not: %v %v", ok, err)
	}
}

// A message found too large under a cap is not asked for again under it, nor under a smaller one;
// a larger cap asks for it again.
func TestAMessageTooLargeIsLeftOutUntilTheCapRises(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 10}, msg{uid: 2, minutes: 5})
	f.must(f.s.MarkTooLarge(ctx, ids[0], 10))
	for cap, want := range map[int][]model.MessageID{5: ids[1:], 10: ids[1:], 25: ids} {
		got, err := f.s.BodiesToFetch(ctx, f.account.ID, minutes(0), minutes(0), cap, nil, 10)
		f.must(err)
		if !slices.Equal(got, want) {
			t.Errorf("under %d MB: %v, want %v", cap, got, want)
		}
	}
}

// A body dated after now is no older than anything: it goes first when room is made (a date
// ahead of now is not to be trusted, and would hold its room for ever).
func TestABodyDatedAfterNowGoesFirst(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 5000}, msg{uid: 2, minutes: 10})
	for _, id := range ids {
		f.must(f.s.SetBody(ctx, id, []byte("From: bo@example.org\r\n\r\nheld\r\n"), BodyFacts{}))
	}
	if _, ok, err := f.s.DropOldestBody(ctx, DropRule{Before: minutes(20), Now: minutes(100), Accounts: []model.AccountID{f.account.ID}, Except: nil, Spared: minutes(0)}); !ok || err != nil {
		t.Fatalf("nothing dropped: %v", err)
	}
	if m, _ := f.message(ids[0]); m.HasBody {
		t.Error("the body dated after now stayed")
	}
	if m, _ := f.message(ids[1]); !m.HasBody {
		t.Error("an older body went before the one dated after now")
	}
}

// A folder left out is left out of what is fetched ahead.
func TestBodiesToFetchLeaveOutTheFoldersNamed(t *testing.T) {
	f := newFixture(t)
	inbox := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 10})
	f.upsert(f.archive.ID, msg{uid: 1, minutes: 20})
	got, err := f.s.BodiesToFetch(ctx, f.account.ID, minutes(0), minutes(0), 10, []model.FolderID{f.archive.ID}, 10)
	f.must(err)
	if !slices.Equal(got, inbox) {
		t.Fatalf("bodies to fetch %v, want %v", got, inbox)
	}
}

// A message found unfit to fetch ahead is left out until its mark runs out, or until the owner
// changes how mail is fetched ahead.
func TestAnUnfitMarkRunsOutAndASettingClearsIt(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 10})[0]
	fetchable := func(now time.Time) bool {
		got, err := f.s.BodiesToFetch(ctx, f.account.ID, minutes(0), now, 10, nil, 10)
		f.must(err)
		return slices.Contains(got, id)
	}
	f.must(f.s.MarkUnfitAhead(ctx, id, minutes(100)))
	if fetchable(minutes(50)) {
		t.Fatal("asked for while marked")
	}
	if !fetchable(minutes(150)) {
		t.Fatal("still left out after its mark ran out")
	}
	f.must(f.s.SetFetchAheadMessageMB(ctx, 25))
	if !fetchable(minutes(50)) {
		t.Fatal("a setting changed kept the mark")
	}
}

// Messages read are marked opened in one go.
func TestMessagesReadAreMarkedOpenedTogether(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 1}, msg{uid: 2, minutes: 2})
	for _, id := range ids {
		f.must(f.s.SetBody(ctx, id, []byte("From: bo@example.org\r\n\r\nheld\r\n"), BodyFacts{}))
	}
	f.must(f.s.MarkOpened(ctx, ids, minutes(100)))
	if _, ok, err := f.s.DropOldestBody(ctx, DropRule{Before: minutes(40), Now: minutes(1000), Accounts: []model.AccountID{f.account.ID}, Except: nil, Spared: minutes(90)}); ok || err != nil {
		t.Fatalf("a message read made room: %v %v", ok, err)
	}
}

// The bodies not to drop (what a pass kept) make no room either: nothing to drop is said so.
func TestBodiesNotToDropMakeNoRoom(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 10})
	f.must(f.s.SetBody(ctx, ids[0], []byte("From: bo@example.org\r\n\r\nheld\r\n"), BodyFacts{}))
	rule := DropRule{Before: minutes(40), Now: minutes(100), Accounts: []model.AccountID{f.account.ID}, Except: ids, Spared: minutes(0)}
	if can, err := f.s.CanDrop(ctx, rule); err != nil || can {
		t.Fatalf("room from a body not to drop: %v %v", can, err)
	}
	if _, ok, err := f.s.DropOldestBody(ctx, rule); ok || err != nil {
		t.Fatalf("dropped a body not to drop: %v %v", ok, err)
	}
}

// A body dated less than a day ahead counts as dated now: it is neither the first to go nor
// gone for mail of now; one dated further ahead goes first.
func TestABodyDatedLessThanADayAheadCountsAsNow(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 100 + 20*60}, msg{uid: 2, minutes: 10})
	for _, id := range ids {
		f.must(f.s.SetBody(ctx, id, []byte("From: bo@example.org\r\n\r\nheld\r\n"), BodyFacts{}))
	}
	rule := DropRule{Before: minutes(99), Now: minutes(100), Accounts: []model.AccountID{f.account.ID}, Spared: minutes(0)}
	if _, ok, err := f.s.DropOldestBody(ctx, rule); !ok || err != nil {
		t.Fatalf("nothing dropped: %v", err)
	}
	if m, _ := f.message(ids[0]); !m.HasBody {
		t.Error("the body twenty hours ahead went first")
	}
	if _, ok, _ := f.s.DropOldestBody(ctx, rule); ok {
		t.Error("the body twenty hours ahead went for mail of now")
	}
}

// Bodies spared for being opened go too, opened longest ago first, once they alone come to the
// total (SparedFull, from SparedBytes).
func TestSparedBodiesGoOnceTheyAloneComeToTheTotal(t *testing.T) {
	f := newFixture(t)
	body := []byte("From: bo@example.org\r\n\r\nheld\r\n")
	ids := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 10}, msg{uid: 2, minutes: 20})
	for _, id := range ids {
		f.must(f.s.SetBody(ctx, id, body, BodyFacts{}))
	}
	f.must(f.s.MarkOpened(ctx, ids[1:], minutes(95)))
	f.must(f.s.MarkOpened(ctx, ids[:1], minutes(99)))
	rule := DropRule{Before: minutes(50), Now: minutes(100), Accounts: []model.AccountID{f.account.ID}, Spared: minutes(90)}
	if n, err := f.s.SparedBytes(ctx, minutes(90)); err != nil || n != int64(2*len(body)) {
		t.Fatalf("spared %d %v", n, err)
	}
	if _, ok, err := f.s.DropOldestBody(ctx, rule); ok || err != nil {
		t.Fatalf("a spared body went under the total: %v %v", ok, err)
	}
	rule.SparedFull = true
	if can, err := f.s.CanDrop(ctx, rule); err != nil || !can {
		t.Fatalf("spared bodies at the total make no room: %v %v", can, err)
	}
	if d, ok, err := f.s.DropOldestBody(ctx, rule); !ok || err != nil || !d.Spared {
		t.Fatalf("no spared body went at the total: %v %+v %v", ok, d, err)
	}
	if m, _ := f.message(ids[1]); m.HasBody {
		t.Error("the body read longest ago stayed")
	}
}

// A setting set to what it is clears nothing; set to another value, it lets unfit mail be tried again.
func TestASettingSetToItsValueClearsNoMark(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 10})[0]
	f.must(f.s.SetFetchAheadMessageMB(ctx, 25))
	f.must(f.s.MarkUnfitAhead(ctx, id, minutes(1000)))
	fetchable := func() bool {
		got, err := f.s.BodiesToFetch(ctx, f.account.ID, minutes(0), minutes(50), 25, nil, 10)
		f.must(err)
		return slices.Contains(got, id)
	}
	f.must(f.s.SetFetchAheadMessageMB(ctx, 25))
	if fetchable() {
		t.Fatal("setting the same value cleared the mark")
	}
	f.must(f.s.SetFetchAheadMessageMB(ctx, 50))
	if !fetchable() {
		t.Fatal("another value kept the mark")
	}
}

// A body let go of to make room is not fetched ahead again (it comes when opened) until a setting
// of fetching ahead changes; kept again, it is fetched ahead as any.
func TestABodyLetGoOfIsNotFetchedAheadAgain(t *testing.T) {
	f := newFixture(t)
	id := f.upsert(f.inbox.ID, msg{uid: 1, minutes: 10})[0]
	f.must(f.s.SetBody(ctx, id, []byte("From: bo@example.org\r\n\r\nheld\r\n"), BodyFacts{}))
	rule := DropRule{Before: minutes(40), Now: minutes(100), Accounts: []model.AccountID{f.account.ID}, Spared: minutes(0)}
	if _, ok, err := f.s.DropOldestBody(ctx, rule); !ok || err != nil {
		t.Fatalf("nothing dropped: %v", err)
	}
	fetchable := func() bool {
		got, err := f.s.BodiesToFetch(ctx, f.account.ID, minutes(0), minutes(100), 10, nil, 10)
		f.must(err)
		return slices.Contains(got, id)
	}
	if fetchable() {
		t.Fatal("a body let go of is fetched ahead again")
	}
	f.must(f.s.SetFetchAheadTotalMB(ctx, 4096))
	if !fetchable() {
		t.Fatal("a setting changed kept it from being fetched ahead")
	}
}
