// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"slices"
	"strings"
	"testing"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

// picturesAllowed is whether reading the message with this subject says its pictures are
// downloaded without asking.
func (f *fixture) picturesAllowed(subject string) bool {
	f.t.Helper()
	a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": f.idOf(subject)}, "")
	if len(a.Messages) != 1 {
		f.t.Fatalf("read %d messages", len(a.Messages))
	}
	return a.Messages[0].PicturesAllowed
}

// vouched is the top of a message the owner's own server (the account's IMAP host) delivered with
// its From domain passing DMARC, in the order Stalwart writes it: Delivered-To, X-Spam-Status, its
// own Received line, its Authentication-Results, Received-SPF, then the earlier hop's Received.
func (f *fixture) vouched(domain string) []string {
	return []string{"Delivered-To: jk@example.org", "X-Spam-Status: No, score=0.1",
		"Received: from mx." + domain + " (mx." + domain + " [192.0.2.1])\r\n\tby " + f.imap.Host() +
			" (Stalwart) with ESMTPS id 1; Mon, 2 Nov 2026 09:00:00 +0000",
		"Authentication-Results: " + f.imap.Host() + "; spf=pass smtp.mailfrom=" + domain +
			"; dmarc=pass (p=reject) header.from=" + domain,
		"Received-SPF: pass (" + f.imap.Host() + ": domain of " + domain + " designates 192.0.2.1 as permitted sender)",
		"Received: from sender.local by mx." + domain + " with ESMTP; Mon, 2 Nov 2026 08:59:00 +0000"}
}

func (f *fixture) pictureSenders() []string {
	f.t.Helper()
	a, _ := answer[mailcmd.PictureSendersAnswer](f, "mail.picture_senders", nil, "")
	out := []string{}
	for _, s := range a.Senders {
		out = append(out, s.Sender)
	}
	return out
}

