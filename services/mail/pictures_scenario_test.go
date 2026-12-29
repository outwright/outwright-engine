// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// TestWhoVouchesForASendersPictures is whose word that a sender's domain is genuine lets its
// pictures be offered: only the verdict of the account's own server, over IMAP and JMAP and over
// Graph never, and only for a message held.
func TestWhoVouchesForASendersPictures(t *testing.T) {
	t.Parallel()
	imapRaw := []byte("Authentication-Results: outlook.office365.com; dmarc=pass header.from=example.org\r\n" +
		"Authentication-Results: spf.protection.outlook.com; dmarc=pass header.from=example.org\r\n" +
		"Received: from mx.sender.example by outlook.office365.com\r\n" +
		"From: bo@example.org\r\nSubject: Hej\r\n\r\nHello\r\n")
	over := func(via model.MailVia, host string) model.Account {
		return model.Account{MailVia: via, IMAP: model.Endpoint{Host: host}}
	}
	if !t.Run("an account is vouched for by its own server's verdict over IMAP and JMAP, by none over Graph or undecided", func(t *testing.T) {
		if got := dmarcVouched(imapRaw, over(model.MailViaIMAP, "imap.office365.com")); got != "example.org" {
			t.Errorf("over IMAP vouched %q", got)
		}
		for _, via := range []model.MailVia{"", model.MailViaGraph} {
			if got := dmarcVouched(imapRaw, over(via, "imap.office365.com")); got != "" {
				t.Errorf("%q vouched %q", via, got)
			}
		}
		raw := []byte("Authentication-Results: mail.example.org; dmarc=pass header.from=sender.example\r\n" +
			"From: bo@sender.example\r\n\r\nHello\r\n")
		jmap := over(model.MailViaJMAP, "imap.example.org")
		if got := dmarcVouched(raw, jmap); got != "sender.example" {
			t.Errorf("over JMAP vouched %q", got)
		}
		other := []byte("Authentication-Results: mx.elsewhere.example; dmarc=pass header.from=sender.example\r\n" +
			"From: bo@sender.example\r\n\r\nHello\r\n")
		if got := dmarcVouched(other, jmap); got != "" {
			t.Errorf("another server's verdict vouched %q", got)
		}
	}) {
		return
	}

	t.Run("a message's domain needs the message held and vouched", func(t *testing.T) {
		h := newHarness(t)
		h.imap.Deliver(mail("a"), "INBOX")
		c, _ := h.coordinator()
		c.RefreshAll(ctx())
		rows := h.rows(model.FolderInbox)
		if len(rows) != 1 || rows[0].HasBody {
			t.Fatalf("rows %+v", rows)
		}
		if _, err := c.VouchedDomain(ctx(), rows[0].ID); !errors.Is(err, ErrBodyNotHeld) {
			t.Errorf("not held: %v", err)
		}
		if _, err := c.Open(ctx(), rows[0].ID); err != nil {
			t.Fatal(err)
		}
		if _, err := c.VouchedDomain(ctx(), rows[0].ID); !errors.Is(err, ErrNotVouched) {
			t.Errorf("held, unvouched: %v", err)
		}
	})
}
