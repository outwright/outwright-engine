// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
	"github.com/outwright/outwright-engine/transport"
)

// An account brought here by a setup keeps its Notifications switch, and gets this computer's
// default signature in place of the other's default, which never moves this computer's own.
func TestASetupKeepsTheSwitchAndNeverMovesTheDefaultSignature(t *testing.T) {
	ctx := context.Background()
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	there, here := mailtest.New(t), mailtest.New(t)
	there.NoDAV()
	here.NoDAV()
	a := there.AddAccount(t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(imap.Host(), imap.Port()), mailtest.Loopback(smtp.Host(), smtp.Port()))
	if err := there.Accounts.Store.SetNotifies(ctx, a.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := there.Accounts.SetDefaultSignature(ctx, "Pat, there"); err != nil {
		t.Fatal(err)
	}
	if err := here.Accounts.SetDefaultSignature(ctx, "Pat, here"); err != nil {
		t.Fatal(err)
	}
	bundle, _, err := Setups(there.Accounts, there.Coordinator, nil, "Old Mac").Exchange.ExportBundle(ctx)
	if err != nil {
		t.Fatal(err)
	}
	exchange := Setups(here.Accounts, here.Coordinator, nil, "New Mac").Exchange
	report := exchange.Restore(ctx, exchange.Preview(ctx, bundle), nil, nil)
	if len(report.NotificationsOff) != 0 {
		t.Errorf("reported with the switch off: %+v", report.NotificationsOff)
	}
	list, err := here.Accounts.List(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("here %v %v", list, err)
	}
	if on, _ := here.Accounts.Store.Notifies(ctx, list[0].ID); !on {
		t.Error("the Notifications switch did not come along")
	}
	if list[0].Signature != "Pat, here" {
		t.Errorf("the signature here is %q", list[0].Signature)
	}
	if own, _ := here.Accounts.DefaultSignature(ctx); own != "Pat, here" {
		t.Errorf("this computer's default moved to %q", own)
	}
}

// The daemon acts on a setting at once: Focused off and mail.search's class filter gives
// everything; a new signature is in the next mail.write.
func TestTheDaemonActsOnASettingAtOnce(t *testing.T) {
	ctx := context.Background()
	var env *mailtest.Env
	d := newDaemonOnFakes(t, true, func(cfg *transport.Config, e *mailtest.Env) {
		env = e
		cfg.Settings = OpenSettings(e.Accounts, e.Coordinator, e.DAV, nil)
	})
	reg := OpenSettings(env.Accounts, env.Coordinator, env.DAV, nil)
	d.imap.AddFolder("Drafts", `\Drafts`)
	env.Sync(t)
	count := func(query string) int {
		t.Helper()
		end := d.run(t, "mail.search", map[string]string{"query": query, "limit": "100"})
		var page struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &page) != nil {
			t.Fatalf("search: %+v", end)
		}
		return len(page.Messages)
	}
	if n := count("is:other"); n != 0 {
		t.Fatalf("Other with Focused on: %d", n)
	}
	if _, err := reg.Set(ctx, "focused", json.RawMessage("false"), nil); err != nil {
		t.Fatal(err)
	}
	if n := count("is:other"); n != 10 {
		t.Errorf("Other with Focused off: %d of 10", n)
	}

	list, err := env.Accounts.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	yes := func(context.Context, protocol.Ask) error { return nil } // a signature is the owner's to change
	if _, err := reg.Set(ctx, "signature."+string(list[0].ID), json.RawMessage(`"Pat at work"`), yes); err != nil {
		t.Fatal(err)
	}
	end := d.run(t, "mail.write", map[string]string{"to": "bo@example.org", "subject": "Hej", "text": "Hello"})
	if end.Type != protocol.TypeResult {
		t.Fatalf("write: %+v", end)
	}
	id := strings.Trim(string(gjson(t, end.Payload, "draft")), `"`)
	read := d.run(t, "mail.read", map[string]string{"id": id})
	if !strings.Contains(string(read.Payload), "Pat at work") {
		t.Errorf("the new signature is not in the next message: %s", read.Payload)
	}
}

// gjson is one field of a JSON object.
func gjson(t *testing.T, payload json.RawMessage, field string) json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(payload, &m); err != nil {
		t.Fatalf("%s: %v", payload, err)
	}
	return m[field]
}
