// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
)

// A whole reply is the message as the owner made it: the recipients and subject given take the
// place of the reply's own, the text carries no signature added, and the quote and threading
// stay the engine's.
func TestAWholeReplyIsAsTheOwnerMadeIt(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "Anna Andersson")
	id := b.add(anna, mailWith(t, "bo@example.org", []string{"anna@example.org", "cy@example.org"}, nil, nil), true)
	d := compose(t, b, Request{Kind: KindReplyAll, From: id, Whole: true, To: []string{"cy@example.org"},
		Subject: "Annat", Text: "Bara du."})
	m := parsed(t, d)
	if !slices.Equal(emails(m.To), []string{"cy@example.org"}) || len(m.Cc) != 0 {
		t.Errorf("to %v cc %v", emails(m.To), emails(m.Cc))
	}
	if m.Subject != "Annat" || !slices.Equal(m.InReplyTo, []string{"orig@example.org"}) {
		t.Errorf("subject %q in reply to %v", m.Subject, m.InReplyTo)
	}
	if !strings.HasPrefix(m.TextBody, "Bara du.\n\n____") || strings.Contains(m.TextBody, "Anna Andersson") ||
		!strings.Contains(m.TextBody, "> Original text") {
		t.Errorf("text %q", m.TextBody)
	}
}

// Whole, what is left empty is empty: no recipients, no subject, no text.
func TestAWholeMessageTakesEmptyAsEmpty(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "Anna Andersson")
	id := b.add(anna, textMail(t, "Möte", "Ses."), true)
	d := compose(t, b, Request{Kind: KindReply, From: id, Whole: true})
	m := parsed(t, d)
	if len(m.To) != 0 || m.Subject != "" || !strings.HasPrefix(m.TextBody, "\n\n____") {
		t.Errorf("to %v subject %q text %q", emails(m.To), m.Subject, m.TextBody)
	}
	draft := b.add(anna, written(t, mime.Outgoing{From: addr(anna.Email), To: addrs("bo@example.org"),
		Bcc: addrs("eva@example.org"), Subject: "Utkast", TextBody: "x"}), true)
	m = parsed(t, compose(t, b, Request{Kind: KindDraft, From: draft, Whole: true, To: []string{"bo@example.org"}}))
	if len(m.Bcc) != 0 || m.TextBody != "" {
		t.Errorf("bcc %v text %q", emails(m.Bcc), m.TextBody)
	}
}

// A whole forward carries the files given, not the original's again; the quote's pictures are
// fitted in the room those files leave.
func TestAWholeForwardCarriesTheFilesGiven(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	file := mime.Attachment{Filename: "notes.txt", MIMEType: "text/plain", Data: []byte("notes")}
	picture := mime.Attachment{Filename: "pic.png", MIMEType: "image/png", ContentID: "pic1@example.org", Inline: true,
		Data: make([]byte, 30<<10)}
	id := b.add(anna, htmlMail(t, `<p><img src="cid:pic1@example.org"></p>`, file, picture), true)
	deps := b.deps()
	deps.AttachmentLimit = 100 << 10
	kept := Attachment{Name: "notes.txt", Type: "text/plain", Data: []byte("notes")}
	d, err := Compose(context.Background(), deps, Request{Kind: KindForward, From: id, Whole: true,
		To: []string{"carl@example.org"}, Attachments: []Attachment{kept}})
	if err != nil {
		t.Fatal(err)
	}
	m := parsed(t, d)
	if names := partNames(m.Attachments); names != "pic.png,notes.txt" && names != "notes.txt,pic.png" {
		t.Fatalf("attachments %s", partNames(m.Attachments))
	}
	big := Attachment{Name: "big.bin", Type: "application/octet-stream", Data: make([]byte, 80<<10)}
	d, err = Compose(context.Background(), deps, Request{Kind: KindForward, From: id, Whole: true,
		Attachments: []Attachment{big}})
	if err != nil {
		t.Fatal(err)
	}
	m = parsed(t, d)
	if len(m.Attachments) != 1 || m.Attachments[0].Filename != "big.bin" || d.LeftOut != 1 ||
		strings.Contains(m.HTMLBody, "cid:pic1") {
		t.Errorf("attachments %d left out %d html %q", len(m.Attachments), d.LeftOut, m.HTMLBody)
	}
}

