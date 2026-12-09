// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"testing"
	"time"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
)

// notifications switches the account's Notifications on, as the settings do.
func (f *fixture) notifications(on bool) {
	f.t.Helper()
	if err := f.env.Accounts.Store.SetNotifies(ctx, f.account.ID, on); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) notices() mailcmd.NoticesAnswer {
	f.t.Helper()
	got, _ := answer[mailcmd.NoticesAnswer](f, "mail.new_notices", nil, "")
	return got
}

// Turning notifications on announces nothing already in the Inbox; what comes after is answered
// once, with who sent it and its subject.
func TestNotificationsOnSetsMark(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "already here"})
	f.connect()
	f.env.Sync(t)
	f.notifications(true)
	if got := f.notices(); len(got.Notices) != 0 {
		t.Fatalf("announced what was there: %+v", got)
	}
	f.deliver(letter{subject: "new one", from: "Bo Ek <bo@example.org>", at: time.Now()})
	f.env.Sync(t)
	got := f.notices()
	if len(got.Notices) != 1 || got.Notices[0].Subject != "new one" || got.Notices[0].From.Name != "Bo Ek" ||
		got.Notices[0].Account != string(f.account.ID) || got.Notices[0].Message == "" {
		t.Fatalf("notices %+v", got)
	}
	if again := f.notices(); len(again.Notices) != 0 {
		t.Fatalf("answered twice: %+v", again)
	}
}

// With notifications off nothing is answered.
func TestNewNoticesOffAnswersNothing(t *testing.T) {
	f := newFixture(t)
	f.connect()
	f.env.Sync(t)
	f.notifications(true)
	f.notifications(false)
	f.deliver(letter{subject: "quiet"})
	f.env.Sync(t)
	if got := f.notices(); len(got.Notices) != 0 {
		t.Fatalf("notices with notifications off: %+v", got)
	}
}

// The command is the app's: an agent is never offered it.
func TestNewNoticesNotForAgents(t *testing.T) {
	f := newFixture(t)
	spec, _, err := f.registry.Resolve("mail.new_notices", nil)
	if err != nil || !spec.NotForAgents {
		t.Fatalf("spec %+v, err %v", spec.Command, err)
	}
}
