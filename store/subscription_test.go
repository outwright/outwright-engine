// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

var (
	subNow    = time.Unix(1_793_966_400, 0).UTC()
	subWindow = Window{From: subNow.Add(-30 * 24 * time.Hour), To: subNow.Add(60 * 24 * time.Hour), Zone: time.UTC}
)

func addSubscription(f *fixture, name string) model.CalendarID {
	f.t.Helper()
	id, err := f.s.AddSubscription(ctx, fmt.Sprintf("key-%s-%d", name, time.Now().UnixNano()), "outlook.example.org", name, nil)
	f.must(err)
	return id
}

func putFeedEvent(f *fixture, cal model.CalendarID) {
	f.t.Helper()
	d := model.EventDetails{Title: "Review", Start: model.UTCTime(subNow.Add(24 * time.Hour)), End: model.UTCTime(subNow.Add(25 * time.Hour))}
	_, err := f.s.UpsertRemoteEvent(ctx, RemoteEvent{Calendar: cal, Href: "uid:e1", ETag: "x", ICS: []byte("BEGIN:VCALENDAR"), Series: single("e1", d)}, subWindow)
	f.must(err)
}

func feedEvents(f *fixture) []model.CalendarEvent {
	f.t.Helper()
	found, err := f.s.Occurrences(ctx, subWindow.From, subWindow.To, nil)
	f.must(err)
	return found
}

func subscriptions(f *fixture) []model.CalendarSubscription {
	f.t.Helper()
	subs, err := f.s.Subscriptions(ctx)
	f.must(err)
	return subs
}

func TestASubscriptionIsAddedAndListed(t *testing.T) {
	f := newFixture(t)
	cal := addSubscription(f, "Work")
	subs := subscriptions(f)
	if len(subs) != 1 {
		t.Fatalf("%d subscriptions", len(subs))
	}
	s := subs[0]
	if s.Calendar.ID != cal || s.Host != "outlook.example.org" || !s.Calendar.IsReadOnly || s.Calendar.AccountID != "" || s.FetchedAt != nil || s.Failure != "" {
		t.Fatalf("subscription %+v", s)
	}
	if own, _ := f.s.Calendars(ctx, f.account.ID); slices.ContainsFunc(own, func(c model.CalendarInfo) bool { return c.ID == cal }) {
		t.Fatal("an account's calendar")
	}
	if all, _ := f.s.AllCalendars(ctx); !slices.ContainsFunc(all, func(c model.CalendarInfo) bool { return c.ID == cal }) {
		t.Fatal("not among all calendars")
	}
}

func TestReplacingAndClearingAnAccountsCalendarsKeepsSubscriptions(t *testing.T) {
	f := newFixture(t)
	cal := addSubscription(f, "Work")
	putFeedEvent(f, cal)
	f.must(f.s.ReplaceCalendars(ctx, f.account.ID, nil))
	f.must(f.s.ClearCalendars(ctx, f.account.ID))
	if len(subscriptions(f)) != 1 || len(feedEvents(f)) != 1 {
		t.Fatal("the subscription went")
	}
}

func TestASubscriptionsFetchAndFailureAreKept(t *testing.T) {
	f := newFixture(t)
	cal := addSubscription(f, "Work")
	v := SubscriptionValidators{ETag: `"a"`, LastModified: "x", BodyHash: "h"}
	f.must(f.s.SetSubscriptionFailure(ctx, cal, model.FailureUnreachable, subNow))
	f.must(f.s.SetSubscriptionFetched(ctx, cal, subNow, v))
	s := subscriptions(f)[0]
	if s.Failure != "" || s.FetchedAt == nil || !s.FetchedAt.Equal(subNow) {
		t.Fatalf("subscription %+v", s)
	}
	if got, _ := f.s.SubscriptionValidators(ctx, cal); got != v {
		t.Fatalf("validators %+v", got)
	}
	f.must(f.s.SetSubscriptionFailure(ctx, cal, model.FailureUnpublished, subNow.Add(time.Minute)))
	if s := subscriptions(f)[0]; s.Failure != model.FailureUnpublished {
		t.Fatalf("failure %q", s.Failure)
	}
	if got, _ := f.s.SubscriptionValidators(ctx, cal); got != v {
		t.Fatal("the validators changed with a failure")
	}
	_, err := f.s.db.ExecContext(ctx, `UPDATE calendar_subscription SET failure = 'nonsense'`)
	f.must(err)
	if s := subscriptions(f)[0]; s.Failure != model.FailureServer {
		t.Fatalf("unknown failure read as %q", s.Failure)
	}
}

