// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// TestInvitationsAndMeetings is the mail an invitation comes in, the answers, proposals and
// forwards the owner gives, and what the calendar shows of them, on one account.
func TestInvitationsAndMeetings(t *testing.T) {
	h := newHarness(t)
	s := h.service()
	c := h.coordinator(s)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	// queuedBodies are the mails queued to send, as recipients and calendar part.
	queuedBodies := func() []string {
		t.Helper()
		pending, err := h.store.Pending(h.ctx, h.account.ID, 100)
		h.must(err)
		var out []string
		for _, p := range pending {
			if p.Action.Kind != model.ActionSend {
				continue
			}
			body, err := h.store.Body(h.ctx, p.Action.Message)
			h.must(err)
			parsed, err := mime.Parse(body, mime.DefaultLimits())
			h.must(err)
			text := ""
			for _, a := range parsed.To {
				text += a.Email + "\n"
			}
			if parsed.Calendar != nil {
				text += string(parsed.Calendar.Data)
			}
			out = append(out, text)
		}
		return out
	}
	eventTitled := func(title string) model.CalendarEvent {
		t.Helper()
		for _, e := range h.all() {
			if e.Occurrence.Details.Title == title {
				return e
			}
		}
		t.Fatalf("no event %q", title)
		return model.CalendarEvent{}
	}

	if !t.Run("an invitation reaches the calendar and the server with the first sync and at once when fetched; a body that never comes holds back neither the others nor the sync", func(t *testing.T) {
		h.imap.Deliver(iMIPMail(invite(0, 24, "20261101T080000Z"), "Thu, 05 Nov 2026 10:00:00 +0000"), "INBOX")
		c.RefreshAll(h.ctx)
		if all := h.all(); len(all) != 1 || !onServer(h.caldav.Events(work), "inv1@example.org") {
			t.Fatalf("the invitation %v on the server %v", all, onServer(h.caldav.Events(work), "inv1@example.org"))
		}
		h.imap.Deliver(iMIPMail(invite(1, 48, "20261102T080000Z"), "Thu, 05 Nov 2026 11:00:00 +0000"), "INBOX")
		broken := h.imap.Deliver(append(iMIPMail(invite(2, 72, "20261103T080000Z"), "Thu, 05 Nov 2026 12:00:00 +0000"), strings.Repeat("\r\n", 2100)...), "INBOX")
		h.imap.WithholdBody("INBOX", broken)
		c.RefreshShown(h.ctx, mail.AllInboxes())
		if all := h.all(); len(all) != 1 || !all[0].Occurrence.Start.Equal(fixedNow.Add(48*time.Hour)) {
			t.Fatalf("the meeting did not move: %v", all)
		}
		if err := c.LastError(h.account.ID); err != nil {
			t.Errorf("the sync failed: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a guest's answer on a server that schedules brings in the organiser's copy", func(t *testing.T) {
		own := h.caldav.AddCalendar("Own", davserver.Calendar{})
		h.caldav.PutEvent(ownMeeting("NEEDS-ACTION"), "own1", own)
		c.RefreshAll(h.ctx)
		h.caldav.PutEvent(ownMeeting("ACCEPTED"), "own1", own)
		h.imap.Deliver(guestReply(), "INBOX")
		c.RefreshShown(h.ctx, mail.AllInboxes())
		got := eventTitled("Review").Occurrence.Details.Attendees
		if len(got) != 1 || got[0].Response != model.ResponseAccepted {
			t.Errorf("the guest's answer %+v", got)
		}
	}) {
		return
	}

	h.caldav.StopAutoScheduling()
	invitation := func(uid, title string, more ...string) model.CalendarEvent {
		t.Helper()
		people := []string{"ORGANIZER:mailto:org@example.org", "ATTENDEE;PARTSTAT=ACCEPTED:mailto:org@example.org",
			"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:" + imapserver.User}
		h.caldav.PutEvent(eventText(uid, title, 24, "", append(people, more...)...), uid, work)
		c.RefreshAll(h.ctx)
		return eventTitled(title)
	}
	proposal := func(hours int) model.EventProposal {
		at := fixedNow.Add(time.Duration(hours) * time.Hour)
		return model.EventProposal{Start: model.UTCTime(at), End: model.UTCTime(at.Add(time.Hour)), Note: "Later?"}
	}

	if !t.Run("a proposal is refused where disallowed or on the owner's own meeting, queues the answer with it, a decline of one mails a decline-counter, and a forward mails the request unchanged", func(t *testing.T) {
		disallowed := invitation("p1", "Disallowed", "X-MICROSOFT-DISALLOW-COUNTER:TRUE")
		if err := s.Propose(h.ctx, disallowed.ID, model.EditScope{}, model.ResponseTentative, proposal(48), "", false); !errors.Is(err, ErrNotEditable) {
			t.Fatalf("disallowed: %v", err)
		}
		h.caldav.PutEvent(eventText("p2", "Own meeting", 24, "", "ORGANIZER:mailto:"+imapserver.User, "ATTENDEE;PARTSTAT=NEEDS-ACTION:mailto:bo@example.org"), "p2", work)
		c.RefreshAll(h.ctx)
		organised := eventTitled("Own meeting")
		if err := s.Propose(h.ctx, organised.ID, model.EditScope{}, model.ResponseTentative, proposal(48), "", false); !errors.Is(err, ErrNotEditable) {
			t.Fatalf("own meeting: %v", err)
		}
		proposed := invitation("p3", "Proposed")
		if err := s.Propose(h.ctx, proposed.ID, model.EditScope{}, model.ResponseTentative, proposal(48), "", false); err != nil {
			t.Fatal(err)
		}
		if err := s.Propose(h.ctx, proposed.ID, model.EditScope{}, model.ResponseAccepted, proposal(48), "", false); !errors.Is(err, ErrNotEditable) {
			t.Errorf("accepting with a proposal: %v", err)
		}
		if err := s.Propose(h.ctx, proposed.ID, model.EditScope{}, model.ResponseTentative, proposal(48), "", true); !errors.Is(err, ErrWouldSend) {
			t.Errorf("drafts only: %v", err)
		}
		pending, err := h.store.PendingEventChanges(h.ctx, h.account.ID)
		h.must(err)
		found := false
		for _, p := range pending {
			if p.Event == proposed.ID && len(p.Edits) > 0 && p.Edits[0].Proposal != nil && p.Edits[0].SendReply {
				found = true
			}
		}
		if !found {
			t.Fatalf("pending %+v", pending)
		}
		// A guest's proposal declined is mailed as a decline-counter, once.
		if ok, err := h.store.TakeProposal(h.ctx, organised.ID, store.Proposal{Guest: "bo@example.org", EventProposal: proposal(48), Stamp: fixedNow, ByMail: true}); err != nil || !ok {
			t.Fatalf("not taken: %v", err)
		}
		queued := len(queuedBodies())
		h.must(s.DeclineProposal(h.ctx, organised.ID, "bo@example.org", model.EditScope{}))
		bodies := queuedBodies()
		if len(bodies) != queued+1 || !strings.Contains(bodies[len(bodies)-1], "METHOD:DECLINECOUNTER") || !strings.Contains(bodies[len(bodies)-1], "bo@example.org") {
			t.Fatalf("queued %q", bodies)
		}
		if got, _ := h.store.Proposals(h.ctx, organised.ID); len(got) != 0 {
			t.Fatalf("still shown: %+v", got)
		}
		if err := s.DeclineProposal(h.ctx, organised.ID, "bo@example.org", model.EditScope{}); !errors.Is(err, ErrNotFound) {
			t.Errorf("a second decline: %v", err)
		}
		// A forward mails the request unchanged and queues no edit; the owner's own meeting is refused here.
		forwarded := invitation("p4", "Forwarded")
		before, _, err := h.store.Series(h.ctx, forwarded.ID)
		h.must(err)
		queued = len(queuedBodies())
		pendingBefore, _ := h.store.PendingEventChanges(h.ctx, h.account.ID)
		h.must(s.Forward(h.ctx, forwarded.ID, []string{"cy@example.org"}, "FYI"))
		bodies = queuedBodies()
		after, _, _ := h.store.Series(h.ctx, forwarded.ID)
		pendingAfter, _ := h.store.PendingEventChanges(h.ctx, h.account.ID)
		last := bodies[len(bodies)-1]
		if len(bodies) != queued+1 || !strings.Contains(last, "METHOD:REQUEST") || !strings.Contains(last, "ORGANIZER:mailto:org@example.org") || !strings.Contains(last, "cy@example.org") ||
			len(after.Base.Attendees) != len(before.Base.Attendees) || len(pendingAfter) != len(pendingBefore) {
			t.Fatalf("queued %q", bodies)
		}
		if err := s.Forward(h.ctx, organised.ID, []string{"cy@example.org"}, ""); !errors.Is(err, ErrNotEditable) {
			t.Errorf("forwarding the owner's own meeting: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a comment is queued only with a reply, and a reply can be withheld where the server will not send it; an invitation takes an own reminder and a decline by deleting, and the owner's event refuses both", func(t *testing.T) {
		kept, sent := invitation("c1", "Comment kept"), invitation("c2", "Comment sent")
		for event, reply := range map[model.EventID]bool{kept.ID: false, sent.ID: true} {
			if got, err := s.Respond(h.ctx, event, model.ResponseAccepted, model.EditScope{}, reply, "Might be late.", false); err != nil || got != reply {
				t.Fatalf("sent %v, %v", got, err)
			}
		}
		pending, err := h.store.PendingEventChanges(h.ctx, h.account.ID)
		h.must(err)
		comments := map[model.EventID]string{}
		for _, p := range pending {
			for _, e := range p.Edits {
				if e.Kind == model.EditRespond {
					comments[p.Event] = e.Comment
				}
			}
		}
		if comments[kept.ID] != "" || comments[sent.ID] != "Might be late." {
			t.Errorf("comments %v", comments)
		}
		saved := h.account
		h.account.CalendarVia = model.CalendarViaGraph
		h.must(h.store.SaveAccount(h.ctx, h.account))
		if withholdable, err := s.CanWithholdReply(h.ctx, kept); err != nil || !withholdable {
			t.Errorf("over Graph: %v, %v", withholdable, err)
		}
		h.account = saved
		h.must(h.store.SaveAccount(h.ctx, saved))

		reminded := invitation("c3", "Reminded")
		ten := 10
		h.must(s.SetOwnReminder(h.ctx, reminded.ID, &ten, model.EditScope{}))
		h.must(s.DeclineByDeleting(h.ctx, reminded.ID, model.EditScope{}))
		pending, err = h.store.PendingEventChanges(h.ctx, h.account.ID)
		h.must(err)
		declined := false
		for _, p := range pending {
			for _, e := range p.Edits {
				if e.Kind == model.EditRespond && e.Response == model.ResponseDeclined && p.Event == reminded.ID {
					declined = true
				}
			}
		}
		if !declined || slices.ContainsFunc(h.all(), func(e model.CalendarEvent) bool { return e.ID == reminded.ID }) {
			t.Errorf("declined %v, still shown", declined)
		}
		h.caldav.PutEvent(eventText("c4", "Mine alone", 24, ""), "c4", work)
		c.RefreshAll(h.ctx)
		mine := eventTitled("Mine alone")
		if err := s.SetOwnReminder(h.ctx, mine.ID, &ten, model.EditScope{}); !errors.Is(err, ErrNotEditable) {
			t.Errorf("an own reminder on the owner's event: %v", err)
		}
		if err := s.RemoveCancelled(h.ctx, mine.ID); !errors.Is(err, ErrNotEditable) {
			t.Errorf("removed as cancelled: %v", err)
		}
		if err := s.RemoveCancelled(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
			t.Errorf("an unknown event removed as cancelled: %v", err)
		}
		h.must(s.RetryReply(h.ctx, mine.ID))
		if _, ok, err := s.Invitation(h.ctx, 9999); err != nil || ok {
			t.Errorf("an unknown message is an invitation: %v, %v", ok, err)
		}
	}) {
		return
	}

	if !t.Run("events are read as the calendar shows them, the default calendar is the owner's choice else the first writable, and a calendar holds the rules its protocol can", func(t *testing.T) {
		h.caldav.PutEvent(eventText("r1", "Series read", 24, "FREQ=DAILY;COUNT=3"), "r1", work)
		c.RefreshAll(h.ctx)
		all, err := s.Occurrences(h.ctx, fixedNow, fixedNow.AddDate(0, 0, 7), nil)
		h.must(err)
		series := 0
		for _, e := range all {
			if e.Occurrence.Details.Title == "Series read" {
				series++
			}
		}
		if series != 3 {
			t.Fatalf("%d occurrences of the series", series)
		}
		if none, err := s.Occurrences(h.ctx, fixedNow, fixedNow.AddDate(0, 0, 7), []model.CalendarID{9999}); err != nil || len(none) != 0 {
			t.Errorf("an unknown calendar has %d occurrences, %v", len(none), err)
		}
		read, err := s.Series(h.ctx, eventTitled("Series read").ID)
		h.must(err)
		if read.Base.Title != "Series read" || read.Rule == nil || read.Rule.Freq != model.Daily {
			t.Errorf("series %+v", read)
		}
		if _, err := s.Series(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
			t.Errorf("an unknown series: %v", err)
		}
		if _, err := s.Event(h.ctx, 9999, nil); !errors.Is(err, ErrNotFound) {
			t.Errorf("an unknown event: %v", err)
		}
		if found, err := s.SearchEvents(h.ctx, "series read", 10); err != nil || len(found) == 0 {
			t.Errorf("found %v, %v", found, err)
		}
		if !s.Now().Equal(fixedNow) || s.Zone() != stockholm {
			t.Errorf("the clock %v in %v", s.Now(), s.Zone())
		}
		if _, err := s.Calendar(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
			t.Errorf("an unknown calendar: %v", err)
		}
		first, err := s.DefaultCalendar(h.ctx)
		h.must(err)
		if first.AccountID != h.account.ID || first.IsReadOnly {
			t.Fatalf("the default with none chosen: %+v", first)
		}
		cals, err := h.store.Calendars(h.ctx, h.account.ID)
		h.must(err)
		var chosen model.CalendarID
		for _, cal := range cals {
			if cal.ID != first.ID && !cal.IsReadOnly {
				chosen = cal.ID
			}
		}
		h.must(s.SetDefaultCalendar(h.ctx, chosen))
		if got, err := s.DefaultCalendar(h.ctx); err != nil || got.ID != chosen {
			t.Errorf("the default is %v, want the chosen %v", got.ID, chosen)
		}
		if err := s.SetDefaultCalendar(h.ctx, 9999); !errors.Is(err, ErrNotFound) {
			t.Errorf("an unknown calendar made the default: %v", err)
		}
		sub, err := h.store.AddSubscription(h.ctx, "k1", "example.org", "Feed", nil)
		h.must(err)
		if err := s.SetDefaultCalendar(h.ctx, sub); !errors.Is(err, ErrNotEditable) {
			t.Errorf("a subscribed calendar made the default: %v", err)
		}
		start := model.UTCTime(fixedNow)
		hourly := model.RecurrenceRule{Freq: model.Hourly, Interval: 1}
		daily := model.RecurrenceRule{Freq: model.Daily, Interval: 1}
		workID := h.calendarNamed("Work")
		for _, cal := range []model.CalendarID{workID, sub} {
			if ok, err := s.CanHold(h.ctx, cal, hourly, start); err != nil || !ok {
				t.Errorf("calendar %v: %v, %v", cal, ok, err)
			}
		}
		if _, err := s.CanHold(h.ctx, 9999, daily, start); !errors.Is(err, ErrNotFound) {
			t.Errorf("an unknown calendar: %v", err)
		}
		saved := h.account
		h.account.CalendarVia = model.CalendarViaGraph
		h.must(h.store.SaveAccount(h.ctx, h.account))
		if ok, err := s.CanHold(h.ctx, workID, hourly, start); err != nil || ok {
			t.Errorf("an hourly rule over Graph: %v, %v", ok, err)
		}
		if ok, err := s.CanHold(h.ctx, workID, daily, start); err != nil || !ok {
			t.Errorf("a daily rule over Graph: %v, %v", ok, err)
		}
		h.account = saved
		h.must(h.store.SaveAccount(h.ctx, saved))
	}) {
		return
	}

	if !t.Run("an invitation fetched ahead reaches the calendar without holding the account", func(t *testing.T) {
		var seconds atomic.Int64
		ahead := h.coordinator(s, func(cfg *mail.CoordinatorConfig) {
			cfg.AheadClock = func() time.Time { return time.Unix(seconds.Add(1), 0) }
		})
		h.imap.Deliver(deepInvitation(invite(3, 96, "20261104T080000Z"), "Thu, 05 Nov 2026 13:00:00 +0000"), "INBOX")
		ahead.RefreshAll(h.ctx)
		planning := func() time.Time { return eventTitled("Planning").Occurrence.Start }
		if planning().Equal(fixedNow.Add(96 * time.Hour)) {
			t.Fatal("the sync knew the invitation by its structure")
		}
		h.start(ahead)
		wait.Until(t, "the invitation fetched ahead reached the calendar", func() bool { return planning().Equal(fixedNow.Add(96 * time.Hour)) })
		l := h.locks.For(h.account.ID)
		h.must(l.Acquire(wait.Context(t)))
		l.Release()
	}) {
		return
	}

	t.Run("a forward over Graph calls Graph on the next sync and queues no mail, and a Graph account's answer can go without a reply", func(t *testing.T) {
		g := newHarness(t, options{noCalDAV: true, noCardDAV: true})
		gs, _ := withGraph(t, g)
		home := gs.AddCalendar(graphserver.Calendar{Name: "Calendar", Default: true})
		start := fixedNow.Add(24 * time.Hour).UTC()
		event, _ := json.Marshal(map[string]any{"subject": "Review", "isOrganizer": false,
			"organizer": map[string]any{"emailAddress": map[string]any{"address": "boss@example.org"}},
			"attendees": []any{map[string]any{"emailAddress": map[string]any{"address": g.account.Email}, "type": "required"}},
			"start":     map[string]any{"dateTime": start.Format("2006-01-02T15:04:05"), "timeZone": "UTC"},
			"end":       map[string]any{"dateTime": start.Add(time.Hour).Format("2006-01-02T15:04:05"), "timeZone": "UTC"}})
		graphID := gs.PutEvent(event, home)
		gsvc := g.graphService(gs.URL)
		gc := g.coordinator(gsvc)
		gc.RefreshAll(g.ctx)
		all := g.all()
		if len(all) != 1 {
			t.Fatalf("events %d", len(all))
		}
		if withholdable, err := gsvc.CanWithholdReply(g.ctx, all[0]); err != nil || !withholdable {
			t.Errorf("over Graph: %v, %v", withholdable, err)
		}
		forwarded := func() bool {
			for _, r := range gs.Requests() {
				if strings.HasSuffix(r.Path, "/events/"+graphID+"/forward") {
					return true
				}
			}
			return false
		}
		h.must(gsvc.Forward(g.ctx, all[0].ID, []string{"cy@example.org"}, "FYI"))
		if forwarded() {
			t.Fatal("forwarded before the sync")
		}
		gc.RefreshAll(g.ctx)
		if !forwarded() {
			t.Error("no forward through Graph")
		}
	})
}
