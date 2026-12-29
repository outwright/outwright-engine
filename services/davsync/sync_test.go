// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/httpserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// TestDAVAccountSyncs is the companion the mail coordinator runs, on one account with CalDAV and
// CardDAV beside its mail: what a sync brings in and tells, the reminders it plans, the owner's
// own changes, and what the account's failures are recorded as. Discovery, the layout of days and
// zones, and the offline edit each need an account of their own, made in the step that needs it.
func TestDAVAccountSyncs(t *testing.T) {
	h := newHarness(t)
	s := h.service()
	c := h.coordinator(s, queueAtOnce)
	var friends *url.URL
	told := func() (events, contacts int) {
		cal, con := h.events.told()
		return len(cal), len(con)
	}

	if !t.Run("starting syncs the calendars and plans their reminders; a refresh follows the server's moves and removals, and tells what changed", func(t *testing.T) {
		work := h.caldav.AddCalendar("Work", davserver.Calendar{})
		friends = h.carddav.AddBook("Friends", false)
		h.caldav.PutEvent(eventText("a", "Planning", 2, "", alarm("-PT15M")...), "a", work)
		h.caldav.PutEvent(eventText("b", "No alarm", 3, ""), "b", work)
		h.carddav.PutCard(card("bo", "Bo", "Berg"), "bo", friends)
		h.start(c)
		wait.Until(t, "the reminders planned by the start", func() bool { return slices.Equal(h.reminders(), []string{at(2-0.25) + " Planning"}) })
		wait.Until(t, "the first sync told", func() bool { e, k := told(); return e == 1 && k == 1 })
		h.caldav.PutEvent(eventText("a", "Planning", 3, "", alarm("-PT15M")...), "a", work)
		h.caldav.RemoveEvent("b", work)
		h.caldav.PutEvent(eventText("e", "Extra", 5, ""), "e", work)
		c.RefreshAll(h.ctx)
		if got := h.reminders(); !slices.Equal(got, []string{at(3-0.25) + " Planning"}) {
			t.Fatalf("moved %v", got)
		}
		cal, con := h.events.told()
		id := string(h.account.ID)
		if !slices.Equal(cal, []string{id + " +2 ~0 -0", id + " +1 ~1 -1"}) || !slices.Equal(con, []string{id + " +1 ~0 -0"}) {
			t.Errorf("told %v, %v", cal, con)
		}
		cals, err := h.store.Calendars(h.ctx, h.account.ID)
		h.must(err)
		h.events.mu.Lock()
		named := slices.Clone(h.events.calendars)
		h.events.mu.Unlock()
		if len(cals) != 1 || len(named) != 2 || !slices.Equal(named[0], []model.CalendarID{cals[0].ID}) || !slices.Equal(named[1], []model.CalendarID{cals[0].ID}) {
			t.Errorf("calendars named %v", named)
		}
		h.caldav.RemoveEvent("a", work)
		c.RefreshAll(h.ctx)
		if got := h.reminders(); len(got) != 0 {
			t.Errorf("removed %v", got)
		}
	}) {
		return
	}

	if !t.Run("the owner's changes go to the server without a sync, reschedule their reminders and are told", func(t *testing.T) {
		work := h.calendarNamed("Work")
		h.lunch(work)
		c.Changed(h.account.ID)
		wait.Until(t, "the lunch's reminder", func() bool { return slices.Equal(h.reminders(), []string{at(2-0.25) + " Lunch"}) })
		wait.Until(t, "the lunch sent", func() bool {
			n, err := h.store.PendingEventChangeCount(h.ctx, h.account.ID)
			return err == nil && n == 0
		})
		contacts, err := storedContacts(h.ctx, h.store)
		h.must(err)
		bo := contacts[0]
		edited := bo.Details
		edited.Phones = []model.Labeled{{Label: "cell", Value: "+46 70 000 00 00"}}
		h.must(h.store.UpdateContact(h.ctx, bo.ID, edited))
		c.Changed(h.account.ID)
		wait.Until(t, "the edit on the server", func() bool {
			for _, text := range h.carddav.Cards(friends) {
				if strings.Contains(text, "+46 70 000 00 00") {
					return true
				}
			}
			return false
		})
		// The service's own creates, edits, deletes and answers tell as they are made. From here
		// on the steps call the coordinator themselves: its run, which would send these and tell
		// again, stays paused for the rest of the test.
		h.must(c.Pause(h.ctx))
		before, _ := told()
		start := fixedNow.Add(4 * time.Hour)
		d := model.EventDetails{Title: "Told", Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour))}
		id, err := s.CreateEvent(h.ctx, d, nil, work)
		h.must(err)
		d.Title = "Told again"
		h.must(s.UpdateEvent(h.ctx, id, d, nil, model.EditScope{}))
		h.must(s.DeleteEvent(h.ctx, id, model.EditScope{}))
		cal, _ := h.events.told()
		account := string(h.account.ID)
		if got := cal[before:]; !slices.Equal(got, []string{account + " +1 ~0 -0", account + " +0 ~1 -0", account + " +0 ~1 -0"}) {
			t.Errorf("told %v", got)
		}
		books, err := s.AddressBooks(h.ctx)
		h.must(err)
		_, kBefore := told()
		made, err := s.CreateContact(h.ctx, model.ContactDetails{GivenName: "Told"}, books[0].ID)
		h.must(err)
		h.must(s.UpdateContact(h.ctx, made, model.ContactDetails{GivenName: "Told", FamilyName: "Again"}))
		h.must(s.DeleteContact(h.ctx, made))
		if _, con := h.events.told(); !slices.Equal(con[kBefore:], []string{account + " +1 ~0 -0", account + " +0 ~1 -0", account + " +0 ~1 -0"}) {
			t.Errorf("contacts told %v", con[kBefore:])
		}
		// The owner's change goes before the next group of fetching ahead.
		ownersWrites(h, s, func() {
			start := fixedNow.Add(2 * time.Hour)
			_, err := s.CreateEvent(h.ctx, model.EventDetails{Title: "First", Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour))}, nil, work)
			h.must(err)
		})
		ownersWrites(h, s, func() {
			_, err := s.CreateContact(h.ctx, model.ContactDetails{GivenName: "First"}, books[0].ID)
			h.must(err)
		})
	}) {
		return
	}

	if !t.Run("CalDAV or CardDAV off, or the account over Graph, is left alone", func(t *testing.T) {
		probed := false
		h.accounts.Probe = func(context.Context, *url.URL) (*url.URL, bool, bool) { probed = true; return nil, false, true }
		saved := h.account
		for _, mode := range []string{"off", "graph"} {
			h.account = saved
			if mode == "off" {
				h.account.CalDAVOff, h.account.CardDAVOff = true, true
			} else {
				h.account.CalendarVia, h.account.ContactsVia = model.CalendarViaGraph, model.ContactsViaGraph
			}
			h.must(h.store.SaveAccount(h.ctx, h.account))
			cal, card := len(h.caldav.Requests()), len(h.carddav.Requests())
			c.RefreshAll(h.ctx)
			if probed || len(h.caldav.Requests()) != cal || len(h.carddav.Requests()) != card {
				t.Errorf("%s: probed %v, CalDAV %d, CardDAV %d more", mode, probed, len(h.caldav.Requests())-cal, len(h.carddav.Requests())-card)
			}
		}
		h.account = saved
		h.must(h.store.SaveAccount(h.ctx, saved))
	}) {
		return
	}

	if !t.Run("a failure is recorded for the account by its code, per part; one calendar's failure never holds the others; a refused password holds its part alone", func(t *testing.T) {
		// A refused calendar password is the account's error and a sign-in needed in the journal.
		j := &journal{}
		noting := New(Config{Store: h.store, Accounts: h.accounts, Locks: h.locks, Journal: j, Now: h.clock.Now, Zone: h.clock.Zone})
		t.Cleanup(func() { _ = noting.PauseReminders(context.Background()) })
		h.must(noting.Refresh(h.ctx, h.account))
		h.must(h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret("wrong")))
		h.imap.AcceptPassword("wrong")
		err := noting.Refresh(h.ctx, h.account)
		var se *mail.SyncError
		if !errors.As(err, &se) || se.Kind != mail.KindDAV || se.Code() != "dav.unauthorized" {
			t.Fatalf("got %v", err)
		}
		j.mu.Lock()
		unauthorized := slices.Contains(j.notes, "calendar:dav.unauthorized") && slices.Contains(j.classes, model.FailureSignIn) && slices.Contains(j.notes, "calendar:")
		j.mu.Unlock()
		if !unauthorized {
			t.Errorf("notes %v, classes %v", j.notes, j.classes)
		}
		c.RefreshAll(h.ctx)
		var last *mail.SyncError
		if err := c.LastError(h.account.ID); !errors.As(err, &last) || last.Code() != "dav.unauthorized" {
			t.Errorf("last error %v", err)
		}
		h.must(h.secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret(imapserver.Password)))
		h.imap.AcceptPassword(imapserver.Password)
		c.RefreshAll(h.ctx)

		// Contacts the server refuses are the account's problem in its contacts, also after a mail sync, and turning them off leaves none.
		saved := h.carddav
		h.carddav = davserver.StartCardDAV(t, davserver.Options{Password: "not the account's"})
		h.account.CardDAV = h.carddav.URL("/").String()
		h.must(h.store.SaveAccount(h.ctx, h.account))
		c.RefreshAll(h.ctx)
		if st := standing(t, c, h.account.ID); st.Area != "contacts" || st.Code != "dav.unauthorized" {
			t.Fatalf("standing %+v", st)
		}
		c.RefreshShown(h.ctx, mail.AllInboxes())
		if st := standing(t, c, h.account.ID); st.Area != "contacts" || st.Code != "dav.unauthorized" {
			t.Fatalf("after a mail sync: standing %+v", st)
		}
		h.account.CardDAVOff = true
		h.must(h.store.SaveAccount(h.ctx, h.account))
		h.must(c.AccountsChanged(h.ctx))
		c.RefreshAll(h.ctx)
		if st := standing(t, c, h.account.ID); st.Area != "" || st.Code != "" {
			t.Fatalf("standing %+v after turning the contacts off", st)
		}
		h.account.CardDAVOff = false
		h.carddav = saved
		h.account.CardDAV = h.carddav.URL("/").String()
		h.must(h.store.SaveAccount(h.ctx, h.account))
		h.must(c.AccountsChanged(h.ctx))
		// The sync the account change began sends queued changes too: it ends before the change
		// below is queued, so only noting sends it.
		wait.Returns(t, "the coordinator's sync after the account change", c.Wait)

		// A cancelled sync is no problem; a refused calendar change is in the journal.
		fresh := New(Config{})
		fresh.notePart(model.NewAccountID(), mail.AreaContacts, &mail.SyncError{Kind: mail.KindCancelled})
		if area, code := fresh.Failing(model.NewAccountID()); area != "" || code != "" {
			t.Errorf("failing %q %q", area, code)
		}
		j = &journal{}
		noting = New(Config{Store: h.store, Accounts: h.accounts, Locks: h.locks, Journal: j, Now: h.clock.Now, Zone: h.clock.Zone})
		t.Cleanup(func() { _ = noting.PauseReminders(context.Background()) })
		cal := h.caldav.AddCalendar("Read only soon", davserver.Calendar{})
		h.must(noting.Refresh(h.ctx, h.account))
		h.caldav.MakeReadOnly(cal)
		h.lunch(h.calendarNamed("Read only soon"))
		_ = noting.Changes(h.ctx, h.account)
		j.mu.Lock()
		refused := slices.Contains(j.notes, "calendar:dav.status.403.need-privileges")
		j.mu.Unlock()
		if !refused {
			t.Errorf("notes %v", j.notes)
		}
		// One calendar's failure never holds the others.
		shared := h.caldav.AddCalendar("Shared", davserver.Calendar{})
		h.must(noting.Refresh(h.ctx, h.account))
		h.caldav.PutEvent(eventText("sh", "Shared event", 2, ""), "sh", shared)
		h.caldav.Redirect(shared.Path, "https://elsewhere.example.net/shared/")
		if err := noting.Refresh(h.ctx, h.account); err == nil {
			t.Fatal("the redirected calendar's sync did not fail")
		}
		work := h.caldav.AddCalendar("After", davserver.Calendar{})
		h.caldav.PutEvent(eventText("after", "After", 3, ""), "after", work)
		before := len(h.caldav.Requests())
		_ = noting.Refresh(h.ctx, h.account)
		asked := false
		for _, r := range h.caldav.Requests()[before:] {
			if strings.HasPrefix(r.Path, work.Path) {
				asked = true
			}
		}
		if area, _ := noting.Failing(h.account.ID); !asked || area != "calendar" {
			t.Errorf("the other calendar was asked %v, failing %q", asked, area)
		}
	}) {
		return
	}

	if !t.Run("an account whose addresses are not set is looked up once per process, again after a failed lookup, and never after a settled nothing", func(t *testing.T) {
		var mu sync.Mutex
		var asked []string
		online := false
		d := newHarness(t, options{noCalDAV: true, noCardDAV: true})
		d.caldav.AddCalendar("Work", davserver.Calendar{})
		found := d.caldav.AddCalendar("Home", davserver.Calendar{})
		d.caldav.PutEvent(eventText("a", "Planning", 24, ""), "a", found)
		failedLookup := true
		d.accounts.Probe = func(_ context.Context, u *url.URL) (*url.URL, bool, bool) {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, u.String())
			if failedLookup && !online {
				return nil, false, false
			}
			if u.Hostname() == "127.0.0.1" && strings.HasSuffix(u.Path, "/caldav") {
				return d.caldav.URL("/"), true, true
			}
			return nil, false, true
		}
		dc := d.coordinator(d.service())
		dc.RefreshAll(d.ctx)
		mu.Lock()
		first := len(asked)
		online = true
		mu.Unlock()
		d.clock.wait(time.Minute)
		dc.RefreshAll(d.ctx)
		mu.Lock()
		soon := len(asked) - first
		mu.Unlock()
		if first == 0 || soon != 0 {
			t.Fatalf("asked %d, then %d a minute later", first, soon)
		}
		d.clock.wait(4 * time.Minute)
		dc.RefreshAll(d.ctx)
		mu.Lock()
		later := len(asked) - first
		mu.Unlock()
		saved, err := d.store.Account(d.ctx, d.account.ID)
		d.must(err)
		if later == 0 || saved.CalDAV != d.caldav.URL("/").String() || saved.CardDAV != "" || len(d.all()) != 1 {
			t.Fatalf("not asked again five minutes later (%d), or not saved: %q", later, saved.CalDAV)
		}
		mu.Lock()
		settled := len(asked)
		mu.Unlock()
		dc.RefreshAll(d.ctx)
		mu.Lock()
		if len(asked) != settled {
			t.Errorf("asked %d more times once found", len(asked)-settled)
		}
		mu.Unlock()
		// A settled nothing is not looked for again.
		n := newHarness(t, options{noCalDAV: true, noCardDAV: true})
		var probes atomic.Int32
		n.accounts.Probe = func(context.Context, *url.URL) (*url.URL, bool, bool) { probes.Add(1); return nil, false, true }
		nc := n.coordinator(n.service())
		nc.RefreshAll(n.ctx)
		firstNone := probes.Load()
		nc.RefreshAll(n.ctx)
		if firstNone == 0 || probes.Load() != firstNone {
			t.Errorf("asked %d, then %d", firstNone, probes.Load())
		}
	}) {
		return
	}

	if !t.Run("a new day, a day change and a zone change lay the events out again, a new start on the same day leaves the layout alone", func(t *testing.T) {
		l := newHarness(t)
		work := l.caldav.AddCalendar("Work", davserver.Calendar{})
		l.caldav.PutEvent(eventText("d", "Daily", 1, "FREQ=DAILY", alarm("-PT15M")...), "d", work)
		ls := l.service()
		lc := l.coordinator(ls)
		lc.RefreshAll(l.ctx)
		end := calendar.Window(l.clock.Now(), l.clock.Zone()).To
		if got := l.occurrences(end, end.AddDate(0, 0, 1)); len(got) != 0 {
			t.Fatalf("past the window %d", len(got))
		}
		l.clock.advance(1)
		lc.RefreshAll(l.ctx)
		if got := l.occurrences(end, end.AddDate(0, 0, 1)); len(got) != 1 {
			t.Fatalf("the new day %d", len(got))
		}
		// A day change lays out without a sync, and plans the reminders of the new day.
		requests := len(l.caldav.Requests())
		end = calendar.Window(l.clock.Now(), l.clock.Zone()).To
		l.clock.advance(1)
		ls.DayChanged(l.ctx)
		if got := l.occurrences(end, end.AddDate(0, 0, 1)); len(got) != 1 || len(l.caldav.Requests()) != requests {
			t.Errorf("the new day %d, %d requests", len(got), len(l.caldav.Requests())-requests)
		}
		if got := l.reminders(); len(got) == 0 {
			t.Error("no reminders after the day changed")
		}
		// Floating events follow the zone, told or not.
		f := newHarness(t)
		f.must(f.store.ReplaceCalendars(f.ctx, f.account.ID, []store.CalendarListing{{Href: "/cal/", Name: "Work"}}))
		wall := model.CivilTime{Year: 2026, Month: 11, Day: 7, Hour: 9}
		nine := model.EventDetails{Title: "Floating", Start: model.Floating(wall), End: model.Floating(wall)}
		_, err := f.store.UpsertRemoteEvent(f.ctx, store.RemoteEvent{Calendar: f.calendarNamed("Work"), Href: "/cal/f.ics", ETag: "1",
			Series: model.EventSeries{UID: "f", Base: &nine}}, calendar.Window(fixedNow, stockholm))
		f.must(err)
		fs := f.service()
		fs.Tick(f.ctx)
		newYork := zone("America/New_York")
		f.clock.move(newYork)
		fs.Tick(f.ctx)
		if got := f.all()[0].Occurrence.Start.In(newYork).Format("2 15:04"); got != "7 09:00" {
			t.Errorf("laid out at %s", got)
		}
		// A new start on the same day leaves the layout alone.
		same := newHarness(t)
		same.must(same.store.ReplaceCalendars(same.ctx, same.account.ID, []store.CalendarListing{{Href: "/cal/", Name: "Work"}}))
		same.service().DayChanged(same.ctx)
		daily := model.EventSeries{UID: "d", Base: &model.EventDetails{Title: "Daily", Start: model.Floating(model.CivilTime{Year: 2026, Month: 11, Day: 6, Hour: 9}),
			End: model.Floating(model.CivilTime{Year: 2026, Month: 11, Day: 6, Hour: 9})}, Rule: &model.RecurrenceRule{Freq: model.Daily, Interval: 1}}
		y, m, day := same.clock.Now().In(stockholm).Date()
		today := time.Date(y, m, day, 0, 0, 0, 0, stockholm)
		_, err = same.store.UpsertRemoteEvent(same.ctx, store.RemoteEvent{Calendar: same.calendarNamed("Work"), Href: "/cal/d.ics", ETag: "1", Series: daily},
			store.Window{From: today, To: today.Add(24*time.Hour - time.Second), Zone: stockholm})
		same.must(err)
		wide := calendar.Window(same.clock.Now(), stockholm)
		again := same.service()
		again.DayChanged(same.ctx)
		if n := len(same.occurrences(wide.From, wide.To)); n != 1 {
			t.Fatalf("%d after a new start", n)
		}
		same.clock.advance(1)
		again.DayChanged(same.ctx)
		moved := calendar.Window(same.clock.Now(), stockholm)
		if n := len(same.occurrences(moved.From, moved.To)); n <= 100 {
			t.Errorf("%d the next day", n)
		}
	}) {
		return
	}

	if !t.Run("an edit made offline moves its reminder before it is sent; a pause cuts the reminders short and the resume plans them", func(t *testing.T) {
		var asked atomic.Int32
		down := httpserver.Start(t, func(httpserver.Request) httpserver.Response {
			asked.Add(1)
			return httpserver.Response{Status: 503}
		})
		o := newHarness(t)
		o.account.CalDAV = down.URL + "/"
		o.must(o.store.SaveAccount(o.ctx, o.account))
		o.must(o.store.ReplaceCalendars(o.ctx, o.account.ID, []store.CalendarListing{{Href: down.URL + "/cal/", Name: "Work"}}))
		os := o.service()
		o.lunch(o.calendarNamed("Work"))
		os.Queued(o.ctx, o.account)
		if got := o.reminders(); asked.Load() != 0 || !slices.Equal(got, []string{at(2-0.25) + " Lunch"}) {
			t.Fatalf("asked %d, reminders %v", asked.Load(), got)
		}
		if err := os.Changes(o.ctx, o.account); err == nil {
			t.Error("the server out of reach took the change")
		}
		if got := o.reminders(); !slices.Equal(got, []string{at(2-0.25) + " Lunch"}) {
			t.Errorf("after the send %v", got)
		}

		p := newHarness(t)
		work := p.caldav.AddCalendar("Work", davserver.Calendar{})
		p.caldav.PutEvent(eventText("a", "Planning", 2, "", alarm("-PT15M")...), "a", work)
		p.caldav.PutEvent(eventText("b", "Review", 3, "", alarm("-PT15M")...), "b", work)
		ps := p.service()
		entered, held := make(chan struct{}, 1), make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(held) }) }
		t.Cleanup(release)
		p.notifier.Before = func(op, _ string) {
			if op != "schedule" {
				return
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-held:
			case <-wait.Timeout():
			}
		}
		p.coordinator(ps).RefreshAll(p.ctx)
		wait.Recv(t, "a reminder handed over", entered)
		paused := make(chan error, 1)
		go func() { paused <- ps.PauseReminders(p.ctx) }()
		wait.Until(t, "the pause waiting for the plan running", func() bool { return ps.replans.settling.Load() == 1 })
		select {
		case err := <-paused:
			t.Fatalf("paused while the system still held a reminder: %v", err)
		default:
		}
		release()
		h.must(wait.Recv(t, "the pause's end", paused))
		if n := len(p.notifier.Pending()); n != 1 {
			t.Fatalf("%d handed over, want the one the system held", n)
		}
		ps.Replan(p.ctx)
		if n := len(p.reminders()); n != 1 {
			t.Fatalf("%d handed over while paused", n)
		}
		ps.ResumeReminders()
		if got := p.reminders(); !slices.Equal(got, []string{at(2-0.25) + " Planning", at(3-0.25) + " Review"}) {
			t.Fatalf("after the resume %v", got)
		}
	}) {
		return
	}

	t.Run("removing an account during its refresh ends the refresh cleanly", func(t *testing.T) {
		r := newHarness(t)
		r.caldav.AddCalendar("Work", davserver.Calendar{})
		rs := r.service()
		lock := r.locks.For(r.account.ID)
		r.must(lock.Acquire(r.ctx))
		done := make(chan error, 1)
		go func() { done <- rs.Refresh(r.ctx, r.account) }()
		wait.Until(t, "the refresh made its syncers", func() bool {
			rs.mu.Lock()
			defer rs.mu.Unlock()
			return rs.syncers[r.account.ID] != nil
		})
		rs.Gone(r.account.ID)
		lock.Release()
		wait.Recv(t, "the refresh's end", done)
		if n := len(r.caldav.Requests()) + len(r.carddav.Requests()); n != 0 {
			t.Errorf("%d requests after the account was gone", n)
		}
	})
}