func TestASubscriptionIsRenamedAndRecoloured(t *testing.T) {
	f := newFixture(t)
	cal := addSubscription(f, "Work")
	f.must(f.s.UpdateSubscription(ctx, cal, "Jobb", 0x2E9E6B))
	if s := subscriptions(f)[0]; s.Calendar.Name != "Jobb" || s.Calendar.Color != 0x2E9E6B {
		t.Fatalf("subscription %+v", s)
	}
	expectError(t, f.s.UpdateSubscription(ctx, 999, "X", 0), ErrNoSuchCalendar)
}

func TestRemovingASubscriptionDropsItsEvents(t *testing.T) {
	f := newFixture(t)
	cal, err := f.s.AddSubscription(ctx, "the-key", "h", "Work", nil)
	f.must(err)
	putFeedEvent(f, cal)
	key, ok, err := f.s.RemoveSubscription(ctx, cal)
	f.must(err)
	if !ok || key != "the-key" || len(subscriptions(f)) != 0 || len(feedEvents(f)) != 0 {
		t.Fatalf("removed %q %v", key, ok)
	}
	if _, ok, _ := f.s.RemoveSubscription(ctx, cal); ok {
		t.Fatal("removed twice")
	}
}

func TestRemovingAnAccountKeepsSubscriptions(t *testing.T) {
	f := newFixture(t)
	cal := addSubscription(f, "Work")
	putFeedEvent(f, cal)
	f.must(f.s.RemoveAccount(ctx, f.account.ID))
	if subs := subscriptions(f); len(subs) != 1 || subs[0].Calendar.ID != cal || len(feedEvents(f)) != 1 {
		t.Fatal("the subscription went with the account")
	}
}

func TestASubscriptionIsNeverTheDefaultCalendar(t *testing.T) {
	f := newFixture(t)
	addSubscription(f, "Work")
	if _, ok, _ := f.s.DefaultCalendar(ctx); ok {
		t.Fatal("a default")
	}
}

func TestAsManySubscriptionsAsTheOwnerWants(t *testing.T) {
	f := newFixture(t)
	for i := range 120 {
		addSubscription(f, fmt.Sprintf("c%d", i))
	}
	if n := len(subscriptions(f)); n != 120 {
		t.Fatalf("%d", n)
	}
}

func TestASubscriptionsEventIsNoOnesToChange(t *testing.T) {
	f := newFixture(t)
	f.account.CalDAV = "https://dav.example.org/"
	f.must(f.s.SaveAccount(ctx, f.account))
	cal := addSubscription(f, "Work")
	putFeedEvent(f, cal)
	e := feedEvents(f)[0]
	if e.IsEditable || e.AccountID != "" {
		t.Fatalf("event %+v", e)
	}
	expectError(t, f.s.DeleteEvent(ctx, e.ID, wholeEvent), ErrNoCalDAV)
	_, err := f.s.CreateEvent(ctx, meeting(""), nil, cal)
	expectError(t, err, ErrNoSuchCalendar)
}

// junkFixture is an account with an Inbox, Junk, Trash and Archive.
func junkFixture(t *testing.T) *fixture {
	f := newFixture(t)
	folders := append(standardFolders(f.account.ID), model.Folder{Account: f.account.ID, Path: "Junk", Name: "Junk", Kind: model.FolderJunk, UIDValidity: 1})
	f.must(f.s.ReplaceFolders(ctx, f.account.ID, folders))
	return f
}

// refusedInvitation is an invitation mail with its body in folder that the intake refused.
func refusedInvitation(f *fixture, folder model.FolderID, uid uint32, method model.InvitationMethod, applied bool) model.MessageID {
	f.t.Helper()
	row := msg{uid: uid}.row()
	row.IsInvitation = true
	ids, err := f.s.UpsertMessages(ctx, folder, []model.MessageRow{row})
	f.must(err)
	f.must(f.s.SetBody(ctx, ids[0], []byte("BEGIN:VCALENDAR"), BodyFacts{}))
	f.must(f.s.RecordInvitation(ctx, InvitationRecord{Message: ids[0], Method: method, UID: fmt.Sprintf("u%d", uid), Applied: applied}))
	return ids[0]
}

