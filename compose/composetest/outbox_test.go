// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package composetest_test

import (
	"encoding/json"
	"testing"

	"github.com/outwright/outwright-engine/compose/composetest"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/protocol"
)

// Stopping a queued send is gated by the rule of the account the send is from: refused where the
// owner never lets agents delete in it, and the message still goes.
func TestPendingDiscardNamesItsAccount(t *testing.T) {
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
		imap.AddFolder(folder[0], folder[1])
	}
	d := composetest.Start(t, composetest.Options{IMAP: imap, SMTP: smtp, User: imapserver.User, Password: imapserver.Password, Allow: true})
	d.SetRule(t, "send", "always")
	letter := map[string]string{"to": "bo@example.org", "subject": "Lunch", "text": "Noon?", "send": protocol.BoolYes}
	if end := run(t, d, "mail.write", letter); end.Type != protocol.TypeResult {
		t.Fatalf("mail.write: %+v", end)
	}
	var list struct {
		Pending []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"pending"`
	}
	end := run(t, d, "mail.pending", nil)
	if json.Unmarshal(end.Payload, &list) != nil {
		t.Fatalf("mail.pending: %+v", end)
	}
	id := ""
	for _, p := range list.Pending {
		if p.Kind == "send" {
			id = p.ID
		}
	}
	if id == "" {
		t.Fatalf("no send waiting: %s", end.Payload)
	}
	d.SetRule(t, "delete", "never")
	if end := run(t, d, "mail.pending_discard", map[string]string{"id": id}); end.Type != protocol.TypeError || end.Code != protocol.CodeRefused {
		t.Errorf("mail.pending_discard: %+v", end)
	}
	d.Flush(t)
	if sent := smtp.Received(); len(sent) != 1 {
		t.Errorf("mailed %d", len(sent))
	}
}
