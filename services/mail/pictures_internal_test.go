// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// An account over IMAP is vouched for by its own server's verdict; one over Graph by none, whatever
// its headers say, so a domain there never allows pictures and is never offered.
func TestOnlyAnIMAPAccountsServerVouches(t *testing.T) {
	t.Parallel()
	raw := []byte("Authentication-Results: outlook.office365.com; dmarc=pass header.from=example.org\r\n" +
		"Authentication-Results: spf.protection.outlook.com; dmarc=pass header.from=example.org\r\n" +
		"Received: from mx.sender.example by outlook.office365.com\r\n" +
		"From: bo@example.org\r\nSubject: Hej\r\n\r\nHello\r\n")
	imap := model.Account{MailVia: model.MailViaIMAP, IMAP: model.Endpoint{Host: "imap.office365.com"}}
	if got := dmarcVouched(raw, imap); got != "example.org" {
		t.Errorf("over IMAP vouched %q", got)
	}
	graph := imap
	graph.MailVia = model.MailViaGraph
	if got := dmarcVouched(raw, graph); got != "" {
		t.Errorf("over Graph vouched %q", got)
	}
}

// Taking a message's domain reads the message held: one not held yet is ErrBodyNotHeld, and once
// held, with no verdict of its server's, ErrNotVouched.
func TestAMessagesDomainNeedsItHeldAndVouched(t *testing.T) {
	t.Parallel()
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
}

// Only an account whose mail comes over IMAP or JMAP is vouched for: one over Graph, or kept before
// its way was decided (""), by none.
func TestAnAccountNotOverIMAPIsVouchedForByNone(t *testing.T) {
	t.Parallel()
	raw := []byte("Authentication-Results: imap.example.org; dmarc=pass header.from=example.org\r\n" +
		"From: bo@example.org\r\n\r\nHello\r\n")
	for _, via := range []model.MailVia{"", model.MailViaGraph} {
		account := model.Account{MailVia: via, IMAP: model.Endpoint{Host: "imap.example.org"}}
		if got := dmarcVouched(raw, account); got != "" {
			t.Errorf("%q vouched %q", via, got)
		}
	}
}

// An account whose mail comes over JMAP is vouched for as one over IMAP is: by its own server's
// verdict (the same server, under the account's host), so a domain on the list keeps working when
// the account moves to JMAP.
func TestAJMAPAccountIsVouchedForByItsOwnServer(t *testing.T) {
	t.Parallel()
	raw := []byte("Authentication-Results: mail.example.org; dmarc=pass header.from=sender.example\r\n" +
		"From: bo@sender.example\r\n\r\nHello\r\n")
	account := model.Account{MailVia: model.MailViaJMAP, IMAP: model.Endpoint{Host: "imap.example.org"}}
	if got := dmarcVouched(raw, account); got != "sender.example" {
		t.Errorf("over JMAP vouched %q", got)
	}
	other := []byte("Authentication-Results: mx.elsewhere.example; dmarc=pass header.from=sender.example\r\n" +
		"From: bo@sender.example\r\n\r\nHello\r\n")
	if got := dmarcVouched(other, account); got != "" {
		t.Errorf("over JMAP another server's verdict vouched %q", got)
	}
}