func awaiting(f *fixture, waitingForCalendars bool) []model.MessageID {
	f.t.Helper()
	got, err := f.s.InvitationsAwaitingIntake(ctx, f.account.ID, 10, waitingForCalendars)
	f.must(err)
	slices.Sort(got)
	return got
}

// TestAnInvitationLeavingJunkIsTakenAgain: Junk refuses an invitation; out of Junk it is an
// invitation like any other.
func TestAnInvitationLeavingJunkIsTakenAgain(t *testing.T) {
	f := junkFixture(t)
	junk := f.folderOf(f.account.ID, model.FolderJunk).ID
	toInbox := refusedInvitation(f, junk, 1, model.MethodRequest, false)
	toArchive := refusedInvitation(f, junk, 2, model.MethodRequest, false)
	f.enqueue(model.Move(toInbox, model.FolderInbox))
	f.enqueue(model.MoveTo(toArchive, f.archive.ID))
	for _, id := range []model.MessageID{toInbox, toArchive} {
		if rec, _ := f.s.IsInvitationRecorded(ctx, id); rec || !slices.Contains(awaiting(f, true), id) {
			t.Fatalf("%d is not taken again", id)
		}
	}
}

// TestWhatWaitsForTheCalendarsIsLeftOutWhenAsked: after a move only what has no record is taken;
// what waits for the account's calendars waits for the next calendar sync.
func TestWhatWaitsForTheCalendarsIsLeftOutWhenAsked(t *testing.T) {
	f := junkFixture(t)
	freed := refusedInvitation(f, f.folderOf(f.account.ID, model.FolderJunk).ID, 1, model.MethodRequest, false)
	f.enqueue(model.Move(freed, model.FolderInbox))
	waiting := refusedInvitation(f, f.inbox.ID, 2, model.MethodRequest, false)
	f.must(f.s.RecordInvitation(ctx, InvitationRecord{Message: waiting, Method: model.MethodRequest, UID: "u2", AwaitingCalendar: true}))
	if got := awaiting(f, true); !slices.Equal(got, []model.MessageID{freed, waiting}) {
		t.Fatalf("awaiting %v", got)
	}
	if got := awaiting(f, false); !slices.Equal(got, []model.MessageID{freed}) {
		t.Fatalf("without the waiting %v", got)
	}
}

// TestOtherMovesKeepWhatTheIntakeDecided: only leaving Junk for a folder that is read takes it
// again.
func TestOtherMovesKeepWhatTheIntakeDecided(t *testing.T) {
	f := junkFixture(t)
	trashed := refusedInvitation(f, f.folderOf(f.account.ID, model.FolderJunk).ID, 1, model.MethodRequest, false)
	archived := refusedInvitation(f, f.inbox.ID, 2, model.MethodRequest, false)
	f.enqueue(model.Move(trashed, model.FolderTrash))
	f.enqueue(model.Move(archived, model.FolderArchive))
	for _, id := range []model.MessageID{trashed, archived} {
		rec, _ := f.s.IsInvitationRecorded(ctx, id)
		s, ok, _ := f.s.Invitation(ctx, id)
		if !rec || !ok || s.WasApplied {
			t.Fatalf("%d: recorded %v state %+v", id, rec, s)
		}
	}
}

func TestAnAppliedInvitationLeavingJunkKeepsItsRecord(t *testing.T) {
	f := junkFixture(t)
	applied := refusedInvitation(f, f.folderOf(f.account.ID, model.FolderJunk).ID, 1, model.MethodRequest, true)
	f.enqueue(model.Move(applied, model.FolderInbox))
	if rec, _ := f.s.IsInvitationRecorded(ctx, applied); !rec {
		t.Fatal("an applied invitation is taken again")
	}
}

func TestInvitationsWithoutBodyAreTheFoldersNumberedOnes(t *testing.T) {
	f := newFixture(t)
	rows := []model.MessageRow{msg{uid: 1}.row(), msg{uid: 2}.row(), msg{uid: 3}.row()}
	rows[0].IsInvitation, rows[1].IsInvitation = true, true
	ids, err := f.s.UpsertMessages(ctx, f.inbox.ID, rows)
	f.must(err)
	f.must(f.s.SetBody(ctx, ids[1], []byte("x"), BodyFacts{}))
	got, err := f.s.InvitationsWithoutBody(ctx, f.inbox.ID, 10)
	f.must(err)
	if !slices.Equal(got, ids[:1]) {
		t.Fatalf("without body %v", got)
	}
}

