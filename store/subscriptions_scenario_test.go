// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"slices"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// Calendar subscriptions, the search of events and contacts, and the people of an account.
func TestSubscriptionsAndOtherSearch(t *testing.T) {
	f := newCalFixture(t, false)
	c := &contactFixture{fixture: f.fixture}
	f.account.CardDAV = "https://dav.example.org/"
	f.must(f.s.SaveAccount(ctx, f.account))
	f.must(f.s.ReplaceAddressBooks(ctx, f.account.ID, []BookListing{{Href: "/book/", Name: "Contacts"}}))
	books, err := f.s.AddressBooks(ctx, f.account.ID)
	f.must(err)
	c.book = books[0]

	if !t.Run("a subscription is added, listed, changed and removed with its events; accounts' changes leave it", func(t *testing.T) {
		cal := addSubscription(f.fixture, "Work")
		subs := subscriptions(f.fixture)
		if len(subs) != 1 || subs[0].Calendar.ID != cal || !subs[0].Calendar.IsReadOnly || subs[0].Calendar.AccountID != "" || subs[0].FetchedAt != nil {
			t.Fatalf("subscriptions %+v", subs)
		}
		if own, _ := f.s.Calendars(ctx, f.account.ID); slices.ContainsFunc(own, func(c model.CalendarInfo) bool { return c.ID == cal }) {
			t.Fatal("a subscription is among an account's calendars")
		}
		putFeedEvent(f.fixture, cal)
		f.must(f.s.UpdateSubscription(ctx, cal, "Jobb", 0x2E9E6B))
		if s := subscriptions(f.fixture)[0]; s.Calendar.Name != "Jobb" || s.Calendar.Color != 0x2E9E6B {
			t.Fatalf("subscription %+v", s)
		}
		v := SubscriptionValidators{ETag: `"a"`, LastModified: "x", BodyHash: "h"}
		f.must(f.s.SetSubscriptionFailure(ctx, cal, model.FailureUnreachable, subNow))
		f.must(f.s.SetSubscriptionFetched(ctx, cal, subNow, v))
		if s := subscriptions(f.fixture)[0]; s.Failure != "" || s.FetchedAt == nil {
			t.Fatalf("a fetch kept the failure: %+v", s)
		}
		f.must(f.s.SetSubscriptionFailure(ctx, cal, model.FailureUnpublished, subNow))
		if got, _ := f.s.SubscriptionValidators(ctx, cal); got != v {
			t.Fatal("the validators changed with a failure")
		}
		f.must(f.s.ClearCalendars(ctx, f.account.ID))
		if len(subscriptions(f.fixture)) != 1 || len(feedEvents(f.fixture)) != 1 {
			t.Fatal("clearing an account's calendars took the subscription")
		}
		if _, ok, err := f.s.RemoveSubscription(ctx, cal); err != nil || !ok || len(subscriptions(f.fixture)) != 0 || len(feedEvents(f.fixture)) != 0 {
			t.Fatalf("removed %v %v", ok, err)
		}
		if _, ok, _ := f.s.RemoveSubscription(ctx, cal); ok {
			t.Fatal("removed twice")
		}
		f.must(f.s.ReplaceCalendars(ctx, f.account.ID, []CalendarListing{{Href: "/cal/work/", Name: "Work"}}))
		cals, _ := f.s.Calendars(ctx, f.account.ID)
		f.cal = cals[0]
	}) {
		return
	}

	if !t.Run("events and contacts are found by words, paged and in order", func(t *testing.T) {
		d := searched("Presidieberedning", utc(2027, 1, 5, 9))
		d.Place, d.Notes, d.Attendees = "Rådhuset", "budget", []model.Attendee{{Email: "bea@example.org", Name: "Bea Berg"}}
		addSearched(f, "a", d, nil)
		addSearched(f, "b", searched("Lunch", utc(2027, 1, 6, 12)), nil)
		addSearched(f, "daily", searched("Standup", utc(2026, 10, 2, 9)), &model.RecurrenceRule{Freq: model.Daily, Interval: 1})
		addSearched(f, "retro", searched("Standup retro", utc(2027, 3, 20, 9)), nil)
		for _, word := range []string{"presid", "RÅDHUS", "budg", "bea@example"} {
			if got := f.searchTitles(word); !slices.Equal(got, []string{"Presidieberedning"}) {
				t.Fatalf("%q: %v", word, got)
			}
		}
		if got := f.searchTitles("standup"); !slices.Equal(got, []string{"Standup", "Standup retro"}) {
			t.Fatalf("a daily series crowds out another event: %v", got)
		}
		c.remote("/book/t.vcf", model.ContactDetails{GivenName: "Therese", FamilyName: "Persson", Organization: "Stampen",
			Emails: []model.Labeled{{Label: "work", Value: "therese@example.org"}}, Phones: []model.Labeled{{Label: "cell", Value: "+46 70-123 45 67"}}}, "")
		c.remote("/book/o.vcf", person("Olle", "Berg"), "")
		for _, text := range []string{"pers", "stamp", "therese@", "70-123"} {
			found, err := f.s.SearchContacts(ctx, text, nil, 0, 10)
			f.must(err)
			if got := contactNames(found); !slices.Equal(got, []string{"Therese Persson"}) {
				t.Fatalf("%q: %v", text, got)
			}
		}
		page, err := f.s.SearchContacts(ctx, "e", nil, 0, 1)
		f.must(err)
		if len(page) != 1 {
			t.Fatalf("a page of contacts: %d", len(page))
		}
		f.must(f.s.DeleteContact(ctx, c.contacts("Berg")[0].ID))
		if found, _ := f.s.SearchContacts(ctx, "olle", nil, 0, 10); len(found) != 0 {
			t.Fatal("a contact with a queued delete is found")
		}
	}) {
		return
	}

	t.Run("the people of each account are its own, and across accounts they merge by address", func(t *testing.T) {
		p := newPeopleFixture(t)
		p.from(t, p.a, "ann@example.org")
		p.to(t, p.a, "cid@example.org")
		p.from(t, p.b, "bo@example.org")
		_, err := p.s.db.ExecContext(ctx, `UPDATE store_fill SET cleared = 0, at = 0, done = 0 WHERE step = ?`, fillPeopleAccount)
		f.must(err)
		f.must(p.s.RunUpkeep(ctx, UpkeepOptions{}))
		if got := p.people(t, p.a); !slices.Equal(got, []string{"ann@example.org", "cid@example.org"}) {
			t.Fatalf("A's people %v", got)
		}
		p.from(t, p.b, "ann@example.org")
		if got := p.people(t, p.b); !slices.Equal(got, []string{"ann@example.org", "bo@example.org"}) {
			t.Fatalf("B's people %v after mail from Ann", got)
		}
		if got := p.people(t, p.a); !slices.Equal(got, []string{"ann@example.org", "cid@example.org"}) {
			t.Fatalf("A's people %v changed by B's mail", got)
		}
		all, err := p.s.People(ctx, 50)
		f.must(err)
		var emails []string
		for _, one := range all {
			emails = append(emails, one.Address.Email)
		}
		slices.Sort(emails)
		if want := []string{"ann@example.org", "bo@example.org", "cid@example.org"}; !slices.Equal(emails, want) {
			t.Fatalf("everyone's people %v, want %v merged by address", emails, want)
		}
	})
}