// Always downloading pictures from a message's sender, by their address or their domain, keeps
// them on the list, and from then on reading their mail says its pictures are downloaded; another
// sender's mail, and the sender's once they are taken off, is read as before.
func TestPicturesFromASenderOrADomainAreDownloadedFromThenOn(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "From Bo", from: "Bo Ek <Bo@Example.org>"})
	f.deliver(letter{subject: "From Bo again", from: "bo@example.org"})
	f.deliver(letter{subject: "From Eva", from: "Eva <eva@example.org>", headers: f.vouched("example.org")})
	f.deliver(letter{subject: "From the shop", from: "news@shop.example", headers: f.vouched("shop.example")})
	f.connect()
	if f.picturesAllowed("From Bo") {
		t.Fatal("pictures allowed before the owner said so")
	}

	a, _ := answer[mailcmd.PictureSenderAnswer](f, "mail.allow_pictures", map[string]string{"message": f.idOf("From Bo")}, "")
	if a.Sender != "bo@example.org" {
		t.Errorf("kept %q", a.Sender)
	}
	if !f.picturesAllowed("From Bo") || !f.picturesAllowed("From Bo again") || f.picturesAllowed("From Eva") {
		t.Error("by address, the sender's mail and only theirs is allowed")
	}
	// Its domain is taken from a message read here, as the app offers it on one open.
	_ = f.picturesAllowed("From the shop")
	if _, err := f.run("mail.allow_pictures", map[string]string{"message": f.idOf("From the shop"), "domain": protocol.BoolYes}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("mail.allow_pictures", map[string]string{"sender": "Example.ORG"}, ""); err != nil {
		t.Fatal(err)
	}
	if got := f.pictureSenders(); !slices.Equal(got, []string{"bo@example.org", "example.org", "shop.example"}) {
		t.Errorf("listed %q", got)
	}
	if !f.picturesAllowed("From Eva") {
		t.Error("by domain, the domain's mail is allowed")
	}

	for _, sender := range []string{"bo@example.org", "EXAMPLE.org"} {
		if _, err := f.run("mail.forget_pictures", map[string]string{"sender": sender}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if f.picturesAllowed("From Bo") || f.picturesAllowed("From Eva") || !f.picturesAllowed("From the shop") {
		t.Error("taken off, the sender's mail is read as before")
	}
	if got := f.pictureSenders(); !slices.Equal(got, []string{"shop.example"}) {
		t.Errorf("listed %q", got)
	}
}

// Mail in Junk or in the Trash never has its pictures downloaded unasked, whoever sent it.
func TestPicturesAreNeverAllowedInJunkOrTrash(t *testing.T) {
	f := newFixture(t)
	f.imap.AddFolder("Junk", `\Junk`)
	f.deliver(letter{subject: "Here"})
	f.deliverTo("Junk", letter{subject: "In Junk"})
	f.deliverTo("Trash", letter{subject: "In Trash"})
	f.connect()
	if _, err := f.run("mail.allow_pictures", map[string]string{"sender": "bo@example.org"}, ""); err != nil {
		t.Fatal(err)
	}
	if !f.picturesAllowed("Here") || f.picturesAllowed("In Junk") || f.picturesAllowed("In Trash") {
		t.Error("only the Inbox's mail is allowed")
	}
}

// Decrypted content that may have been changed on the way never fetches pictures, its sender on
// the list or not; with its integrity vouched for it does.
func TestPicturesAreNeverAllowedForContentChangedOnTheWay(t *testing.T) {
	sealed := "From: Bo Ek <bo@example.org>\r\nTo: jk@example.org\r\nSubject: ...\r\nDate: Mon, 02 Nov 2026 09:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=\"e\"\r\n\r\n" +
		"--e\r\nContent-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n--e\r\nContent-Type: application/octet-stream\r\n\r\n" +
		"-----BEGIN PGP MESSAGE-----\r\nxx\r\n-----END PGP MESSAGE-----\r\n--e--\r\n"
	inner := "From: Bo Ek <bo@example.org>\r\nTo: jk@example.org\r\nSubject: Budget\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n\r\n<img src=\"https://img.example.org/a.png\">\r\n"
	for _, integrity := range []bool{false, true} {
		p := &mailtest.Protection{Inner: []byte(inner), Facts: &model.ProtectionFacts{Decryption: model.Decrypted, ContentIntegrity: integrity}}
		f := newFixture(t, options{protections: []mailservice.Protection{p}})
		f.imap.Deliver([]byte(sealed), "INBOX")
		f.connect()
		if _, err := f.run("mail.allow_pictures", map[string]string{"sender": "bo@example.org"}, ""); err != nil {
			t.Fatal(err)
		}
		rows := f.search("").Messages
		if len(rows) != 1 {
			t.Fatalf("%d rows", len(rows))
		}
		a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": rows[0].ID}, "")
		if len(a.Messages) != 1 || a.Messages[0].PicturesAllowed != integrity {
			t.Errorf("integrity %v: %+v", integrity, a.Messages)
		}
	}
}

// Allowing takes a message or a sender, exactly one; text that is no address or domain, and a
// domain asked of a sender given as text, are refused; a message no one has is not found.
func TestAllowingPicturesTakesAMessageOrASender(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "First"})
	f.deliver(letter{subject: "Nobody", from: "undisclosed-recipients:;"})
	f.connect()
	for _, params := range []map[string]string{
		{},
		{"message": f.idOf("First"), "sender": "bo@example.org"},
		{"sender": "not an address"},
		{"sender": "localhost"},
		{"sender": "bo@example.org", "domain": protocol.BoolYes},
		{"message": f.idOf("Nobody")},
	} {
		if _, err := f.run("mail.allow_pictures", params, ""); code(err) != protocol.CodeResolveFailed {
			t.Errorf("%v: %v", params, err)
		}
	}
	if _, err := f.run("mail.allow_pictures", map[string]string{"message": "m999"}, ""); code(err) != protocol.CodeNotFound {
		t.Errorf("a message no one has: %v", err)
	}
	if got := f.pictureSenders(); len(got) != 0 {
		t.Errorf("listed %q", got)
	}
}

// The owner's own mail, in Sent and in Drafts, never has its pictures downloaded unasked: its
// From is the owner's.
func TestPicturesAreNeverAllowedInSentOrDrafts(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Here"})
	f.deliverTo("Sent", letter{subject: "Sent one"})
	f.deliverTo("Drafts", letter{subject: "A draft"})
	f.connect()
	if _, err := f.run("mail.allow_pictures", map[string]string{"sender": "bo@example.org"}, ""); err != nil {
		t.Fatal(err)
	}
	if !f.picturesAllowed("Here") || f.picturesAllowed("Sent one") || f.picturesAllowed("A draft") {
		t.Error("only the Inbox's mail is allowed")
	}
}