// searchFixture is a calendar fixture with a wider window, now inside it.
var (
	searchNow    = utc(2027, 1, 1, 12)
	searchWindow = Window{From: utc(2026, 10, 1, 0), To: utc(2027, 4, 1, 0), Zone: time.UTC}
)

func addSearched(f *calFixture, uid string, d model.EventDetails, rule *model.RecurrenceRule) {
	f.t.Helper()
	f.remoteIn(f.cal.ID, "/cal/work/"+uid+".ics", model.EventSeries{UID: uid, Base: &d, Rule: rule}, "", searchWindow)
}

func searched(title string, start time.Time) model.EventDetails {
	return model.EventDetails{Title: title, Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour))}
}

func (f *calFixture) searchTitles(text string) []string {
	f.t.Helper()
	found, err := f.s.SearchEvents(ctx, text, searchNow, 10)
	f.must(err)
	return titles(found)
}

func TestAnEventIsFoundByTitlePlaceNotesAndAttendee(t *testing.T) {
	f := newCalFixture(t, false)
	d := searched("Presidieberedning", utc(2027, 1, 5, 9))
	d.Place, d.Notes, d.Attendees = "Rådhuset", "budget", []model.Attendee{{Email: "bea@example.org", Name: "Bea Berg"}}
	addSearched(f, "a", d, nil)
	addSearched(f, "b", searched("Lunch", utc(2027, 1, 6, 12)), nil)
	for _, word := range []string{"presid", "radhus", "RÅDHUS", "budg", "bea", "berg", "bea@example"} {
		if got := f.searchTitles(word); !slices.Equal(got, []string{"Presidieberedning"}) {
			t.Fatalf("%q: %v", word, got)
		}
	}
	if len(f.searchTitles("beredning")) != 0 || len(f.searchTitles("presid lunch")) != 0 {
		t.Fatal("found by a word's middle, or by words of two events")
	}
}

func TestAWeeklySeriesIsOneRowAtItsNextOccurrence(t *testing.T) {
	f := newCalFixture(t, false)
	addSearched(f, "w", searched("Veckomöte", utc(2026, 11, 2, 9)), &model.RecurrenceRule{Freq: model.Weekly, Interval: 1})
	found, err := f.s.SearchEvents(ctx, "veckomöte", searchNow, 10)
	f.must(err)
	if len(found) != 1 || !found[0].Occurrence.Start.After(searchNow) || found[0].Occurrence.Start.Sub(searchNow) >= 7*24*time.Hour {
		t.Fatalf("found %+v", found)
	}
}

func TestUpcomingEventsComeFirstThenThePastNewestFirst(t *testing.T) {
	f := newCalFixture(t, false)
	for _, e := range []struct {
		uid  string
		days float64
	}{{"m2", -2}, {"m1", -1}, {"p3", 3}, {"p1", 1}} {
		addSearched(f, e.uid, searched("Möte "+e.uid, searchNow.Add(time.Duration(e.days*24)*time.Hour)), nil)
	}
	if got := f.searchTitles("möte"); !slices.Equal(got, []string{"Möte p1", "Möte p3", "Möte m1", "Möte m2"}) {
		t.Fatalf("order %v", got)
	}
	if found, _ := f.s.SearchEvents(ctx, "möte", searchNow, 2); len(found) != 2 {
		t.Fatal("limit not kept")
	}
}

func TestADeclinedInvitationIsNotFound(t *testing.T) {
	f := newCalFixture(t, false)
	d := searched("Avböjt", utc(2027, 1, 7, 9))
	d.Organizer, d.Attendees = "boss@example.org", []model.Attendee{{Email: f.account.Email, Response: model.ResponseDeclined}}
	addSearched(f, "d", d, nil)
	if found, _ := f.s.Occurrences(ctx, searchWindow.From, searchWindow.To, nil); len(found) != 0 || len(f.searchTitles("avböjt")) != 0 {
		t.Fatal("found")
	}
}

// TestManyPastOccurrencesDoNotHideUpcomingOnes: many matching series in the past do not crowd out
// the next occurrences and later events.
func TestManyPastOccurrencesDoNotHideUpcomingOnes(t *testing.T) {
	f := newCalFixture(t, false)
	for i := range 60 {
		addSearched(f, fmt.Sprintf("d%d", i), searched(fmt.Sprintf("Möte %d", i), utc(2026, 10, 2, 8)), &model.RecurrenceRule{Freq: model.Daily, Interval: 1})
	}
	addSearched(f, "future", searched("Möte framåt", utc(2027, 3, 1, 9)), nil)
	found, err := f.s.SearchEvents(ctx, "möte", searchNow, 100)
	f.must(err)
	if len(found) != 61 || !slices.Contains(titles(found), "Möte framåt") {
		t.Fatalf("%d found", len(found))
	}
	for _, e := range found {
		if !e.Occurrence.End.After(searchNow) {
			t.Fatalf("a past occurrence: %v", e.Occurrence.End)
		}
	}
}

