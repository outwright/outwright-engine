// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package composetest_test

import (
	"encoding/json"
	"testing"

	"github.com/outwright/outwright-engine/compose/composetest"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
)

// The open daemon on a server that offers JMAP syncs the account over it, by itself: the mail
// there is listed, and the account says the server offers JMAP.
func TestADaemonOnAJMAPServerSyncsOverJMAP(t *testing.T) {
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	jmap := jmapserver.New(t)
	jmap.AcceptPassword(imapserver.User, imapserver.Password)
	jmap.Deliver("Inbox", []byte("From: Ann <ann@example.org>\r\nTo: jk@example.org\r\nSubject: over jmap\r\n"+
		"Message-ID: <j@example.org>\r\nDate: Mon, 30 Nov 2026 10:00:00 +0000\r\n\r\nHello\r\n"))
	d := composetest.Start(t, composetest.Options{IMAP: imap, SMTP: smtp, JMAP: jmap, User: imapserver.User,
		Password: imapserver.Password, Allow: true})
	var list struct {
		Messages []struct {
			Subject string `json:"subject"`
		} `json:"messages"`
	}
	if end := run(t, d, "mail.list", nil); json.Unmarshal(end.Payload, &list) != nil || len(list.Messages) != 1 ||
		list.Messages[0].Subject != "over jmap" {
		t.Fatalf("the Inbox lists %s", end.Payload)
	}
	var accounts struct {
		Accounts []struct {
			JMAPOffered bool `json:"jmap_offered"`
		} `json:"accounts"`
	}
	if end := run(t, d, "accounts.list", nil); json.Unmarshal(end.Payload, &accounts) != nil || len(accounts.Accounts) != 1 ||
		!accounts.Accounts[0].JMAPOffered {
		t.Fatalf("the accounts list %s", end.Payload)
	}
}
