// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"encoding/json"
	"testing"

	"github.com/outwright/outwright-engine/commands"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

// connectWithAlias adds the account sending from info@example.org beside its own.
func (f *fixture) connectWithAlias() {
	f.t.Helper()
	f.account = f.env.AddAccount(f.t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(f.imap.Host(), f.imap.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()),
		func(a *model.Account) { a.Addresses = []model.SenderAddress{{Email: "info@example.org", Name: "Info"}} })
}

func TestComposeAndWriteFromAnAlias(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Plans", id: "plans@example.org", to: "info@example.org", body: "Shall we meet?"})
	f.connectWithAlias()
	if a := f.compose(map[string]string{"kind": "reply", "id": f.idOf("Plans")}); a.From.Email != "info@example.org" || a.From.Name != "Info" {
		t.Fatalf("reply from %+v", a.From)
	}
	if a := f.compose(map[string]string{"kind": "new", "from": "info@example.org"}); a.From.Email != "info@example.org" {
		t.Fatalf("new from %+v", a.From)
	}
	if a := f.compose(map[string]string{"kind": "new"}); a.From.Email != imapserver.User {
		t.Fatalf("new without from: %+v", a.From)
	}
	f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Lunch", "text": "Noon?", "from": "info@example.org", "send": "yes"}, false)
	f.flush()
	if received := f.smtp.Received(); len(received) != 1 || received[0].From != "info@example.org" {
		t.Fatalf("received %+v", received)
	}
	if _, err := f.write(map[string]string{"to": "bo@example.org", "from": "other@example.org"}, false); code(err) != protocol.CodeResolveFailed {
		t.Fatalf("an address not the account's: %v", err)
	}
}

func TestTheQuestionNamesTheSender(t *testing.T) {
	f := newFixture(t)
	f.connectWithAlias()
	spec, _ := f.registry.Lookup("mail.write")
	ask := spec.Confirm(commands.Request{Params: map[string]string{"to": "bo@example.org", "from": "info@example.org", "send": "yes"}})
	var report map[string]any
	if err := json.Unmarshal(ask.Report, &report); err != nil || report["from"] != "info@example.org" {
		t.Fatalf("report %s", ask.Report)
	}
}
