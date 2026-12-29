// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"slices"
	"strings"
	"testing"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/protocol"
)

// picturesAllowed is whether reading the message with this subject says its pictures are
// downloaded without asking.
func (f *fixture) picturesAllowed(subject string) bool {
	f.t.Helper()
	m, _ := f.readOne(subject)
	return m.PicturesAllowed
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

func (f *fixture) allowPictures(params map[string]string) error {
	f.t.Helper()
	_, err := f.run("mail.allow_pictures", params, "")
	return err
}

func (f *fixture) forgetPictures(senders ...string) {
	f.t.Helper()
	for _, s := range senders {
		if _, err := f.run("mail.forget_pictures", map[string]string{"sender": s}, ""); err != nil {
			f.t.Fatal(err)
		}
	}
}

// Pictures in a message are downloaded unasked only from a sender or a domain the owner said so
// of: by address or domain, for the folders mail lives in, only what the owner's own server
// vouches for, and never for what is junk, phishing or the owner's own.
func TestPicturesAreDownloadedOnlyFromWhomTheOwnerSaid(t *testing.T) {
	f := newFixture(t)
	own := f.imap.Host()
	verdict := func(id, result, from string) string {
		return "Authentication-Results: " + id + "; dmarc=" + result + " header.from=" + from
	}
	f.imap.AddFolder("Junk", `\Junk`)
	f.imap.AddFolder("Projects", "")
	// Step 1.
	f.deliver(letter{subject: "From Bo", from: "Bo Ek <Bo@Example.org>"})
	f.deliver(letter{subject: "From Bo again", from: "bo@example.org"})
	f.deliver(letter{subject: "From Eva", from: "Eva <eva@example.org>", headers: f.vouched("example.org")})
	f.deliver(letter{subject: "From the shop", from: "news@shop.example", headers: f.vouched("shop.example")})
	// Step 2.
	folk := "Folk <folk@folders.example>"
	f.deliver(letter{subject: "Here", from: folk})
	f.deliverTo("Junk", letter{subject: "In Junk", from: folk})
	f.deliverTo("Trash", letter{subject: "In Trash", from: folk})
	f.deliverTo("Sent", letter{subject: "Sent one", from: folk})
	f.deliverTo("Drafts", letter{subject: "A draft", from: folk})
	f.deliverTo("Archive", letter{subject: "Archived", from: folk})
	f.deliverTo("Projects", letter{subject: "Filed", from: folk})
	// Step 3.
	f.deliver(letter{subject: "First", from: "r@refuse.example"})
	f.deliver(letter{subject: "Nobody", from: "undisclosed-recipients:;"})
	f.deliver(letter{subject: "From Gmail", from: "bo@gmail.com"})
	// Step 4.
	f.deliver(letter{subject: "Shop vouched", from: "News <News@Shop.example>", headers: f.vouched("shop.example")})
	f.deliver(letter{subject: "Shop unvouched", from: "news@shop.example"})
	f.deliverTo("Junk", letter{subject: "Spam"})
	f.deliver(letter{subject: "Not read", from: "news@other.example", headers: f.vouched("other.example")})
	f.deliverTo("Junk", letter{subject: "Junk vouched", from: "news@spam.example", headers: f.vouched("spam.example")})
	// Step 5.
	f.deliver(letter{subject: "Unicode", from: "bo@exämple.se", headers: f.vouched("exämple.se")})
	f.deliver(letter{subject: "ASCII", from: "eva@xn--exmple-cua.se", headers: f.vouched("xn--exmple-cua.se")})
	f.deliver(letter{subject: "Åsa", from: "Åsa@Exämple.se", headers: f.vouched("exämple.se")})
	f.deliver(letter{subject: "Lookalike", from: "bo@xn--pple-43d.com"})
	// Step 6.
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
	f.deliver(letter{subject: "Foreign", headers: []string{"Delivered-To: jk@example.org",
		"Received: from mx.sender.example by " + own + "; Mon, 2 Nov 2026 09:00:00 +0000",
		"Authentication-Results: mx.google.com; dmarc=pass header.from=example.org"}})
	f.connect()

	if !t.Run("a sender, by address or domain, keeps its pictures downloaded from then on, and taken off it is read as before", func(t *testing.T) {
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
		// A domain is taken from a message read here, as the app offers it on one open.
		_ = f.picturesAllowed("From the shop")
		if err := f.allowPictures(map[string]string{"message": f.idOf("From the shop"), "domain": protocol.BoolYes}); err != nil {
			t.Fatal(err)
		}
		if err := f.allowPictures(map[string]string{"sender": "Example.ORG"}); err != nil {
			t.Fatal(err)
		}
		if got := f.pictureSenders(); !slices.Equal(got, []string{"bo@example.org", "example.org", "shop.example"}) {
			t.Errorf("listed %q", got)
		}
		if !f.picturesAllowed("From Eva") {
			t.Error("by domain, the domain's mail is allowed")
		}
		f.forgetPictures("bo@example.org", "EXAMPLE.org")
		if f.picturesAllowed("From Bo") || f.picturesAllowed("From Eva") || !f.picturesAllowed("From the shop") {
			t.Error("taken off, the sender's mail is read as before")
		}
		f.forgetPictures("shop.example")
		if got := f.pictureSenders(); len(got) != 0 {
			t.Errorf("listed %q", got)
		}
	}) {
		return
	}
	if !t.Run("pictures are allowed in the Inbox, Archive and the owner's folders, and never in Junk, Trash, Sent or Drafts", func(t *testing.T) {
		if err := f.allowPictures(map[string]string{"sender": "folk@folders.example"}); err != nil {
			t.Fatal(err)
		}
		for subject, want := range map[string]bool{"Here": true, "Archived": true, "Filed": true, "In Junk": false, "In Trash": false, "Sent one": false, "A draft": false} {
			if got := f.picturesAllowed(subject); got != want {
				t.Errorf("%s: allowed %v, want %v", subject, got, want)
			}
		}
		f.forgetPictures("folk@folders.example")
	}) {
		return
	}
	if !t.Run("allowing takes a message or a sender, refuses what is no address or domain and a domain everyone gets mail at, and forgetting takes any text", func(t *testing.T) {
		for _, params := range []map[string]string{
			{},
			{"message": f.idOf("First"), "sender": "r@refuse.example"},
			{"sender": "not an address"},
			{"sender": "localhost"},
			{"sender": "r@refuse.example", "domain": protocol.BoolYes},
			{"message": f.idOf("Nobody")},
			{"message": f.idOf("From Gmail"), "domain": protocol.BoolYes},
			{"sender": "gmail.com"},
			{"sender": "co.uk"},
			{"sender": "hotmail.co.uk"},
		} {
			if err := f.allowPictures(params); code(err) != protocol.CodeResolveFailed {
				t.Errorf("%v: %v", params, err)
			}
		}
		if err := f.allowPictures(map[string]string{"message": "m999"}); code(err) != protocol.CodeNotFound {
			t.Errorf("a message no one has: %v", err)
		}
		if got := f.pictureSenders(); len(got) != 0 {
			t.Errorf("listed %q", got)
		}
		if err := f.allowPictures(map[string]string{"message": f.idOf("From Gmail")}); err != nil {
			t.Fatal(err)
		}
		if got := f.pictureSenders(); !slices.Equal(got, []string{"bo@gmail.com"}) {
			t.Errorf("listed %q", got)
		}
		f.forgetPictures("bo@gmail.com", "gmail.com", " Co.UK ", "b​o@example.org")
	}) {
		return
	}
	if !t.Run("a read says what may be offered: the address, and the domain only when the owner's server vouches for the message and the list would keep it", func(t *testing.T) {
		if m, _ := f.readOne("Shop vouched"); m.PicturesAddress != "news@shop.example" || m.PicturesDomain != "shop.example" {
			t.Errorf("vouched offers %q %q", m.PicturesAddress, m.PicturesDomain)
		}
		if m, _ := f.readOne("Shop unvouched"); m.PicturesAddress != "news@shop.example" || m.PicturesDomain != "" {
			t.Errorf("unvouched offers %q %q", m.PicturesAddress, m.PicturesDomain)
		}
		if m, _ := f.readOne("From Gmail"); m.PicturesAddress != "bo@gmail.com" || m.PicturesDomain != "" {
			t.Errorf("Gmail offers %q %q", m.PicturesAddress, m.PicturesDomain)
		}
		if m, _ := f.readOne("Spam"); m.PicturesAddress != "" || m.PicturesDomain != "" {
			t.Errorf("Junk offers %q %q", m.PicturesAddress, m.PicturesDomain)
		}
		if err := f.allowPictures(map[string]string{"message": f.idOf("Shop unvouched"), "domain": protocol.BoolYes}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("by an unvouched message: %v", err)
		}
		if err := f.allowPictures(map[string]string{"message": f.idOf("Shop vouched"), "domain": protocol.BoolYes}); err != nil {
			t.Fatal(err)
		}
		if !f.picturesAllowed("Shop vouched") || f.picturesAllowed("Shop unvouched") {
			t.Error("the domain allows the vouched message alone")
		}
		f.forgetPictures("shop.example")
		// The message's own headers alone are read: one not held yet, and one in Junk, are refused.
		for _, subject := range []string{"Not read", "Junk vouched"} {
			if err := f.allowPictures(map[string]string{"message": f.idOf(subject), "domain": protocol.BoolYes}); code(err) != protocol.CodeResolveFailed {
				t.Errorf("%s: %v", subject, err)
			}
		}
		if got := f.pictureSenders(); len(got) != 0 {
			t.Errorf("listed %q", got)
		}
		_ = f.picturesAllowed("Not read")
		if err := f.allowPictures(map[string]string{"message": f.idOf("Not read"), "domain": protocol.BoolYes}); err != nil {
			t.Errorf("read, the domain is refused: %v", err)
		}
		f.forgetPictures("other.example")
	}) {
		return
	}
	if !t.Run("a domain in Unicode and in IDNA's ASCII are one, a sender is shown in Unicode, and a lookalike is shown as its ASCII form", func(t *testing.T) {
		a, _ := answer[mailcmd.PictureSenderAnswer](f, "mail.allow_pictures", map[string]string{"sender": "Exämple.se"}, "")
		if a.Sender != "xn--exmple-cua.se" {
			t.Errorf("kept %q", a.Sender)
		}
		if !f.picturesAllowed("Unicode") || !f.picturesAllowed("ASCII") {
			t.Error("the domain in either form is allowed")
		}
		f.forgetPictures("xn--exmple-cua.se")
		if err := f.allowPictures(map[string]string{"message": f.idOf("ASCII")}); err != nil {
			t.Fatal(err)
		}
		if f.picturesAllowed("Unicode") {
			t.Error("another address at the domain is allowed")
		}
		if got := f.pictureSenders(); !slices.Equal(got, []string{"eva@xn--exmple-cua.se"}) {
			t.Errorf("listed %q", got)
		}
		f.forgetPictures("eva@xn--exmple-cua.se")
		m, _ := f.readOne("Åsa")
		if m.PicturesAddress != "åsa@xn--exmple-cua.se" || m.PicturesDomain != "xn--exmple-cua.se" ||
			m.PicturesAddressShown != "åsa@exämple.se" || m.PicturesDomainShown != "exämple.se" {
			t.Errorf("offers %q %q, shown %q %q", m.PicturesAddress, m.PicturesDomain, m.PicturesAddressShown, m.PicturesDomainShown)
		}
		if l, _ := f.readOne("Lookalike"); l.PicturesAddressShown != "" || l.PicturesDomainShown != "" {
			t.Errorf("a lookalike shown as %q %q", l.PicturesAddressShown, l.PicturesDomainShown)
		}
		if err := f.allowPictures(map[string]string{"message": f.idOf("Åsa"), "domain": protocol.BoolYes}); err != nil {
			t.Fatal(err)
		}
		list, _ := answer[mailcmd.PictureSendersAnswer](f, "mail.picture_senders", nil, "")
		if len(list.Senders) != 1 || list.Senders[0].Sender != "xn--exmple-cua.se" || list.Senders[0].Shown != "exämple.se" {
			t.Errorf("listed %+v", list.Senders)
		}
		f.forgetPictures("xn--exmple-cua.se")
	}) {
		return
	}
	t.Run("a domain allows a message only when the owner's own server vouches it passed DMARC for that domain, and an address on the list still does", func(t *testing.T) {
		if err := f.allowPictures(map[string]string{"sender": "example.org"}); err != nil {
			t.Fatal(err)
		}
		if !f.picturesAllowed("Vouched") || !f.picturesAllowed("Folded") {
			t.Error("a vouched message is not allowed")
		}
		for _, subject := range []string{"None", "Forged below", "Another server", "A fail", "No policy", "Another domain", "From the listed address", "Foreign"} {
			if f.picturesAllowed(subject) {
				t.Errorf("%s: allowed by the domain", subject)
			}
		}
		if m, _ := f.readOne("Foreign"); m.PicturesDomain != "" {
			t.Errorf("another server's pass offers %q", m.PicturesDomain)
		}
		if err := f.allowPictures(map[string]string{"sender": "eva@example.org"}); err != nil {
			t.Fatal(err)
		}
		if !f.picturesAllowed("From the listed address") {
			t.Error("an address on the list, unvouched, is not allowed")
		}
	})
}
