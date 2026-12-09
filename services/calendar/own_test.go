// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/model"
)

const alias = "info@example.org"

func aliasAccount() model.Account {
	a := testAccount()
	a.Addresses = []model.SenderAddress{{Email: alias, Name: "Info"}}
	return a
}

// An answer to an invitation sent to an extra address goes out from it, as that attendee.
func TestAnswerFromAttendeeAddress(t *testing.T) {
	c, err := ical.Read([]byte(strings.Replace(invitationICS(invitationText{}), "mailto:"+own, "mailto:"+alias, 1)))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := ReplyMessage(c, model.ResponseAccepted, nil, aliasAccount(), EnglishWording, syncNow, "")
	if !ok {
		t.Fatal("no reply")
	}
	equal(t, m.From.Email, alias, "from")
	equal(t, m.From.Name, "Info", "from name")
	expect(t, strings.HasSuffix(m.MessageID, "@example.org"), "message id %q", m.MessageID)
	reply, err := ical.Read(m.Calendar.Data)
	if err != nil {
		t.Fatal(err)
	}
	event, ok := firstEvent(reply)
	expect(t, ok, "no event")
	attendees := event.All("ATTENDEE")
	expect(t, len(attendees) == 1 && strings.EqualFold(attendees[0].Value, "mailto:"+alias), "attendees %+v", attendees)
}

// An invitation mailed to an extra address is the owner's to answer.
func TestInvitationToExtraAddress(t *testing.T) {
	h := withMeetings(t, meetOptions{addresses: []model.SenderAddress{{Email: alias}}})
	h.receive(inviteMail(invite(inviteText{attendees: []string{alias}}), mailText{}), "INBOX")
	e := h.onlyEvent()
	expect(t, e.IsInvitation, "not an invitation")
	expect(t, e.IsTentative, "not tentative")
}