// A domain everyone gets mail at, or a public suffix, is refused, by message and as text; the
// sender's own address there is taken.
func TestASharedDomainIsRefused(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "From Gmail", from: "bo@gmail.com"})
	f.connect()
	for _, params := range []map[string]string{
		{"message": f.idOf("From Gmail"), "domain": protocol.BoolYes},
		{"sender": "gmail.com"},
		{"sender": "co.uk"},
		{"sender": "hotmail.co.uk"},
	} {
		if _, err := f.run("mail.allow_pictures", params, ""); code(err) != protocol.CodeResolveFailed {
			t.Errorf("%v: %v", params, err)
		}
	}
	if _, err := f.run("mail.allow_pictures", map[string]string{"message": f.idOf("From Gmail")}, ""); err != nil {
		t.Fatal(err)
	}
	if got := f.pictureSenders(); !slices.Equal(got, []string{"bo@gmail.com"}) {
		t.Errorf("listed %q", got)
	}
}

// Reading a message says what Always download may offer for it: its sender's address, and their
// domain when the list would keep it; nothing in Junk.
func TestReadSaysWhatMayBeOffered(t *testing.T) {
	f := newFixture(t)
	f.imap.AddFolder("Junk", `\Junk`)
	f.deliver(letter{subject: "From the shop", from: "News <News@Shop.example>", headers: f.vouched("shop.example")})
	f.deliver(letter{subject: "From Gmail", from: "bo@gmail.com"})
	f.deliverTo("Junk", letter{subject: "Spam"})
	f.connect()
	read := func(subject string) mailcmd.Message {
		a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": f.idOf(subject)}, "")
		return a.Messages[0]
	}
	if m := read("From the shop"); m.PicturesAddress != "news@shop.example" || m.PicturesDomain != "shop.example" {
		t.Errorf("shop offers %q %q", m.PicturesAddress, m.PicturesDomain)
	}
	if m := read("From Gmail"); m.PicturesAddress != "bo@gmail.com" || m.PicturesDomain != "" {
		t.Errorf("Gmail offers %q %q", m.PicturesAddress, m.PicturesDomain)
	}
	if m := read("Spam"); m.PicturesAddress != "" || m.PicturesDomain != "" {
		t.Errorf("Junk offers %q %q", m.PicturesAddress, m.PicturesDomain)
	}
}