// encryptedMail is a message of encrypted shape whose opened content is inner.
func encryptedMail(subject string) []byte {
	return []byte("From: Bo <bo@example.org>\r\nTo: anna@example.org\r\nSubject: " + subject +
		"\r\nMessage-ID: <enc@example.org>\r\nDate: Fri, 15 Jan 2027 08:00:00 +0000\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n--b\r\n" +
		"Content-Type: application/octet-stream\r\n\r\nsecret\r\n--b--\r\n")
}

// A reply to encrypted mail quotes it as the build's protection opens it.
func TestAnEncryptedOriginalIsQuotedOpened(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, encryptedMail("Hemligt"), true)
	inner := textMail(t, "Hemligt", "Den hemliga texten.")
	deps := b.deps()
	deps.Open = func(_ context.Context, account model.AccountID, raw []byte) model.OpenedMessage {
		if account != anna.ID || !bytes.Contains(raw, []byte("multipart/encrypted")) {
			t.Errorf("opened %q for %v", raw, account)
		}
		return model.OpenedMessage{Content: inner}
	}
	d, err := Compose(context.Background(), deps, Request{Kind: KindReply, From: id})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(parsed(t, d).TextBody, "> Den hemliga texten.") || d.Start.Original != OriginalDecrypted {
		t.Errorf("text %q original %q", parsed(t, d).TextBody, d.Start.Original)
	}
	// Not opened: no quote, and it says the original could not be.
	d = compose(t, b, Request{Kind: KindReply, From: id})
	if d.Quoted || d.Start.Original != OriginalFailed || !d.Start.Unquoted {
		t.Errorf("quoted %v original %q unquoted %v", d.Quoted, d.Start.Original, d.Start.Unquoted)
	}
}

// An original the protection could not decrypt (damaged, or its key on another device) is opened
// as its outer headers alone: it says failed, never decrypted.
func TestAnOriginalThatCouldNotBeDecryptedSaysFailed(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, encryptedMail("Hemligt"), true)
	for _, outcome := range []model.Decryption{model.DecryptionFailed, model.DecryptionKeyNotHere} {
		deps := b.deps()
		deps.Open = func(context.Context, model.AccountID, []byte) model.OpenedMessage {
			return model.OpenedMessage{Content: []byte("From: Bo <bo@example.org>\r\nSubject: ...\r\n\r\n"),
				Facts: &model.ProtectionFacts{Decryption: outcome}}
		}
		d, err := Compose(context.Background(), deps, Request{Kind: KindReply, From: id})
		if err != nil {
			t.Fatal(err)
		}
		if d.Start.Original != OriginalFailed {
			t.Errorf("%v: original %q", outcome, d.Start.Original)
		}
	}
}

