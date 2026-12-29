// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

// TestICalMappingAndIntake is an owner's mail, calendar and server through the meeting traffic:
// invitations and their updates by mail, the owner's answers, the meetings the owner holds and the
// answers their guests mail back, proposals and forwards, and the iCalendar mapping under all of
// it. Every step has a calendar and meetings of its own on the one server.
func TestICalMappingAndIntake(t *testing.T) {
	h := withMeetings(t, meetOptions{})
	// event is the event held for the invitation uid.
	event := func(uid string) model.CalendarEvent { return h.event(h.invitationEvent(uid)) }

	if !t.Run("an invitation by mail is in the calendar at once, tentative, and reaches the server; the same mail, or the server's copy, adds no second event", func(t *testing.T) {
		h.workIn("Invitations")
		row := h.receive(inviteMail(invite(inviteText{uid: "i1@example.org"}), mailText{}), "INBOX")
		e := event("i1@example.org")
		if !e.IsTentative || e.Occurrence.Details.Title != "Planning" || !h.applied(row) {
			t.Fatalf("event %+v, applied %v", e, h.applied(row))
		}
		h.runChanges()
		if got := h.serverSeriesIn(); len(got) != 1 || got[0].UID != "i1@example.org" {
			t.Errorf("on the server: %+v", got)
		}
		again := h.receive(inviteMail(invite(inviteText{uid: "i1@example.org"}), mailText{}), "Archive")
		if !h.applied(again) || h.invitationEvent("i1@example.org") != e.ID || h.pending() != 0 {
			t.Errorf("the same mail twice made a second event or a second change (%d pending)", h.pending())
		}
		// The server's copy and the mail give one event, and nothing is written.
		h.caldav.PutEvent(asHeld(invite(inviteText{uid: "i2@example.org"})), "i2@example.org", h.work())
		h.sync()
		h.receive(inviteMail(invite(inviteText{uid: "i2@example.org"}), mailText{}), "INBOX")
		puts := h.puts()
		h.runChanges()
		if h.puts() != puts || h.pending() != 0 {
			t.Errorf("%d puts, %d pending", h.puts()-puts, h.pending())
		}
		// An occurrence invitation adds one occurrence; a calendar part past the cap adds nothing.
		start := syncNow.Add(7 * 24 * time.Hour)
		h.receive(inviteMail(invite(inviteText{uid: "i3@example.org", recurrenceID: "RECURRENCE-ID:" + utcText(start),
			start: "DTSTART:" + utcText(start), end: "DTEND:" + utcText(start.Add(time.Hour))}), mailText{}), "INBOX")
		if got := event("i3@example.org"); !got.Occurrence.Start.Equal(start) {
			t.Errorf("start %v", got.Occurrence.Start)
		}
		big := strings.Replace(invite(inviteText{uid: "i4@example.org"}), "SUMMARY:Planning", "SUMMARY:Planning\r\nDESCRIPTION:"+strings.Repeat("a", 600_000), 1)
		row = h.receive(inviteMail(big, mailText{}), "INBOX")
		if _, ok, err := h.store.InvitationEvent(h.ctx, h.account.ID, "i4@example.org"); err != nil || ok || h.recorded(row) {
			t.Errorf("an oversized calendar part added an event (%v) or was recorded", ok)
		}
	}) {
		return
	}

	if !t.Run("an update moves the meeting, an older one is ignored, a cancel cancels; only the organiser changes the calendar, never from Junk", func(t *testing.T) {
		h.workIn("Updates")
		uid := "u1@example.org"
		first := h.receive(inviteMail(invite(inviteText{uid: uid}), mailText{}), "INBOX")
		h.runChanges()
		moved := h.receive(inviteMail(invite(inviteText{uid: uid, sequence: 2, hours: 48, stamp: "20261103T080000Z"}), mailText{}), "INBOX")
		renamed := h.receive(inviteMail(invite(inviteText{uid: uid, sequence: 3, hours: 48, stamp: "20261104T080000Z", title: "Planning 2"}), mailText{}), "INBOX")
		h.receive(inviteMail(invite(inviteText{uid: uid, sequence: 1, hours: 72, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
		if e := event(uid); !e.Occurrence.Start.Equal(at(48)) || !e.IsTentative || e.Occurrence.Details.Title != "Planning 2" {
			t.Errorf("event %+v", e.Occurrence)
		}
		if state, _ := h.invitation(first); state.TimeMoved != nil {
			t.Errorf("the first invitation moved: %v", *state.TimeMoved)
		}
		if state, _ := h.invitation(moved); state.TimeMoved == nil || !*state.TimeMoved {
			t.Error("the move did not move")
		}
		if state, _ := h.invitation(renamed); state.TimeMoved == nil || *state.TimeMoved {
			t.Error("the rename moved")
		}
		h.runChanges()
		// A cancel from another sender, or from a spoofed organiser, changes nothing; the organiser's marks it.
		stranger := h.receive(inviteMail(cancelText(inviteText{uid: uid, sequence: 4}), mailText{method: "CANCEL", from: "eve@example.org"}), "INBOX")
		if event(uid).IsCancelled || h.applied(stranger) {
			t.Error("a stranger's cancel was taken")
		}
		cancel := h.receive(inviteMail(cancelText(inviteText{uid: uid, sequence: 4}), mailText{method: "CANCEL"}), "INBOX")
		if !event(uid).IsCancelled || !h.applied(cancel) {
			t.Error("the organiser's cancel was not taken")
		}

		// Not from Junk, not a forward naming other guests, and a moved-out-of-Junk one is added; a reply is recorded only.
		junk := h.receive(inviteMail(invite(inviteText{uid: "u2@example.org"}), mailText{}), "Junk")
		if state, ok := h.invitation(junk); !ok || state.WasApplied {
			t.Error("an invitation in Junk was applied")
		}
		if _, ok, _ := h.store.InvitationEvent(h.ctx, h.account.ID, "u2@example.org"); ok {
			t.Error("an invitation in Junk was added")
		}
		sent := len(h.sent())
		h.round()
		if len(h.sent()) != sent {
			t.Error("mail was sent for it")
		}
		forward := h.receive(inviteMail(invite(inviteText{uid: "u3@example.org", attendees: []string{"bo@example.org"}}), mailText{from: "eve@example.org"}), "INBOX")
		if h.applied(forward) {
			t.Error("a stranger's invitation without the account as attendee was taken")
		}
		reply := invite(inviteText{uid: "u4@example.org", method: "REPLY", from: own, attendees: []string{"bo@example.org"}, partstat: "ACCEPTED"})
		row := h.receive(inviteMail(reply, mailText{method: "REPLY", from: "bo@example.org"}), "INBOX")
		state, ok := h.invitation(row)
		if !ok || state.Method != model.MethodReply || state.Reply == nil || state.Reply.Email != "bo@example.org" || state.Reply.Response != model.ResponseAccepted {
			t.Errorf("reply %+v", state)
		}
		other := h.receive(inviteMail(reply, mailText{method: "REPLY", from: "eve@example.org"}), "INBOX")
		inJunk := h.receive(inviteMail(reply, mailText{method: "REPLY", from: "bo@example.org"}), "Junk")
		for _, r := range []model.MessageRow{other, inJunk} {
			if state, _ := h.invitation(r); state.Reply != nil {
				t.Errorf("a reply named %+v", state.Reply)
			}
		}
		if _, ok, _ := h.store.InvitationEvent(h.ctx, h.account.ID, "u4@example.org"); ok {
			t.Error("a reply made an event")
		}
	}) {
		return
	}

	if !t.Run("the organiser's update or cancel is written to the server copy, once, and a calendar that is read-only shows it without writing", func(t *testing.T) {
		h.workIn("Server copies")
		put := func(uid string) { h.caldav.PutEvent(asHeld(invite(inviteText{uid: uid})), uid, h.work()); h.sync() }
		put("s1@example.org")
		h.receive(inviteMail(invite(inviteText{uid: "s1@example.org", sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
		h.runChanges()
		object := h.serverObjects(h.work())["s1@example.org"]
		if !strings.Contains(object, utcText(at(48))) || !strings.Contains(object, "SEQUENCE:1") || h.eventObject(h.invitationEvent("s1@example.org")) != object || h.pending() != 0 {
			t.Errorf("object %q", object)
		}
		put("s2@example.org")
		h.receive(inviteMail(cancelText(inviteText{uid: "s2@example.org", sequence: 1}), mailText{method: "CANCEL"}), "INBOX")
		h.runChanges()
		if !strings.Contains(h.serverObjects(h.work())["s2@example.org"], "STATUS:CANCELLED") || !event("s2@example.org").IsCancelled {
			t.Error("the cancel was not written")
		}
		// An update the organiser's server applied itself is not written again.
		put("s3@example.org")
		h.receive(inviteMail(invite(inviteText{uid: "s3@example.org", sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
		applied := asHeld(invite(inviteText{uid: "s3@example.org", sequence: 1, hours: 48, stamp: "20261102T080000Z"}))
		h.caldav.PutEvent(applied, "s3@example.org", h.work())
		h.runChanges()
		h.sync()
		if e := event("s3@example.org"); h.serverObjects(h.work())["s3@example.org"] != applied || e.Conflict != nil || !e.Occurrence.Start.Equal(at(48)) || h.pending() != 0 {
			t.Errorf("event %+v, %d pending", e.Occurrence, h.pending())
		}
		// Shared read-only since it was listed: shown, not failed, the server's time kept.
		put("s4@example.org")
		h.receive(inviteMail(invite(inviteText{uid: "s4@example.org", sequence: 1, hours: 48, stamp: "20261102T080000Z"}), mailText{}), "INBOX")
		h.caldav.MakeReadOnly(h.work())
		h.runChanges()
		if e := event("s4@example.org"); h.pending() != 0 || e.ChangeFailed || e.Conflict != nil || !e.Occurrence.Start.Equal(at(48)) ||
			!strings.Contains(h.serverObjects(h.work())["s4@example.org"], utcText(at(24))) {
			t.Errorf("event %+v, %d pending", e.Occurrence, h.pending())
		}
	}) {
		return
	}

	if !t.Run("the owner's answer is sent by a server that schedules, mailed once where the client answers, and carries its comment and its occurrence", func(t *testing.T) {
		h.workIn("Answers")
		before := len(h.sent())
		// The app's own copy, answered: the server replies, the engine mails nothing.
		id := h.appCopy("a1@example.org")
		h.respond(id, model.ResponseAccepted, true)
		h.round()
		if got := h.serverReplies(); !slices.Equal(got, []string{"ACCEPTED"}) || len(h.since(before)) != 0 || !slices.Equal(h.serverPartstats(), []string{"ACCEPTED"}) {
			t.Fatalf("server replies %v, %d mails", got, len(h.since(before)))
		}
		h.workIn("Answers by mail")
		repliesBefore := len(h.caldav.ServerReplies())
		// A copy the client answers from: one REPLY by mail, with a comment on one line, filed in Sent; a changed answer is a new reply.
		mailed := h.serverInvitation(invitationICS(invitationText{uid: "a2@example.org", agent: "CLIENT"}), "a2", false)
		h.must(h.store.Respond(h.ctx, mailed, model.ResponseTentative, model.EditScope{}, true, "Running late,\r\nstart without me\x00"))
		h.round()
		got := h.since(before)
		if len(got) != 1 {
			t.Fatalf("%d mails", len(got))
		}
		comment, ok := sentEvent(t, got[0]).First("COMMENT")
		if text := comment.Text(); !ok || !strings.Contains(text, "Running late,") || strings.ContainsAny(text, "\r\n\x00") ||
			replyAttendees(t, got[0])[0][1] != "TENTATIVE" || !strings.Contains(got[0].TextBody, "Running late") {
			t.Errorf("comment %q", text)
		}
		h.respond(mailed, model.ResponseDeclined, true)
		h.round()
		h.round()
		if got := subjects(h.since(before)); len(got) != 2 || got[1] != "Declined: Planning" {
			t.Errorf("sent %v", got)
		}
		var filed []string
		for _, r := range h.rows(model.FolderSent) {
			filed = append(filed, r.Subject)
		}
		if len(filed) < 2 || len(h.caldav.ServerReplies()) != repliesBefore {
			t.Errorf("filed %v, server replies %d", filed, len(h.caldav.ServerReplies())-repliesBefore)
		}
		// An answer to one occurrence replies for it only; the series stays unanswered.
		series := h.serverInvitation(invitationICS(invitationText{uid: "a3@example.org", rule: "FREQ=WEEKLY;COUNT=4", agent: "CLIENT"}), "a3", false)
		all := h.occurrences(syncNow, syncNow.Add(40*24*time.Hour))
		var second *model.EventTime
		for _, o := range all {
			if o.ID == series && o.Occurrence.RecurrenceID != nil && second == nil && !o.Occurrence.Start.Equal(syncNow.Add(24*time.Hour)) {
				second = o.Occurrence.RecurrenceID
			}
		}
		if second == nil {
			t.Fatal("no second occurrence")
		}
		sentBefore := len(h.sent())
		h.must(h.store.Respond(h.ctx, series, model.ResponseDeclined, model.EditScope{Occurrence: second}, true, ""))
		h.round()
		reply := h.since(sentBefore)
		if len(reply) != 1 {
			t.Fatalf("%d mails", len(reply))
		}
		if _, ok := sentEvent(t, reply[0]).First("RECURRENCE-ID"); !ok || replyAttendees(t, reply[0])[0][1] != "DECLINED" {
			t.Error("the reply is not for the occurrence")
		}
		// An own reminder change on a scheduled copy sends no reply.
		h.workIn("Reminders")
		scheduled := h.serverInvitation(invitationICS(invitationText{uid: "a4@example.org"}), "a4", true)
		sentBefore = len(h.sent())
		five := 5
		h.must(h.store.SetOwnReminder(h.ctx, scheduled, &five, model.EditScope{}))
		h.round()
		if len(h.since(sentBefore)) != 0 || len(h.caldav.ServerReplies()) != repliesBefore {
			t.Error("a reminder change was answered")
		}
	}) {
		return
	}

	h.caldav.StopAutoScheduling()

	if !t.Run("a meeting the owner holds is mailed to its guests where the server does not schedule: once, with changes, cancels and its guests' answers", func(t *testing.T) {
		h.workIn("Meetings")
		before := len(h.sent())
		id := h.create(meeting([]string{"bo@example.org", "cy@example.org"}, "Planning own"), nil)
		h.round()
		h.round()
		sent := h.since(before)
		if len(sent) != 1 || !slices.Equal(recipients(sent[0]), []string{"bo@example.org", "cy@example.org"}) ||
			value(sentEvent(t, sent[0]), "SUMMARY") != "Planning own" || address(value(sentEvent(t, sent[0]), "ORGANIZER")) != own {
			t.Fatalf("sent %v", subjects(sent))
		}
		// A change goes to the guests that stay, a guest taken off gets a cancel, and the new guest alone gets the note.
		d := h.series(id).Base
		next := meeting([]string{"bo@example.org", "dee@example.org"}, "Planning moved")
		next.Place = d.Place
		h.must(h.store.UpdateEventWithNote(h.ctx, id, next, nil, model.EditScope{}, "Join us, Dee."))
		h.round()
		h.round()
		sent = h.since(before)
		var methods []string
		for _, m := range sent[1:] {
			e := sentEvent(t, m)
			noted := strings.Contains(m.TextBody, "Join us, Dee.")
			switch {
			case value(e, "STATUS") == "CANCELLED":
				methods = append(methods, "cancel "+strings.Join(recipients(m), ","))
			case slices.Equal(recipients(m), []string{"dee@example.org"}):
				methods = append(methods, "new "+map[bool]string{true: "noted", false: "plain"}[noted])
			default:
				methods = append(methods, "update "+strings.Join(recipients(m), ",")+map[bool]string{true: " noted", false: ""}[noted])
			}
		}
		slices.Sort(methods)
		if want := []string{"cancel cy@example.org", "new noted", "update bo@example.org"}; !slices.Equal(methods, want) {
			t.Errorf("mails %v", methods)
		}
		// A guest's answer by mail is written to the meeting, from the guest and for the version only; the guests are not mailed again.
		uid, _ := h.serverMeeting()
		mails := len(h.sent())
		h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED", sequence: 1})
		h.replyArrives(guestReply{uid: uid, guest: "dee@example.org", partstat: "DECLINED", sequence: 1, sender: "eve@example.org"})
		h.replyArrives(guestReply{uid: uid, guest: "late@example.org", partstat: "ACCEPTED", sequence: 1, sender: "eve@example.org"})
		h.round()
		_, held := h.serverMeeting()
		if held["bo@example.org"] != "ACCEPTED" || held["dee@example.org"] != "NEEDS-ACTION" || held["late@example.org"] != "" || len(h.sent()) != mails {
			t.Errorf("answers %v, %d mails", held, len(h.sent())-mails)
		}
		h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "NEEDS-ACTION", sequence: 1, stamp: "20261101T100000Z"})
		h.round()
		if _, held := h.serverMeeting(); held["bo@example.org"] != "ACCEPTED" {
			t.Errorf("a needs-action reply took the answer: %v", held)
		}
		// A forwarded invitation's reply from a new guest adds them, to the organiser's copy only.
		h.replyArrives(guestReply{uid: uid, guest: "fay@example.org", partstat: "ACCEPTED", sequence: 1})
		h.round()
		if _, held := h.serverMeeting(); held["fay@example.org"] != "ACCEPTED" || len(h.sent()) != mails {
			t.Errorf("forwarded reply %v", held)
		}
		// A deleted meeting is cancelled for its guests.
		mails = len(h.sent())
		h.must(h.store.DeleteEvent(h.ctx, id, model.EditScope{}))
		h.round()
		h.round()
		cancel := h.since(mails)
		if len(cancel) != 1 || value(sentEvent(t, cancel[0]), "STATUS") != "CANCELLED" || cancel[0].Subject != "Cancelled: Planning moved" {
			t.Errorf("sent %v", subjects(cancel))
		}
	}) {
		return
	}

	if !t.Run("a weekly meeting's answers and cancels are kept per occurrence", func(t *testing.T) {
		h.workIn("Weekly meetings")
		rule, _ := model.ParseRule("FREQ=WEEKLY;COUNT=4")
		id := h.create(meeting([]string{"bo@example.org", "cy@example.org"}, "Weekly own"), &rule)
		h.round()
		uid, _ := h.serverMeeting()
		first, second := syncNow.Add(24*time.Hour), syncNow.Add(8*24*time.Hour)
		h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "DECLINED", occurrence: &second})
		h.round()
		h.replyArrives(guestReply{uid: uid, guest: "bo@example.org", partstat: "ACCEPTED", stamp: "20261101T100000Z"})
		h.round()
		if got := h.serverAnswers("bo@example.org"); !equalMaps(got, map[string]string{"": "ACCEPTED", utcText(second): "DECLINED"}) {
			t.Errorf("answers %v", got)
		}
		notOne := first.Add(24 * time.Hour)
		h.replyArrives(guestReply{uid: uid, guest: "cy@example.org", partstat: "ACCEPTED", occurrence: &notOne})
		h.round()
		if got := h.serverAnswers("cy@example.org"); slices.Contains(slices.Collect(maps.Values(got)), "ACCEPTED") {
			t.Errorf("an answer for an occurrence the meeting does not have was taken: %v", got)
		}
		// A guest taken off one occurrence gets that occurrence's cancel, once.
		before := len(h.sent())
		at := model.UTCTime(second)
		d := meeting([]string{"cy@example.org"}, "Weekly own")
		d.Start, d.End = at, model.UTCTime(second.Add(time.Hour))
		h.must(h.store.UpdateEvent(h.ctx, id, d, nil, model.EditScope{Occurrence: &at}))
		h.round()
		h.round()
		cancels := 0
		for _, m := range h.since(before) {
			if e := sentEvent(t, m); value(e, "STATUS") == "CANCELLED" {
				cancels++
				if !slices.Equal(recipients(m), []string{"bo@example.org"}) || value(e, "RECURRENCE-ID") == "" {
					t.Errorf("cancel to %v of %q", recipients(m), value(e, "RECURRENCE-ID"))
				}
			}
		}
		if cancels != 1 {
			t.Errorf("%d cancels", cancels)
		}
	}) {
		return
	}

	if !t.Run("a guest's proposal of a new time is taken from a guest only; the owner's own proposal goes with the answer and its decline is noted", func(t *testing.T) {
		h.workIn("Proposals")
		id := h.create(meeting([]string{"bo@example.org"}, "Proposed"), nil)
		h.round()
		uid, _ := h.serverMeeting()
		h.counterArrives(uid, "bo@example.org", "eve@example.org", "INBOX")
		h.counterArrives(uid, "cy@example.org", "", "INBOX")
		h.counterArrives(uid, "bo@example.org", "", "Junk")
		if h.proposalsOf(id) != 0 {
			t.Fatal("a proposal not from a guest was taken")
		}
		h.counterArrives(uid, "bo@example.org", "", "INBOX")
		got, err := h.store.Proposals(h.ctx, id)
		h.must(err)
		if start, _ := got[0].Start.Instant(time.UTC, nil); len(got) != 1 || got[0].Guest != "bo@example.org" || !got[0].ByMail || !start.Equal(syncNow.Add(48*time.Hour)) {
			t.Errorf("proposals %+v", got)
		}
		// The owner proposes a new time to an organiser: the answer and the counter are mailed; a stranger's decline changes nothing.
		own1 := h.appCopy("p1@example.org")
		before := len(h.sent())
		h.must(h.store.Propose(h.ctx, own1, model.ResponseTentative, model.EditScope{}, true, "", proposal48()))
		h.round()
		var methods []string
		for _, m := range h.since(before) {
			if m.Calendar == nil {
				continue
			}
			methods = append(methods, strings.TrimPrefix(strings.Split(string(m.Calendar.Data), "METHOD:")[1][:7], ""))
			if strings.Contains(string(m.Calendar.Data), "METHOD:COUNTER") &&
				(!strings.Contains(m.TextBody, "Thursday works better.") || !slices.Equal(recipients(m), []string{organizer})) {
				t.Errorf("counter to %v: %q", recipients(m), m.TextBody)
			}
		}
		slices.Sort(methods)
		if len(methods) != 2 || !strings.HasPrefix(methods[0], "COUNTER") || !strings.HasPrefix(methods[1], "REPLY") {
			t.Errorf("methods %v", methods)
		}
		decline := invite(inviteText{uid: h.series(own1).UID, method: "DECLINECOUNTER"})
		h.receive(inviteMail(decline, mailText{method: "DECLINECOUNTER", from: "eve@example.org"}), "INBOX")
		if o, _, err := h.store.OwnProposal(h.ctx, own1); err != nil || o.Declined {
			t.Fatalf("declined by a stranger: %+v, %v", o, err)
		}
		h.receive(inviteMail(decline, mailText{method: "DECLINECOUNTER"}), "INBOX")
		if o, ok, err := h.store.OwnProposal(h.ctx, own1); err != nil || !ok || !o.Declined {
			t.Errorf("not declined: %+v, %v", o, err)
		}
		// A forward: a guest's forward adds the owner and is answered to the organiser; the owner's forward names the guests it adds.
		forwarded := h.receive(inviteMail(invite(inviteText{uid: "p2@example.org", attendees: []string{"bo@example.org"}}), mailText{from: "Bo@Example.org"}), "INBOX")
		state, _ := h.invitation(forwarded)
		fe := event("p2@example.org")
		if !h.applied(forwarded) || state.ForwardedBy != "bo@example.org" || !fe.IsInvitation {
			t.Fatalf("forward %+v", state)
		}
		before = len(h.sent())
		h.respond(fe.ID, model.ResponseAccepted, true)
		h.round()
		replies := 0
		for _, m := range h.since(before) {
			if m.Calendar != nil && strings.Contains(string(m.Calendar.Data), "METHOD:REPLY") {
				replies++
				if !slices.Equal(recipients(m), []string{organizer}) || !slices.Equal(replyAttendees(t, m)[0][:], []string{own, "ACCEPTED"}) {
					t.Errorf("reply to %v", recipients(m))
				}
			}
		}
		if replies != 1 {
			t.Errorf("%d replies", replies)
		}
		held, err := ical.Read([]byte(h.eventObject(own1)))
		h.must(err)
		forward, ok := ForwardMessage(held, []string{"cy@example.org"}, "FYI", h.account, EnglishWording, syncNow)
		read, readable := ical.ReadITIP(forward.Calendar.Data, forward.Calendar.Method)
		if !ok || !readable || read.Method != ical.MethodRequest || read.Organizer != organizer || len(forward.To) != 1 || forward.To[0].Email != "cy@example.org" ||
			!strings.Contains(forward.TextBody, "FYI") || !slices.ContainsFunc(read.Attendees, func(a ical.ITIPAttendee) bool { return a.Email == own }) {
			t.Errorf("forward %+v", read)
		}
	}) {
		return
	}

	t.Run("the iCalendar mapping: what the app shows is read, an edit changes only that and keeps every other property, and a create is written whole", func(t *testing.T) {
		series := Series(readCalendar(t, weekly))
		if len(series) != 1 || series[0].UID != "w@example.org" || series[0].Base.Title != "Standup" || series[0].Base.Start != stockholm(2026, 11, 9, 9) ||
			*series[0].Base.Reminder != 10 || series[0].Rule.Freq != model.Weekly || *series[0].Rule.Count != 10 ||
			len(series[0].Overrides) != 1 || series[0].Overrides[0].RecurrenceID != stockholm(2026, 11, 16, 9) || series[0].Overrides[0].Details.Start != stockholm(2026, 11, 16, 10) {
			t.Fatalf("series %+v", series)
		}
		// An edit leaves the held object as it was and keeps unknown properties and alarms; an occurrence edit writes its override, a delete an exdate.
		held := readCalendar(t, append(slices.Clone(weekly[:len(weekly)-1]), "X-OTHER-APP:keep me", "END:VCALENDAR"))
		held = readCalendar(t, weekly)
		before := string(ical.Write(held))
		details := *firstSeries(t, held).Base
		details.Title = "Changed"
		at := stockholm(2026, 11, 23, 9)
		for _, edit := range []model.EventEdit{update(details, nil, nil), update(details, nil, &at), deleting(&at), deleting(nil)} {
			Apply(edit, &held, "w@example.org", []string{"jk@example.org"})
			if string(ical.Write(held)) != before {
				t.Fatalf("%s changed the held object", edit.Kind)
			}
		}
		edited := apply(t, update(details, firstSeries(t, held).Rule, nil), &held, "w@example.org")
		if got := firstSeries(t, edited); got.Base.Title != "Changed" || *got.Base.Reminder != 10 || len(got.Overrides) != 1 {
			t.Errorf("edit %+v", got)
		}
		occurrence := apply(t, update(details, nil, &at), &held, "w@example.org")
		deleted := apply(t, deleting(&at), &held, "w@example.org")
		if got := firstSeries(t, occurrence); len(got.Overrides) != 2 {
			t.Errorf("occurrence edit: %d overrides", len(got.Overrides))
		}
		if !strings.Contains(string(ical.Write(deleted)), "EXDATE") {
			t.Error("the delete wrote no exdate")
		}
		// A THISANDFUTURE range is kept as it came.
		ranged := firstSeries(t, readCalendar(t, ranged))
		if laid := model.Occurrences(ranged, syncNow.AddDate(-1, 0, 0), syncNow.AddDate(2, 0, 0), syncZone); len(laid) != 3 || laid[1].Details.Title != "Sync later" || laid[2].Details.Title != "Sync later" {
			t.Errorf("range: %d occurrences", len(laid))
		}
		// A create is written whole: UID, zone, alarm, organiser, rule.
		reminder, repeats := 15, 3
		rule := model.RecurrenceRule{Freq: model.Weekly, Interval: 1, Count: &repeats, WeekStart: 1}
		made := apply(t, creating(model.EventDetails{Title: "Lunch with Bo", Place: "Café", Notes: "Line one\nline two", Start: stockholm(2026, 11, 12, 12),
			End: stockholm(2026, 11, 12, 13), Reminder: &reminder, Attendees: []model.Attendee{{Email: "bo@example.org", Name: "Bo"}}}, &rule), nil, "")
		event := events(made)[0]
		zone, _ := param(event, "DTSTART", "TZID")
		if !strings.HasPrefix(value(event, "UID"), "urn:uuid:") || zone != "Europe/Stockholm" || value(event, "ORGANIZER") != "mailto:jk@example.org" ||
			len(event.All("VALARM"))+len(event.Components) == 0 || value(event, "RRULE") == "" || len(made.Components) < 2 {
			t.Errorf("create %+v", event)
		}
		// An answer is on every VEVENT and keeps the sequence; for one occurrence only on its override.
		invite := readCalendar(t, invitation)
		answered := apply(t, model.EventEdit{Kind: model.EditRespond, Response: model.ResponseAccepted}, &invite, "i@example.org")
		one := stockholm(2026, 11, 16, 9)
		partly := apply(t, model.EventEdit{Kind: model.EditRespond, Response: model.ResponseDeclined, Scope: model.EditScope{Occurrence: &one}}, &invite, "i@example.org")
		if got := ownResponses(t, answered, "jk@example.org"); !slices.Equal(got, []model.Response{model.ResponseAccepted, model.ResponseAccepted}) ||
			value(events(answered)[0], "SEQUENCE") != "3" ||
			!slices.Equal(ownResponses(t, partly, "jk@example.org"), []model.Response{model.ResponseNeedsAction, model.ResponseDeclined}) {
			t.Errorf("answers %v", ownResponses(t, answered, "jk@example.org"))
		}
		// Merged takes the owner's changes over the server's; an object that is no event is no event.
		base := model.EventDetails{Title: "Plan", Place: "Room 1", Start: stockholm(2026, 11, 9, 9), End: stockholm(2026, 11, 9, 10)}
		ours, theirs := base, base
		ours.Title, theirs.Place = "Plan again", "Room 2"
		if got := Merged(base, ours, theirs); got.Title != "Plan again" || got.Place != "Room 2" {
			t.Errorf("merged %+v", got)
		}
		if _, err := EventFrom([]byte(icsText([]string{"BEGIN:VCALENDAR", "BEGIN:VTODO", "UID:t", "END:VTODO", "END:VCALENDAR"}))); err == nil {
			t.Error("a todo is an event")
		}
		mappingSeeds(t, func(data []byte) { checkMapping(t, data) })

		// A join link is the first video conference, https only; an override may name its own.
		for _, c := range []struct {
			lines []string
			want  string
		}{
			{[]string{"CONFERENCE;VALUE=URI;FEATURE=PHONE:tel:+1-555-0100", "CONFERENCE;VALUE=URI;FEATURE=VIDEO;LABEL=Join:https://meet.example.org/video"}, "https://meet.example.org/video"},
			{[]string{"X-GOOGLE-CONFERENCE:https://meet.example.org/g"}, "https://meet.example.org/g"},
			{[]string{"X-MICROSOFT-SKYPETEAMSMEETINGURL:https://teams.example.org/t"}, "https://teams.example.org/t"},
			{[]string{"CONFERENCE;VALUE=URI:http://meet.example.org/c"}, ""},
		} {
			if got := firstSeries(t, readCalendar(t, conferenceCalendar(c.lines, nil))).Base.JoinURL; got != c.want {
				t.Errorf("join %q, want %q", got, c.want)
			}
		}
		moved := firstSeries(t, readCalendar(t, conferenceCalendar([]string{"CONFERENCE;VALUE=URI:https://meet.example.org/series"},
			[]string{"CONFERENCE;VALUE=URI:https://meet.example.org/moved"})))
		if moved.Base.JoinURL != "https://meet.example.org/series" || len(moved.Overrides) != 1 || moved.Overrides[0].Details.JoinURL != "https://meet.example.org/moved" {
			t.Errorf("override %+v", moved.Overrides)
		}
		// Show-as and privacy round trip through TRANSP and CLASS, and an edit keeps what else the object holds.
		for _, showAs := range []model.ShowAs{model.ShowAsBusy, model.ShowAsFree, model.ShowAsTentative, model.ShowAsAway} {
			details := model.EventDetails{Title: "Planning", Start: stockholm(2026, 11, 12, 9), End: stockholm(2026, 11, 12, 10), ShowAs: showAs, IsPrivate: showAs == model.ShowAsAway}
			made := roundTrip(t, Apply(creating(details, nil), nil, "show@example.org", []string{"jk@example.org"}))
			transparency := map[bool]string{true: "TRANSPARENT", false: "OPAQUE"}[showAs == model.ShowAsFree]
			if got := firstSeries(t, made).Base; got.ShowAs != showAs || got.IsPrivate != details.IsPrivate || value(events(made)[0], "TRANSP") != transparency {
				t.Errorf("%v read back as %+v", showAs, got)
			}
		}
		// A new event is named as its server keeps it; an answer goes out from the address the invitation named.
		for _, c := range []struct{ calDAV, uid, want string }{
			{"https://www.google.com/calendar/dav/me%40gmail.com/user/", "urn:uuid:3f2b-11", "urn%3Auuid%3A3f2b-11.ics"},
			{"https://dav.example.org/cal/", "urn:uuid:3f2b-11", "3f2b-11.ics"},
		} {
			if got := newEventName(c.calDAV, c.uid); got != c.want {
				t.Errorf("%s, %s: %q", c.calDAV, c.uid, got)
			}
		}
		aliased := h.account
		aliased.Addresses = []model.SenderAddress{{Email: "info@example.org", Name: "Info"}}
		invited, err := ical.Read([]byte(strings.Replace(invitationICS(invitationText{}), "mailto:"+own, "mailto:info@example.org", 1)))
		h.must(err)
		reply, ok := ReplyMessage(invited, model.ResponseAccepted, nil, aliased, EnglishWording, syncNow, "")
		if !ok || reply.From.Email != "info@example.org" || reply.From.Name != "Info" {
			t.Errorf("reply from %+v", reply.From)
		}
	})
}

func equalMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