// A domain in Unicode and the same domain in IDNA's ASCII are one: kept as either, mail from
// either is allowed.
func TestAnIDNADomainMatchesInEitherForm(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Unicode", from: "bo@exämple.se", headers: f.vouched("exämple.se")})
	f.deliver(letter{subject: "ASCII", from: "eva@xn--exmple-cua.se", headers: f.vouched("xn--exmple-cua.se")})
	f.connect()
	a, _ := answer[mailcmd.PictureSenderAnswer](f, "mail.allow_pictures", map[string]string{"sender": "Exämple.se"}, "")
	if a.Sender != "xn--exmple-cua.se" {
		t.Errorf("kept %q", a.Sender)
	}
	if !f.picturesAllowed("Unicode") || !f.picturesAllowed("ASCII") {
		t.Error("the domain in either form is allowed")
	}
	if _, err := f.run("mail.forget_pictures", map[string]string{"sender": "xn--exmple-cua.se"}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("mail.allow_pictures", map[string]string{"message": f.idOf("ASCII")}, ""); err != nil {
		t.Fatal(err)
	}
	if f.picturesAllowed("Unicode") {
		t.Error("another address at the domain is allowed")
	}
	if got := f.pictureSenders(); !slices.Equal(got, []string{"eva@xn--exmple-cua.se"}) {
		t.Errorf("listed %q", got)
	}
}

// Mail in Archive and in a folder of the owner's own allows its sender's pictures as the Inbox's
// does.
func TestPicturesAreAllowedInArchiveAndOtherFolders(t *testing.T) {
	f := newFixture(t)
	f.imap.AddFolder("Projects", "")
	f.deliverTo("Archive", letter{subject: "Archived"})
	f.deliverTo("Projects", letter{subject: "Filed"})
	f.connect()
	if _, err := f.run("mail.allow_pictures", map[string]string{"sender": "bo@example.org"}, ""); err != nil {
		t.Fatal(err)
	}
	if !f.picturesAllowed("Archived") || !f.picturesAllowed("Filed") {
		t.Error("Archive and Projects are not allowed")
	}
}

// Text the list would not keep now is still taken off it: forgetting never fails on it.
func TestForgettingTakesTextTheListWouldNotKeep(t *testing.T) {
	f := newFixture(t)
	for _, sender := range []string{"gmail.com", " Co.UK ", "b\u200bo@example.org"} {
		if _, err := f.run("mail.forget_pictures", map[string]string{"sender": sender}, ""); err != nil {
			t.Errorf("%q: %v", sender, err)
		}
	}
}

// A sender at a domain in Unicode is keyed by its ASCII form and shown in Unicode, in the list
// and in what a read offers; a lookalike that mixes scripts is shown as its ASCII form.
func TestAnIDNSenderIsShownInUnicode(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Unicode", from: "Åsa@Exämple.se", headers: f.vouched("exämple.se")})
	f.deliver(letter{subject: "Lookalike", from: "bo@xn--pple-43d.com"})
	f.connect()
	a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": f.idOf("Unicode")}, "")
	m := a.Messages[0]
	if m.PicturesAddress != "åsa@xn--exmple-cua.se" || m.PicturesDomain != "xn--exmple-cua.se" ||
		m.PicturesAddressShown != "åsa@exämple.se" || m.PicturesDomainShown != "exämple.se" {
		t.Errorf("offers %q %q, shown %q %q", m.PicturesAddress, m.PicturesDomain, m.PicturesAddressShown, m.PicturesDomainShown)
	}
	b, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": f.idOf("Lookalike")}, "")
	if l := b.Messages[0]; l.PicturesAddressShown != "" || l.PicturesDomainShown != "" {
		t.Errorf("a lookalike shown as %q %q", l.PicturesAddressShown, l.PicturesDomainShown)
	}
	if _, err := f.run("mail.allow_pictures", map[string]string{"message": f.idOf("Unicode"), "domain": protocol.BoolYes}, ""); err != nil {
		t.Fatal(err)
	}
	list, _ := answer[mailcmd.PictureSendersAnswer](f, "mail.picture_senders", nil, "")
	if len(list.Senders) != 1 || list.Senders[0].Sender != "xn--exmple-cua.se" || list.Senders[0].Shown != "exämple.se" {
		t.Errorf("listed %+v", list.Senders)
	}
}

// A domain on the list allows a message's pictures only when the owner's own server vouches it
// passed DMARC for that domain: its topmost verdict, under its own authserv-id, dmarc=pass, for
// the From's domain. A forged verdict lower down, another server's, a fail or none, a pass for
// another domain, and no header at all allow nothing; an address on the list still does.
func TestADomainAllowsOnlyWhatTheOwnersServerVouchesFor(t *testing.T) {
	f := newFixture(t)
	own := f.imap.Host()
	verdict := func(id, result, from string) string {
		return "Authentication-Results: " + id + "; dmarc=" + result + " header.from=" + from
	}
	f.deliver(letter{subject: "Vouched", headers: f.vouched("example.org")})
	f.deliver(letter{subject: "Folded", headers: []string{"Authentication-Results: " + strings.ToUpper(own) +
		" (the owner's (own) server);\r\n\tDMARC = Pass (p=none)\r\n Header.From=\"Example.ORG\""}})
	f.deliver(letter{subject: "None"})
	f.deliver(letter{subject: "Forged below", headers: []string{verdict(own, "fail", "example.org"), verdict(own, "pass", "example.org")}})
	f.deliver(letter{subject: "Another server", headers: []string{verdict("mx.elsewhere.example", "pass", "example.org")}})
	f.deliver(letter{subject: "A fail", headers: []string{verdict(own, "fail", "example.org")}})
	f.deliver(letter{subject: "No policy", headers: []string{verdict(own, "none", "example.org")}})
	f.deliver(letter{subject: "Another domain", headers: []string{verdict(own, "pass", "elsewhere.example")}})
	f.deliver(letter{subject: "From the listed address", from: "eva@example.org"})
	f.connect()
	if _, err := f.run("mail.allow_pictures", map[string]string{"sender": "example.org"}, ""); err != nil {
		t.Fatal(err)
	}
	if !f.picturesAllowed("Vouched") || !f.picturesAllowed("Folded") {
		t.Error("a vouched message is not allowed")
	}
	for _, subject := range []string{"None", "Forged below", "Another server", "A fail", "No policy", "Another domain",
		"From the listed address"} {
		if f.picturesAllowed(subject) {
			t.Errorf("%s: allowed by the domain", subject)
		}
	}
	if _, err := f.run("mail.allow_pictures", map[string]string{"sender": "eva@example.org"}, ""); err != nil {
		t.Fatal(err)
	}
	if !f.picturesAllowed("From the listed address") {
		t.Error("an address on the list, unvouched, is not allowed")
	}
}

// The domain is offered, and taken by message, only for a message the owner's server vouches for.
func TestADomainIsOfferedOnlyForAVouchedMessage(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Vouched", from: "news@shop.example", headers: f.vouched("shop.example")})
	f.deliver(letter{subject: "Unvouched", from: "news@shop.example"})
	f.connect()
	read := func(subject string) mailcmd.Message {
		a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": f.idOf(subject)}, "")
		return a.Messages[0]
	}
	if m := read("Vouched"); m.PicturesAddress != "news@shop.example" || m.PicturesDomain != "shop.example" {
		t.Errorf("vouched offers %q %q", m.PicturesAddress, m.PicturesDomain)
	}
	if m := read("Unvouched"); m.PicturesAddress != "news@shop.example" || m.PicturesDomain != "" {
		t.Errorf("unvouched offers %q %q", m.PicturesAddress, m.PicturesDomain)
	}
	if _, err := f.run("mail.allow_pictures", map[string]string{"message": f.idOf("Unvouched"), "domain": protocol.BoolYes}, ""); code(err) != protocol.CodeResolveFailed {
		t.Errorf("by an unvouched message: %v", err)
	}
	if _, err := f.run("mail.allow_pictures", map[string]string{"message": f.idOf("Vouched"), "domain": protocol.BoolYes}, ""); err != nil {
		t.Fatal(err)
	}
	if !f.picturesAllowed("Vouched") || f.picturesAllowed("Unvouched") {
		t.Error("the domain allows the vouched message alone")
	}
}

// Taking a domain by message reads the message's own headers alone: one not held here yet, and
// one in Junk, are refused, and nothing is kept.
func TestADomainByMessageNeedsTheMessageHeldAndNotInJunk(t *testing.T) {
	f := newFixture(t)
	f.imap.AddFolder("Junk", `\Junk`)
	f.deliver(letter{subject: "Not read", from: "news@shop.example", headers: f.vouched("shop.example")})
	f.deliverTo("Junk", letter{subject: "In Junk", from: "news@spam.example", headers: f.vouched("spam.example")})
	f.connect()
	_ = f.picturesAllowed("In Junk")
	for _, subject := range []string{"Not read", "In Junk"} {
		if _, err := f.run("mail.allow_pictures", map[string]string{"message": f.idOf(subject), "domain": protocol.BoolYes}, ""); code(err) != protocol.CodeResolveFailed {
			t.Errorf("%s: %v", subject, err)
		}
	}
	if got := f.pictureSenders(); len(got) != 0 {
		t.Errorf("listed %q", got)
	}
	_ = f.picturesAllowed("Not read")
	if _, err := f.run("mail.allow_pictures", map[string]string{"message": f.idOf("Not read"), "domain": protocol.BoolYes}, ""); err != nil {
		t.Errorf("read, the domain is refused: %v", err)
	}
}

// A pass under another server's authserv-id vouches for nothing, wherever it sits: its domain
// neither allows the message nor is offered; the owner's server's own pass, in Stalwart's order,
// does.
func TestAPassOfAnotherServerDoesNotVouch(t *testing.T) {
	f := newFixture(t)
	own := "Received: from mx.sender.example by " + f.imap.Host() + "; Mon, 2 Nov 2026 09:00:00 +0000"
	foreign := "Authentication-Results: mx.google.com; dmarc=pass header.from=example.org"
	f.deliver(letter{subject: "Foreign", headers: []string{"Delivered-To: jk@example.org", own, foreign}})
	f.deliver(letter{subject: "Real", headers: f.vouched("example.org")})
	f.connect()
	if _, err := f.run("mail.allow_pictures", map[string]string{"sender": "example.org"}, ""); err != nil {
		t.Fatal(err)
	}
	if f.picturesAllowed("Foreign") || !f.picturesAllowed("Real") {
		t.Error("another server's pass allows, or the owner's does not")
	}
	a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": f.idOf("Foreign")}, "")
	if a.Messages[0].PicturesDomain != "" {
		t.Errorf("another server's pass offers %q", a.Messages[0].PicturesDomain)
	}
}