// What the compose screen starts from: the owner's part, the signature, the quote shown, the
// files with where they come from, and what the message is.
func TestAStartSaysWhatTheScreenShows(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "Anna Andersson")
	file := mime.Attachment{Filename: "notes.txt", MIMEType: "text/plain", Data: []byte("notes")}
	id := b.add(anna, written(t, mime.Outgoing{From: mime.Address{Name: "Bo", Email: "bo@example.org"},
		To: addrs(anna.Email), Subject: "Plan", TextBody: "Läs filen.", Attachments: []mime.Attachment{file}}), true)
	d := compose(t, b, Request{Kind: KindForward, From: id})
	s := d.Start
	if s.Signature != "Anna Andersson" || s.Text != "\n\nAnna Andersson" || !strings.Contains(s.HTML, `<div id="Signature">`) {
		t.Errorf("signature %q text %q html %q", s.Signature, s.Text, s.HTML)
	}
	if len(s.QuoteHeader) == 0 || !strings.HasPrefix(s.QuoteHeader[0], "From: Bo") || s.QuoteText != "Läs filen." {
		t.Errorf("quote %q %q", s.QuoteHeader, s.QuoteText)
	}
	if len(s.Files) != 1 || s.Files[0] != (StartFile{Index: 0, Name: "notes.txt", Type: "text/plain", Size: 5}) {
		t.Errorf("files %+v", s.Files)
	}
	if s.Reply || s.Calendar || s.Unquoted || s.Original != "" {
		t.Errorf("start %+v", s)
	}
	reply := compose(t, b, Request{Kind: KindReply, From: id}).Start
	if !reply.Reply || len(reply.Files) != 0 {
		t.Errorf("reply %+v", reply)
	}
	// A draft's own files come with their index in the draft.
	draft := b.add(anna, written(t, mime.Outgoing{From: addr(anna.Email), To: addrs("bo@example.org"), Subject: "U",
		TextBody: "x", HTMLBody: "<p><b>x</b></p>", Attachments: []mime.Attachment{file}}), true)
	own := compose(t, b, Request{Kind: KindDraft, From: draft}).Start
	if own.Text != "x" || !strings.Contains(own.HTML, "<b>x</b>") || len(own.Files) != 1 || own.Files[0].Index != 0 {
		t.Errorf("draft %+v", own)
	}
}

// A quoted display name holding a comma is one address.
func TestAQuotedNameIsNotSplit(t *testing.T) {
	found, rest := splitRecipients(`"Ek, Bo" <bo@example.org>, eva@example.org`)
	if len(rest) != 0 || len(found) != 2 || found[0] != (model.Address{Name: "Ek, Bo", Email: "bo@example.org"}) ||
		found[1].Email != "eva@example.org" {
		t.Errorf("found %+v rest %q", found, rest)
	}
	found, rest = splitRecipients(`"Ek, Bo <bo@example.org>, eva@example.org`)
	if len(found) != 0 || len(rest) != 1 {
		t.Errorf("unclosed: found %+v rest %q", found, rest)
	}
}

func partNames(list []mime.Attachment) string {
	var out []string
	for _, a := range list {
		out = append(out, a.Filename)
	}
	return strings.Join(out, ",")
}

// A decrypted message whose From is only its outer one may claim to be the owner's own: its reply
// does not go to its To (perhaps the forger's), as a reply to one's own mail would; one whose
// From the protection vouches for does. OpeningTests.replyToDecryptedMailClaimingTheOwnersFromGoesToNoOneElse
func TestAReplyToDecryptedMailClaimingTheOwnersFromGoesToNoOneElse(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, encryptedMail("Hi"), true)
	inner := mailWith(t, "anna@example.org", []string{"mallory@example.org"}, nil, nil)
	for _, vouched := range []bool{false, true} {
		deps := b.deps()
		deps.Open = func(context.Context, model.AccountID, []byte) model.OpenedMessage {
			return model.OpenedMessage{Content: inner, Facts: &model.ProtectionFacts{
				Decryption: model.Decrypted, FromIsProtected: vouched}}
		}
		d, err := Compose(context.Background(), deps, Request{Kind: KindReply, From: id})
		if err != nil {
			t.Fatal(err)
		}
		to := strings.Join(modelEmails(d.To), ",")
		if vouched != (to == "mallory@example.org") || (!vouched && strings.Contains(to, "mallory")) {
			t.Errorf("vouched %v: to %q", vouched, to)
		}
		if !vouched && strings.Contains(to, "anna@example.org") {
			t.Errorf("the reply goes to the owner's own address: %q", to)
		}
	}
}