func contactNames(found []model.Contact) []string {
	var out []string
	for _, c := range found {
		out = append(out, c.Details.Name())
	}
	return out
}

func TestAContactIsFoundByNameOrganisationAddressAndPhone(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/book/t.vcf", model.ContactDetails{GivenName: "Therese", FamilyName: "Persson", Organization: "Stampen",
		Emails: []model.Labeled{{Label: "work", Value: "therese@example.org"}}, Phones: []model.Labeled{{Label: "cell", Value: "+46 70-123 45 67"}}}, "")
	f.remote("/book/o.vcf", person("Olle", "Berg"), "")
	for _, text := range []string{"pers", "THER", "stamp", "therese@", "therese pers", "0701234", "70-123", "070", "12"} {
		found, err := f.s.SearchContacts(ctx, text, nil, 0, 10)
		f.must(err)
		if got := contactNames(found); !slices.Equal(got, []string{"Therese Persson"}) {
			t.Fatalf("%q: %v", text, got)
		}
	}
	for _, text := range []string{"erss", "99"} {
		if found, _ := f.s.SearchContacts(ctx, text, nil, 0, 10); len(found) != 0 {
			t.Fatalf("%q found %v", text, contactNames(found))
		}
	}
}

func TestAContactWithOnlyAnOrganisationIsFound(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/book/k.vcf", model.ContactDetails{Organization: "Kommunen"}, "")
	if found, _ := f.s.SearchContacts(ctx, "kommun", nil, 0, 10); len(found) != 1 || found[0].Details.Organization != "Kommunen" {
		t.Fatalf("found %+v", found)
	}
}

func TestAContactWithAQueuedDeleteIsNotFound(t *testing.T) {
	f := newContactFixture(t)
	f.remote("/book/k.vcf", person("Bo", "Berg"), "")
	f.must(f.s.DeleteContact(ctx, f.contacts("")[0].ID))
	if found, _ := f.s.SearchContacts(ctx, "berg", nil, 0, 10); len(found) != 0 {
		t.Fatal("found")
	}
}

func TestEventAndContactSearchTolerateAnyText(t *testing.T) {
	f := newCalFixture(t, false)
	f.account.CardDAV = "https://dav.example.org/"
	f.must(f.s.SaveAccount(ctx, f.account))
	f.must(f.s.ReplaceAddressBooks(ctx, f.account.ID, []BookListing{{Href: "/book/", Name: "Contacts"}}))
	books, _ := f.s.AddressBooks(ctx, f.account.ID)
	_, err := f.s.UpsertRemoteContact(ctx, RemoteContact{Book: books[0].ID, Href: "/a", ETag: "e",
		Details: model.ContactDetails{GivenName: "Åsa", Phones: []model.Labeled{{Value: "+46 8 123"}}}})
	f.must(err)
	addSearched(f, "a", searched("Möte", utc(2027, 1, 5, 9)), nil)
	specials := []rune{'%', '_', '\\', '"', '*', '\'', ' ', '-', '^', ':', '(', ')', '@', '1', '/'}
	r := rand.New(rand.NewPCG(3, 4))
	for range 500 {
		var b strings.Builder
		for range r.IntN(17) {
			if r.IntN(2) == 0 {
				b.WriteRune(specials[r.IntN(len(specials))])
			} else {
				b.WriteRune(rune(0x20 + r.IntN(0x2FFF-0x20)))
			}
		}
		text := b.String()
		if found, err := f.s.SearchEvents(ctx, text, searchNow, 3); err != nil || len(found) > 3 {
			t.Fatalf("%q: %v %d", text, err, len(found))
		}
		if found, err := f.s.SearchContacts(ctx, text, nil, 0, 3); err != nil || len(found) > 3 {
			t.Fatalf("%q: %v %d", text, err, len(found))
		}
		if _, err := f.s.Contacts(ctx, nil, text); err != nil {
			t.Fatalf("%q: %v", text, err)
		}
	}
}
