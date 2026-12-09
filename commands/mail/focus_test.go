// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"sync"
	"testing"
	"time"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
)

// told records the mail broadcasts.
type told struct {
	mu      sync.Mutex
	changed map[model.FolderID][]model.MessageID
}

func (t *told) Mail(_ model.AccountID, folder model.FolderID, _, changed, _, _ []model.MessageID, _ int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.changed == nil {
		t.changed = map[model.FolderID][]model.MessageID{}
	}
	t.changed[folder] = append(t.changed[folder], changed...)
}
func (*told) Folders(model.AccountID, []model.FolderID, []model.FolderID, []model.FolderID)        {}
func (*told) Sync(model.AccountID, string, int, time.Time)                                         {}
func (*told) MailAhead(model.AccountID, model.FolderID, []model.MessageID, []model.MessageID, int) {}
func (*told) Gone(model.AccountID)                                                                 {}

// Moving a message's sender to Other (or Focused) sorts their mail there from now on, the mail
// already here with it, and tells the lists which messages changed.
func TestFocusSortsTheSenderAndTheirMail(t *testing.T) {
	events := &told{}
	f := newFixture(t, options{events: events})
	f.deliver(letter{subject: "First", from: "Bo Ek <bo@example.org>"})
	f.deliver(letter{subject: "Second", from: "Bo Ek <BO@example.org>"})
	f.deliver(letter{subject: "Other sender", from: "Eva <eva@example.org>"})
	f.connect()
	if err := f.env.Accounts.Store.SetOverride(ctx, "eva@example.org", model.InboxFocused); err != nil {
		t.Fatal(err)
	}

	a, _ := answer[mailcmd.FocusAnswer](f, "mail.focus", map[string]string{"message": f.idOf("Second"), "to": "other"}, "")
	if a.Moved != 2 {
		t.Errorf("moved %d", a.Moved)
	}
	if got := listSubjects(f.list(map[string]string{"focus": "other"}).Messages); got != "Second,First" {
		t.Errorf("Other lists %q", got)
	}
	inbox := f.env.Folder(t, f.account.ID, model.FolderInbox).ID
	events.mu.Lock()
	changed := len(events.changed[inbox])
	events.mu.Unlock()
	if changed != 2 {
		t.Errorf("told %d changed", changed)
	}

	f.deliver(letter{subject: "Third", from: "bo@example.org"})
	f.env.Sync(t)
	if got := listSubjects(f.list(map[string]string{"focus": "other"}).Messages); got != "Third,Second,First" {
		t.Errorf("new mail from the sender lists %q in Other", got)
	}
	if _, err := f.run("mail.focus", map[string]string{"sender": "bo@example.org", "to": "focused"}, ""); err != nil {
		t.Fatal(err)
	}
	if got := listSubjects(f.list(map[string]string{"focus": "other"}).Messages); got != "" {
		t.Errorf("back to Focused, Other lists %q", got)
	}
}

// A focus names a message or a sender, exactly one.
func TestFocusTakesAMessageOrASender(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "First"})
	f.connect()
	for _, params := range []map[string]string{
		{"to": "other"},
		{"message": f.idOf("First"), "sender": "bo@example.org", "to": "other"},
	} {
		if _, err := f.run("mail.focus", params, ""); code(err) != protocol.CodeResolveFailed {
			t.Errorf("%v: %v", params, err)
		}
	}
	if _, err := f.run("mail.focus", map[string]string{"message": "m999", "to": "other"}, ""); code(err) != protocol.CodeNotFound {
		t.Errorf("a message no one has: %v", err)
	}
}
