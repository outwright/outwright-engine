// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

func (f *fixture) find(q MailSearch, before Cursor, limit int) []model.MessageRow {
	f.t.Helper()
	rows, err := f.s.FindMail(ctx, q, before, limit)
	f.must(err)
	return rows
}

// Every condition of a search must hold; no condition is all mail, newest first.
func TestFindMailAppliesEveryCondition(t *testing.T) {
	f := newFixture(t)
	other := f.addAccount("Bo", "bo@example.net", 1)
	f.upsert(f.inbox.ID,
		msg{uid: 1, subject: "Quarterly report", from: "cfo@example.org", minutes: 1},
		msg{uid: 2, subject: "Lunch", from: "eva@example.org", to: []string{"anna@example.org", "lars@example.org"}, minutes: 2, read: true},
		msg{uid: 3, subject: "Report draft", from: "eva@example.org", minutes: 3, flagged: true},
	)
	f.upsert(f.archive.ID, msg{uid: 4, subject: "Old report", from: "cfo@example.org", minutes: 0})
	f.upsert(f.folderOf(other.ID, model.FolderInbox).ID, msg{uid: 5, subject: "Report elsewhere", minutes: 4})

	yes, no := true, false
	cases := []struct {
		name string
		q    MailSearch
		want []string
	}{
		{"all", MailSearch{}, []string{"Report elsewhere", "Report draft", "Lunch", "Quarterly report", "Old report"}},
		{"text", MailSearch{Text: "report"}, []string{"Report elsewhere", "Report draft", "Quarterly report", "Old report"}},
		{"account", MailSearch{Accounts: []model.AccountID{f.account.ID}, Text: "report"}, []string{"Report draft", "Quarterly report", "Old report"}},
		{"folder", MailSearch{Folders: []model.FolderID{f.archive.ID}}, []string{"Old report"}},
		{"from address", MailSearch{From: []string{"cfo@example.org"}}, []string{"Quarterly report", "Old report"}},
		{"from start of a word", MailSearch{From: []string{"ev"}}, []string{"Report draft", "Lunch"}},
		{"subject", MailSearch{Subject: []string{"report"}, From: []string{"eva"}}, []string{"Report draft"}},
		{"to", MailSearch{To: []string{"LARS@example"}}, []string{"Lunch"}},
		{"unread", MailSearch{Unread: &yes, Accounts: []model.AccountID{f.account.ID}}, []string{"Report draft", "Quarterly report", "Old report"}},
		{"read", MailSearch{Unread: &no}, []string{"Lunch"}},
		{"flagged", MailSearch{Flagged: &yes}, []string{"Report draft"}},
		{"after", MailSearch{After: minutes(2), Accounts: []model.AccountID{f.account.ID}}, []string{"Report draft", "Lunch"}},
		{"before", MailSearch{Before: minutes(1)}, []string{"Old report"}},
		{"nothing matches", MailSearch{Text: "zebra"}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := subjects(f.find(c.q, Cursor{}, 50)); !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// #107: IDs narrows a search to the messages named, every other condition still holding.
func TestFindMailKeepsToTheMessagesNamed(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID,
		msg{uid: 1, subject: "Report one", minutes: 1},
		msg{uid: 2, subject: "Lunch", minutes: 2},
		msg{uid: 3, subject: "Report three", minutes: 3},
	)
	ids := map[string]model.MessageID{}
	for _, r := range f.find(MailSearch{}, Cursor{}, 50) {
		ids[r.Subject] = r.ID
	}
	named := []model.MessageID{ids["Report one"], ids["Lunch"]}
	if got := subjects(f.find(MailSearch{IDs: named, Text: "report"}, Cursor{}, 50)); !slices.Equal(got, []string{"Report one"}) {
		t.Errorf("got %q", got)
	}
}

// Paging from the last row of a page gives the rest, without a gap or a repeat, also when rows
// share a date.
func TestFindMailPagesWithoutGapsOrRepeats(t *testing.T) {
	f := newFixture(t)
	var all []msg
	for i := range 25 {
		all = append(all, msg{uid: uint32(i + 1), minutes: float64(i / 3)})
	}
	f.upsert(f.inbox.ID, all...)
	seen := map[model.MessageID]bool{}
	var before Cursor
	for range 10 {
		page := f.find(MailSearch{}, before, 4)
		if len(page) == 0 {
			break
		}
		for _, r := range page {
			if seen[r.ID] {
				t.Fatalf("%d came twice", r.ID)
			}
			seen[r.ID] = true
		}
		last := page[len(page)-1]
		before = Cursor{Date: last.Date, ID: last.ID}
	}
	if len(seen) != 25 {
		t.Fatalf("%d of 25 came", len(seen))
	}
}

// A thread's first message names it for as long as it is there.
func TestThreadFirstIsTheThreadsOldestID(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, msg{uid: 1, thread: "x", minutes: 5}, msg{uid: 2, thread: "x", minutes: 1}, msg{uid: 3, thread: "y"})
	first, err := f.s.ThreadFirst(ctx, f.account.ID, "x", f.inbox.ID)
	f.must(err)
	if first != ids[0] {
		t.Errorf("first %d, want %d", first, ids[0])
	}
	if _, err := f.s.ThreadFirst(ctx, f.account.ID, "none", f.inbox.ID); err != ErrNoSuchMessage {
		t.Errorf("an unknown thread: %v", err)
	}
}

// ThreadsOf names the threads of the messages given as their wire ids do (each thread's first
// message), each once and in order, leaving out a message that isn't held.
func TestThreadsOfNamesEachThreadByItsFirstMessage(t *testing.T) {
	f := newFixture(t)
	ids := f.upsert(f.inbox.ID, msg{uid: 1, thread: "x"}, msg{uid: 2, thread: "x"}, msg{uid: 3, thread: "y"})
	got, err := f.s.ThreadsOf(ctx, []model.MessageID{ids[2], ids[1], 9999})
	f.must(err)
	if want := []model.MessageID{ids[0], ids[2]}; !slices.Equal(got, want) {
		t.Errorf("threads %v, want %v", got, want)
	}
	if got, err := f.s.ThreadsOf(ctx, nil); err != nil || len(got) != 0 {
		t.Errorf("of none: %v %v", got, err)
	}
}

// A whole address given to from: or to: is that address, in any case, never a part of another
// (bo@example.org is not jbo@example.org nor x.bo@example.org); a name or a part of an address
// still matches as text.
func TestFindMailMatchesAWholeAddressAsTheAddress(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID,
		msg{uid: 1, subject: "From Bo", from: "bo@example.org", minutes: 1},
		msg{uid: 2, subject: "From Jbo", from: "jbo@example.org", minutes: 2},
		msg{uid: 5, subject: "From X Bo", from: "x.bo@example.org", minutes: 5},
		msg{uid: 3, subject: "To Bo", from: "eva@example.org", to: []string{"Bo@Example.org"}, minutes: 3},
		msg{uid: 4, subject: "To Jbo", from: "eva@example.org", to: []string{"jbo@example.org"}, minutes: 4},
	)
	for _, c := range []struct {
		name string
		q    MailSearch
		want []string
	}{
		{"from the address", MailSearch{From: []string{"BO@example.org"}}, []string{"From Bo"}},
		{"to the address", MailSearch{To: []string{"bo@EXAMPLE.org"}}, []string{"To Bo"}},
		{"to a part", MailSearch{To: []string{"bo@"}}, []string{"To Jbo", "To Bo"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := subjects(f.find(c.q, Cursor{}, 50)); !slices.Equal(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// #188: Focused and Other are the Inbox's; mail in another folder (stored Focused unless sorted)
// is neither.
func TestFindMailClassKeepsToTheInbox(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID,
		msg{uid: 1, subject: "Inbox focused", minutes: 1},
		msg{uid: 2, subject: "Inbox other", minutes: 2, class: model.InboxOther},
	)
	f.upsert(f.trash.ID,
		msg{uid: 1, subject: "Trash focused", minutes: 3},
		msg{uid: 2, subject: "Trash other", minutes: 4, class: model.InboxOther},
	)
	for class, want := range map[model.InboxClass][]string{
		model.InboxFocused: {"Inbox focused"},
		model.InboxOther:   {"Inbox other"},
	} {
		if got := subjects(f.find(MailSearch{Class: class}, Cursor{}, 50)); !slices.Equal(got, want) {
			t.Errorf("%s: got %q, want %q", class, got, want)
		}
	}
}

// People is a person's mail by any of their whole addresses, any case: mail from them, to them, or
// either; the same whether the people are filled or the messages are read, and paged without a
// gap or a repeat. A value that is no whole address finds nothing.
func TestFindMailPeopleMatchesAnyAddress(t *testing.T) {
	f := newFixture(t)
	f.upsert(f.inbox.ID,
		msg{uid: 1, subject: "From Bo", from: "bo@example.org", minutes: 1},
		msg{uid: 2, subject: "From Bo at work", from: "Bo.Ek@work.example.org", minutes: 2},
		msg{uid: 3, subject: "From Jbo", from: "jbo@example.org", minutes: 3},
		msg{uid: 4, subject: "To Bo", from: "eva@example.org", to: []string{"anna@example.org", "BO@example.org"}, minutes: 4},
		msg{uid: 5, subject: "To Bo at work", from: "eva@example.org", to: []string{"bo.ek@work.example.org"}, minutes: 5},
		msg{uid: 6, subject: "Nothing of Bo", from: "eva@example.org", minutes: 6},
	)
	bo := []string{"bo@EXAMPLE.org", "bo.ek@work.example.org", "bo@example.org"}
	cases := []struct {
		name string
		q    MailSearch
		want []string
	}{
		{"from", MailSearch{People: bo, PeopleRoles: PersonSender}, []string{"From Bo at work", "From Bo"}},
		{"to", MailSearch{People: bo, PeopleRoles: PersonRecipient}, []string{"To Bo at work", "To Bo"}},
		{"either", MailSearch{People: bo}, []string{"To Bo at work", "To Bo", "From Bo at work", "From Bo"}},
		{"with words", MailSearch{People: bo, Text: "work"}, []string{"To Bo at work", "From Bo at work"}},
		{"no whole address", MailSearch{People: []string{"bo"}}, nil},
	}
	for _, unfilled := range []bool{false, true} {
		if unfilled {
			refill(t, f.s)
		}
		for _, c := range cases {
			if got := subjects(f.find(c.q, Cursor{}, 50)); !slices.Equal(got, c.want) {
				t.Errorf("unfilled %v, %s: got %q, want %q", unfilled, c.name, got, c.want)
			}
			var paged []string
			for _, id := range foundInPages(t, f.s, c.q, 1) {
				row, err := f.s.Message(ctx, id)
				f.must(err)
				paged = append(paged, row.Subject)
			}
			if !slices.Equal(paged, c.want) {
				t.Errorf("unfilled %v, %s in pages of one: %q", unfilled, c.name, paged)
			}
		}
	}
}
