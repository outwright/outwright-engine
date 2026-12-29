// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
)

func bytesOf(n int) []byte { return bytes.Repeat([]byte{0x41}, n) }

// asked records what protection a write asked the registry for.
type asked struct {
	kinds      []model.ProtectionKind
	recipients [][]string
	err        error
}

func (a *asked) requirement(_ context.Context, _ model.Account, _ string, kind model.ProtectionKind, recipients []string) (model.ProtectionRequirement, error) {
	a.kinds = append(a.kinds, kind)
	a.recipients = append(a.recipients, recipients)
	if a.err != nil {
		return model.ProtectionRequirement{}, a.err
	}
	return model.ProtectionRequirement{Protection: "test", Recipients: recipients, Kind: kind}, nil
}

// defaulting answers what the account's protection defaults are, and notes whether the original was encrypted.
type defaulting struct {
	def       Defaults
	off       bool
	encrypted []bool
}

func (d *defaulting) defaults(_ context.Context, _ model.Account, _ string, _ []string, encryptedOriginal bool) (Defaults, bool) {
	d.encrypted = append(d.encrypted, encryptedOriginal)
	return d.def, !d.off
}

var (
	agentOnMac  = model.Writer{Agent: true, Platform: "macOS"}
	personOnMac = model.Writer{Platform: "macOS"}
)

// TestWritingADraftForAnOwner is the owner's writing day on one set of accounts: who a message is
// from, its attachments, signature, rich text, pictures and protection.
func TestWritingADraftForAnOwner(t *testing.T) {
	ctx := context.Background()
	b := newBox(t)
	// anna is the default account, with an alias that has no name and one with its own signature.
	b.addAccount("anna@example.org", "Anna A\nhttps://example.org/anna")
	b.accounts[0].DisplayName = "Anna"
	b.accounts[0].Addresses = []model.SenderAddress{{Email: "info@example.org", Name: "Info"}, {Email: "sales@example.org", Signature: "-- Sales", OwnSignature: true},
		{Email: "bare@other.example"}}
	anna := b.accounts[0]
	bo := b.addAccount("bo@example.org", "  Bo B\n")
	plainDefault := b.addAccount("default@example.org", "")
	plainDefault.SignatureIsDefault = true
	b.accounts[2] = plainDefault
	ownDefault := b.addAccount("office@example.org", "Från vårt kontor")
	ownDefault.SignatureIsDefault = true
	b.accounts[3] = ownDefault
	cleared := b.addAccount("cleared@example.org", "")
	blank := b.addAccount("blank@example.org", " \n ")
	phone := b.addAccount("phone@example.org", "Sent from Outwright for iOS")
	swedishPhone := b.addAccount("telefon@example.org", "Skickat från Outwright för iOS")

	if !t.Run("the sender is the address a mail came to, an alias's own name or the account's", func(t *testing.T) {
		toAlias := b.add(anna, mailWith(t, "bo@example.org", []string{"carl@example.org", "INFO@example.org"}, nil, nil), true)
		d := compose(t, b, Request{Kind: KindReply, From: toAlias})
		if d.From != (model.Address{Name: "Info", Email: "info@example.org"}) {
			t.Fatalf("from %+v", d.From)
		}
		if m := parsed(t, d); len(m.From) != 1 || m.From[0].Email != "info@example.org" || m.From[0].Name != "Info" {
			t.Fatalf("header from %+v", m.From)
		}
		ccAlias := b.add(anna, mailWith(t, "bo@example.org", []string{"list@example.org"}, []string{"sales@example.org"}, nil), true)
		if d := compose(t, b, Request{Kind: KindForward, From: ccAlias}); d.From.Email != "sales@example.org" {
			t.Fatalf("forward from %+v", d.From)
		}
		toMain := b.add(anna, mailWith(t, "bo@example.org", []string{anna.Email}, nil, nil), true)
		if d := compose(t, b, Request{Kind: KindReply, From: toMain}); d.From.Email != anna.Email {
			t.Fatalf("from %+v", d.From)
		}
		if d := compose(t, b, Request{Kind: KindNew}); d.From.Email != anna.Email {
			t.Fatalf("a new message from %+v", d.From)
		}
		if d := compose(t, b, Request{Kind: KindReply, From: toMain, Sender: "Sales@example.org"}); d.From.Email != "sales@example.org" {
			t.Fatalf("the sender asked for: %+v", d.From)
		}
		both := b.add(anna, mailWith(t, "bo@example.org", []string{"anna@example.org"}, []string{"info@example.org"}, nil), true)
		if d := compose(t, b, Request{Kind: KindReply, From: both}); d.From.Email != "info@example.org" {
			t.Fatalf("an extra address is preferred: %+v", d.From)
		}
		if d := compose(t, b, Request{Kind: KindNew, Sender: "bare@other.example"}); d.From != (model.Address{Name: "Anna", Email: "bare@other.example"}) ||
			!strings.HasSuffix(d.MessageID, "@other.example") {
			t.Fatalf("an alias without a name: %+v, message id %q", d.From, d.MessageID)
		}
		if _, err := Compose(ctx, b.deps(), Request{Kind: KindNew, Sender: "other@example.org"}); !errors.Is(err, ErrNoSuchSender) {
			t.Fatalf("an unknown sender: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a reply to the owner's own extra address, and reply-all leaving out every own address", func(t *testing.T) {
		sent := b.add(anna, mailWith(t, "info@example.org", []string{"carl@example.org"}, nil, nil), true)
		d := compose(t, b, Request{Kind: KindReply, From: sent})
		if !slices.Equal(modelEmails(d.To), []string{"carl@example.org"}) || d.From.Email != "info@example.org" {
			t.Fatalf("to %v from %+v", modelEmails(d.To), d.From)
		}
		id := b.add(anna, mailWith(t, "bo@example.org", []string{"info@example.org", "carl@example.org"}, []string{"SALES@example.org"}, nil), true)
		d = compose(t, b, Request{Kind: KindReplyAll, From: id})
		if !slices.Equal(modelEmails(d.To), []string{"bo@example.org", "carl@example.org"}) || len(d.Cc) != 0 {
			t.Fatalf("to %v cc %v", modelEmails(d.To), modelEmails(d.Cc))
		}
	}) {
		return
	}

	if !t.Run("a saved draft keeps its sender, or says which address it was moved from", func(t *testing.T) {
		kept := b.add(anna, []byte("From: info@example.org\r\nTo: bo@example.org\r\nSubject: Utkast\r\nMessage-ID: <d1@example.org>\r\n"+
			"MIME-Version: 1.0\r\nContent-Type: text/plain\r\n\r\nHej\r\n"), true)
		if d := compose(t, b, Request{Kind: KindDraft, From: kept}); d.From.Email != "info@example.org" || d.Start.FromGone != "" {
			t.Fatalf("from %+v, gone %q", d.From, d.Start.FromGone)
		}
		gone := b.add(anna, []byte("From: old@example.org\r\nTo: bo@example.org\r\nSubject: Utkast\r\nMessage-ID: <d2@example.org>\r\n"+
			"MIME-Version: 1.0\r\nContent-Type: text/plain\r\n\r\nHej\r\n"), true)
		d := compose(t, b, Request{Kind: KindDraft, From: gone})
		if d.From.Email != anna.Email || d.Start.FromGone != "old@example.org" {
			t.Fatalf("a draft from an address no longer the account's: %+v, gone %q", d.From, d.Start.FromGone)
		}
	}) {
		return
	}

	if !t.Run("attachments within the limit go whole, over the room left they are too large", func(t *testing.T) {
		limited := func(limit int) Deps {
			d := b.deps()
			d.AttachmentLimit = limit
			return d
		}
		d, err := Compose(ctx, limited(1_000), Request{Kind: KindNew, Attachments: []Attachment{
			{Name: "a.txt", Type: "text/plain", Data: bytesOf(1_000)}, {Name: "empty.bin", Data: nil}}})
		if err != nil {
			t.Fatal(err)
		}
		m := parsed(t, d)
		if len(m.Attachments) != 2 || !bytes.Equal(m.Attachments[0].Data, bytesOf(1_000)) || len(m.Attachments[1].Data) != 0 || !d.HasAttachment {
			t.Errorf("attachments %+v, has %v", m.Attachments, d.HasAttachment)
		}
		for _, list := range [][]Attachment{
			{{Name: "a.bin", Data: bytesOf(1_001)}},
			{{Name: "a.bin", Data: bytesOf(990)}, {Name: "b.txt", Data: bytesOf(11)}},
		} {
			if _, err := Compose(ctx, limited(1_000), Request{Kind: KindNew, Attachments: list}); !errors.Is(err, ErrTooLarge) {
				t.Errorf("%d attachments: %v", len(list), err)
			}
		}
		if d, err := Compose(ctx, limited(1_000), Request{Kind: KindNew, Attachments: []Attachment{
			{Name: "a.bin", Data: bytesOf(990)}, {Name: "b.txt", Data: bytesOf(10)}}}); err != nil ||
			partNames(parsed(t, d).Attachments) != "a.bin,b.txt" {
			t.Errorf("exactly the room: %v", err)
		}
		if _, err := Compose(ctx, b.deps(), Request{Kind: KindNew, Attachments: []Attachment{{Name: "big", Data: make([]byte, MaxAttachmentBytes+1)}}}); !errors.Is(err, ErrTooLarge) {
			t.Errorf("the app's limit by default: %v", err)
		}
	}) {
		return
	}

	if !t.Run("the signature is the sending account's, an alias's own, linked, or none", func(t *testing.T) {
		if text := parsed(t, compose(t, b, Request{Kind: KindNew, Account: bo.ID, Text: "Mitt eget"})).TextBody; text != "Mitt eget\n\nBo B" {
			t.Errorf("text %q", text)
		}
		m := parsed(t, compose(t, b, Request{Kind: KindNew}))
		if !strings.Contains(m.HTMLBody, `<a href="https://example.org/anna">https://example.org/anna</a>`) {
			t.Errorf("html %q", m.HTMLBody)
		}
		var links []string
		for _, s := range linked("Se www.example.org/x, och https://a.example/b?c=d. Eller ftp://x.example.") {
			if s.link != "" {
				links = append(links, s.text+"="+s.link)
			}
		}
		if want := []string{"www.example.org/x=http://www.example.org/x", "https://a.example/b?c=d=https://a.example/b?c=d"}; !slices.Equal(links, want) {
			t.Errorf("links %v", links)
		}
		if d := compose(t, b, Request{Kind: KindNew, Sender: "info@example.org"}); d.Start.Signature != anna.Signature {
			t.Errorf("an alias without its own: %q", d.Start.Signature)
		}
		if d := compose(t, b, Request{Kind: KindNew, Sender: "sales@example.org"}); d.Start.Signature != "-- Sales" || !strings.Contains(parsed(t, d).TextBody, "-- Sales") {
			t.Errorf("an alias with its own: %q", d.Start.Signature)
		}
		for _, c := range []struct {
			account model.Account
			words   string
		}{{phone, "Outwright for iOS"}, {swedishPhone, "Outwright för iOS"}} {
			m := parsed(t, compose(t, b, Request{Kind: KindNew, Account: c.account.ID}))
			if !strings.Contains(m.HTMLBody, `<a href="https://outwright.app">`+c.words+`</a>`) || strings.Contains(m.TextBody, "https://") {
				t.Errorf("the default text: html %q text %q", m.HTMLBody, m.TextBody)
			}
		}
		for _, a := range []model.Account{blank, cleared} {
			if m := parsed(t, compose(t, b, Request{Kind: KindNew, Account: a.ID, Text: "Hej", Writer: agentOnMac})); m.TextBody != "Hej" || m.HasHTML {
				t.Errorf("%s: text %q html %v", a.Email, m.TextBody, m.HasHTML)
			}
		}
		if m := parsed(t, compose(t, b, Request{Kind: KindNew, Text: "Hej", Writer: agentOnMac})); m.TextBody != "Hej\n\nAnna A\nhttps://example.org/anna" {
			t.Errorf("an owner's signature is kept for an agent: %q", m.TextBody)
		}
	}) {
		return
	}

	if !t.Run("an unset default signature reads as who wrote it, in the owner's language", func(t *testing.T) {
		m := parsed(t, compose(t, b, Request{Kind: KindNew, Account: plainDefault.ID, Text: "Hej", Writer: agentOnMac}))
		if m.TextBody != "Hej\n\nSent from Outwright for agents on macOS" ||
			!strings.Contains(m.HTMLBody, `<a href="https://outwright.app">Outwright for agents on macOS</a>`) {
			t.Errorf("agent: text %q, html %q", m.TextBody, m.HTMLBody)
		}
		m = parsed(t, compose(t, b, Request{Kind: KindNew, Account: plainDefault.ID, Text: "Hej", Writer: personOnMac}))
		if m.TextBody != "Hej\n\nSent from Outwright for macOS" || !strings.Contains(m.HTMLBody, `<a href="https://outwright.app">Outwright for macOS</a>`) {
			t.Errorf("person: text %q, html %q", m.TextBody, m.HTMLBody)
		}
		if p := parsed(t, compose(t, b, Request{Kind: KindNew, Account: plainDefault.ID, Text: "Hej", Writer: model.Writer{Platform: "iOS"}})); p.TextBody != "Hej\n\nSent from Outwright for iOS" {
			t.Errorf("the phone's: %q", p.TextBody)
		}
		for w, want := range map[model.Writer]string{
			agentOnMac:  "Skickat från Outwright för agenter på macOS",
			personOnMac: "Skickat från Outwright för macOS",
		} {
			m := parsed(t, compose(t, b, Request{Kind: KindNew, Account: plainDefault.ID, Text: "Hej", Locale: "sv-SE", Writer: w}))
			if m.TextBody != "Hej\n\n"+want || !strings.Contains(m.HTMLBody, `<a href="https://outwright.app">`+strings.TrimPrefix(want, "Skickat från ")+`</a>`) {
				t.Errorf("%+v: text %q, html %q", w, m.TextBody, m.HTMLBody)
			}
		}
		for _, w := range []model.Writer{agentOnMac, personOnMac} {
			if m := parsed(t, compose(t, b, Request{Kind: KindNew, Account: ownDefault.ID, Text: "Hej", Writer: w})); m.TextBody != "Hej\n\nFrån vårt kontor" {
				t.Errorf("a set default, %+v: %q", w, m.TextBody)
			}
		}
	}) {
		return
	}

	if !t.Run("a saved draft carries its signature once, and gets none it did not carry", func(t *testing.T) {
		const sig = "Sent from Outwright for agents on macOS"
		saved := compose(t, b, Request{Kind: KindNew, Account: plainDefault.ID, To: []string{"bo@example.org"}, Subject: "Utkast", Text: "Hej Bo", Writer: agentOnMac})
		draft := b.add(plainDefault, saved.Raw, true)
		for what, text := range map[string]string{
			"as it is":                        "",
			"with its text again":             "Hej Bo, igen",
			"with the signature in its text":  "Hej Bo, igen\n\n" + sig,
			"with a line after the signature": "Hej Bo, igen\n\n" + sig + "\n\nPS. Glöm inte fredag.",
		} {
			m := parsed(t, compose(t, b, Request{Kind: KindDraft, From: draft, Text: text, Writer: agentOnMac}))
			if n := strings.Count(m.TextBody, sig); n != 1 {
				t.Errorf("%s: the signature %d times in %q", what, n, m.TextBody)
			}
			if m.HasHTML && strings.Count(m.HTMLBody, "Outwright for agents on macOS") != 1 {
				t.Errorf("%s: html %q", what, m.HTMLBody)
			}
		}
		unsigned := b.add(plainDefault, written(t, mime.Outgoing{From: addr(plainDefault.Email), To: addrs("bo@example.org"),
			Subject: "Utkast", TextBody: "Hej Bo", MessageID: "u1@example.org"}), true)
		fromPhone := b.add(plainDefault, written(t, mime.Outgoing{From: addr(plainDefault.Email), To: addrs("bo@example.org"),
			Subject: "Utkast", TextBody: "Hej Bo\n\nSent from Outwright for iOS", MessageID: "u2@example.org"}), true)
		for what, r := range map[string]Request{
			"its signature taken out": {Kind: KindDraft, From: unsigned, Text: "Hej Bo, igen", Writer: agentOnMac},
			"the app's signature":     {Kind: KindDraft, From: fromPhone, Text: "Hej Bo, igen\n\nSent from Outwright for iOS", Writer: agentOnMac},
		} {
			if m := parsed(t, compose(t, b, r)); strings.Contains(m.TextBody, "for agents") {
				t.Errorf("%s: %q", what, m.TextBody)
			}
		}
	}) {
		return
	}

	if !t.Run("a signature is marked in a start, a reopened draft keeps it, a quote never carries it", func(t *testing.T) {
		original := b.add(anna, textMail(t, "Möte", "Ses."), true)
		for _, r := range []Request{{Kind: KindNew}, {Kind: KindReply, From: original}, {Kind: KindForward, From: original}} {
			s := compose(t, b, r).Start
			if !strings.Contains(s.SignatureHTML, `<a href="https://example.org/anna">https://example.org/anna</a>`) {
				t.Errorf("%s: signature html %q", r.Kind, s.SignatureHTML)
			}
			if n := strings.Count(s.HTML, `<div id="Signature">`); n != 1 || !strings.Contains(s.HTML, `<div id="Signature">`+s.SignatureHTML+`</div>`) {
				t.Errorf("%s: html %q", r.Kind, s.HTML)
			}
			if s.Text != "\n\nAnna A\nhttps://example.org/anna" {
				t.Errorf("%s: text %q", r.Kind, s.Text)
			}
		}
		if s := compose(t, b, Request{Kind: KindNew, Account: cleared.ID}).Start; s.SignatureHTML != "" || strings.Contains(s.HTML, "Signature") {
			t.Errorf("no signature: %+v", s)
		}
		saved := compose(t, b, Request{Kind: KindNew, Account: bo.ID, Whole: true, To: []string{"cy@example.org"}, Subject: "Utkast",
			HTML: `<div>Hej Bo</div><div id="Signature"><div>Bo B</div></div>`})
		draft := b.add(bo, saved.Raw, true)
		if s := compose(t, b, Request{Kind: KindDraft, From: draft}).Start; !strings.Contains(s.HTML, `<div id="Signature"><div>Bo B</div></div>`) {
			t.Errorf("a reopened draft: %q", s.HTML)
		}
		sigMail := b.add(anna, htmlMail(t, `<p>Hej Anna</p><div id="Signature"><p>Bo B</p></div>`), true)
		d := compose(t, b, Request{Kind: KindReply, From: sigMail, HTML: `<p>Svar</p>`})
		html := parsed(t, d).HTMLBody
		quote := strings.Index(html, quoteMarker)
		if quote < 0 {
			t.Fatalf("no quote in %q", html)
		}
		if n := strings.Count(html, `id="Signature"`); n != 1 || strings.Contains(html[quote:], `id="Signature"`) {
			t.Errorf("%d markers, the quote's: %q", n, html[quote:])
		}
		reply := b.add(anna, d.Raw, true)
		again := compose(t, b, Request{Kind: KindDraft, From: reply})
		if strings.Count(again.Start.HTML, `id="Signature"`) != 1 {
			t.Errorf("own part %q", again.Start.HTML)
		}
		if html := parsed(t, compose(t, b, Request{Kind: KindDraft, From: reply, HTML: again.Start.HTML, Whole: true})).HTMLBody; strings.Count(html, `id="Signature"`) != 1 {
			t.Errorf("written again %q", html)
		}
	}) {
		return
	}

	if !t.Run("a whole message is as the owner made it", func(t *testing.T) {
		m := parsed(t, compose(t, b, Request{Kind: KindNew, Whole: true, To: []string{"bo@example.org"}, HTML: "<p>Hej <b>Bo</b></p>"}))
		if !strings.Contains(m.TextBody, "Hej") || !strings.Contains(m.TextBody, "Bo") || strings.Contains(m.TextBody, "<") || !strings.Contains(m.HTMLBody, "<b>Bo</b>") {
			t.Errorf("html alone gets its text: text %q html %q", m.TextBody, m.HTMLBody)
		}
		id := b.add(anna, mailWith(t, "bo@example.org", []string{"anna@example.org", "cy@example.org"}, nil, nil), true)
		m = parsed(t, compose(t, b, Request{Kind: KindReplyAll, From: id, Whole: true, To: []string{"cy@example.org"}, Subject: "Annat", Text: "Bara du."}))
		if !slices.Equal(emails(m.To), []string{"cy@example.org"}) || len(m.Cc) != 0 || m.Subject != "Annat" || !slices.Equal(m.InReplyTo, []string{"orig@example.org"}) {
			t.Errorf("to %v cc %v subject %q in reply to %v", emails(m.To), emails(m.Cc), m.Subject, m.InReplyTo)
		}
		if !strings.HasPrefix(m.TextBody, "Bara du.\n\n____") || strings.Contains(m.TextBody, "Anna A") || !strings.Contains(m.TextBody, "> Original text") {
			t.Errorf("text %q", m.TextBody)
		}
		orig := b.add(anna, textMail(t, "Möte", "Ses."), true)
		m = parsed(t, compose(t, b, Request{Kind: KindReply, From: orig, Whole: true}))
		if len(m.To) != 0 || m.Subject != "" || !strings.HasPrefix(m.TextBody, "\n\n____") {
			t.Errorf("empty is empty: to %v subject %q text %q", emails(m.To), m.Subject, m.TextBody)
		}
		draft := b.add(anna, written(t, mime.Outgoing{From: addr(anna.Email), To: addrs("bo@example.org"),
			Bcc: addrs("eva@example.org"), Subject: "Utkast", TextBody: "x", MessageID: "w1@example.org"}), true)
		m = parsed(t, compose(t, b, Request{Kind: KindDraft, From: draft, Whole: true, To: []string{"bo@example.org"}}))
		if len(m.Bcc) != 0 || m.TextBody != "" {
			t.Errorf("a whole draft: bcc %v text %q", emails(m.Bcc), m.TextBody)
		}
		file := mime.Attachment{Filename: "notes.txt", MIMEType: "text/plain", Data: []byte("notes")}
		picture := mime.Attachment{Filename: "pic.png", MIMEType: "image/png", ContentID: "pic1@example.org", Inline: true, Data: make([]byte, 30<<10)}
		fid := b.add(anna, htmlMail(t, `<p><img src="cid:pic1@example.org"></p>`, file, picture), true)
		deps := b.deps()
		deps.AttachmentLimit = 100 << 10
		d, err := Compose(ctx, deps, Request{Kind: KindForward, From: fid, Whole: true, To: []string{"carl@example.org"},
			Attachments: []Attachment{{Name: "notes.txt", Type: "text/plain", Data: []byte("notes")}}})
		if err != nil {
			t.Fatal(err)
		}
		if names := partNames(parsed(t, d).Attachments); names != "pic.png,notes.txt" && names != "notes.txt,pic.png" {
			t.Fatalf("attachments %s", names)
		}
		d, err = Compose(ctx, deps, Request{Kind: KindForward, From: fid, Whole: true,
			Attachments: []Attachment{{Name: "big.bin", Type: "application/octet-stream", Data: make([]byte, 80<<10)}}})
		if err != nil {
			t.Fatal(err)
		}
		m = parsed(t, d)
		if len(m.Attachments) != 1 || m.Attachments[0].Filename != "big.bin" || d.LeftOut != 1 || strings.Contains(m.HTMLBody, "cid:pic1") {
			t.Errorf("attachments %d left out %d html %q", len(m.Attachments), d.LeftOut, m.HTMLBody)
		}
	}) {
		return
	}

	if !t.Run("rich text is sent as HTML lists and links, plain text is no HTML", func(t *testing.T) {
		html, ok := richHTML([]span{{text: "Att köpa:\n• Mjölk\n• Bröd\nSedan:\n1. Ett\n2. Två\n7. Sju"}}, false)
		if !ok {
			t.Fatal("a list went as plain text")
		}
		for _, want := range []string{"<ul><li>Mjölk</li><li>Bröd</li></ul>", "<ol><li>Ett</li><li>Två</li><li>Sju</li></ol>", "<div>Att köpa:"} {
			if !strings.Contains(html, want) {
				t.Errorf("no %q in %q", want, html)
			}
		}
		if html, _ := richHTML([]span{{text: "3. Tre\n4. Fyra"}}, false); !strings.Contains(html, `<ol start="3"><li>Tre</li>`) {
			t.Errorf("a list from 3: %q", html)
		}
		html, ok = richHTML([]span{{text: "Se  sidan"}, {text: "här", link: "https://example.org/a"}}, false)
		if !ok || html != `<div>Se &nbsp;sidan<a href="https://example.org/a">här</a></div>` {
			t.Errorf("got %q", html)
		}
		if got := mime.Text(html); got != "Se  sidanhär" {
			t.Errorf("back %q", got)
		}
		if html, ok := richHTML([]span{{text: "Hej <Bo>\n\nVi ses"}}, false); ok {
			t.Errorf("plain text went as %q", html)
		}
		html, ok = richHTML([]span{{text: "Hej <Bo> & \"Cy\"\n\nVi ses"}}, true)
		if !ok || html != "<div>Hej &lt;Bo&gt; &amp; &quot;Cy&quot;<br><br>Vi ses</div>" {
			t.Errorf("got %q", html)
		}
		if html, ok := richHTML([]span{{text: "x", link: "javascript:alert(1)"}}, false); ok {
			t.Errorf("a link of another scheme went as %q", html)
		}
	}) {
		return
	}

	if !t.Run("a draft's remote pictures follow what its editor holds", func(t *testing.T) {
		allowed := map[string]bool{}
		deps := b.deps()
		deps.PicturesAllowed = func(_ context.Context, row model.MessageRow) bool { return allowed[row.From.Email] }
		deps.Answered = func(_ context.Context, account model.AccountID, header string) (model.MessageRow, bool) {
			for _, r := range b.rows {
				if r.Account == account && r.MessageIDHeader == header {
					return r, true
				}
			}
			return model.MessageRow{}, false
		}
		shown := func(id model.MessageID) bool {
			d, err := Compose(ctx, deps, Request{Kind: KindDraft, From: id})
			if err != nil {
				t.Fatal(err)
			}
			return d.Start.RemotePictures
		}
		original := b.add(anna, written(t, mime.Outgoing{From: addr("bo@example.org"), To: addrs("anna@example.org"), Subject: "Bild",
			TextBody: "Hej Anna", HTMLBody: `<p>Hej Anna</p>`, MessageID: "pic-original@example.org"}), true)
		other := b.add(anna, written(t, mime.Outgoing{From: addr("anna@example.org"), To: addrs("bo@example.org"),
			Subject: "Re: Bild", TextBody: "Svar", HTMLBody: `<p>Svar</p><blockquote><img src="https://example.org/a.png"></blockquote>`,
			InReplyTo: "pic-original@example.org", MessageID: "d1@example.org"}), true)
		if shown(other) {
			t.Error("another client's draft answering a sender not allowed")
		}
		allowed["bo@example.org"] = true
		if !shown(other) {
			t.Error("another client's draft answering a sender allowed")
		}
		lone := b.add(anna, written(t, mime.Outgoing{From: addr("anna@example.org"), To: addrs("bo@example.org"),
			Subject: "Fram", TextBody: "Fram", HTMLBody: `<p>Fram</p><blockquote>citat</blockquote>`, MessageID: "d2@example.org"}), true)
		if shown(lone) {
			t.Error("a draft answering nobody known")
		}
		delete(allowed, "bo@example.org")
		ours := compose(t, b, Request{Kind: KindReply, From: original, HTML: `<p>Svar</p>`})
		if !shown(b.add(anna, ours.Raw, true)) {
			t.Error("a draft whose quote was split off")
		}
	}) {
		return
	}

	if !t.Run("protection follows the account's defaults and the registry", func(t *testing.T) {
		for _, c := range []struct {
			def  Defaults
			off  bool
			want model.ProtectionKind
		}{
			{Defaults{Sign: true, Encrypt: true}, false, model.ProtectEncrypt},
			{Defaults{Encrypt: true}, false, model.ProtectEncryptUnsigned},
			{Defaults{Sign: true}, false, model.ProtectSign},
			{Defaults{Sign: true, SignOnlyEncrypted: true}, false, ""},
			{Defaults{Sign: true, Encrypt: true, SignOnlyEncrypted: true}, false, model.ProtectEncrypt},
			{Defaults{}, false, ""},
			{Defaults{Sign: true, Encrypt: true}, true, ""},
		} {
			deps := b.deps()
			deps.Requirement = (&asked{}).requirement
			deps.Defaults = (&defaulting{def: c.def, off: c.off}).defaults
			d, err := Compose(ctx, deps, Request{Kind: KindNew, To: []string{"bo@example.org"}, Text: "Hej"})
			if err != nil {
				t.Fatal(err)
			}
			got := model.ProtectionKind("")
			if d.Protection != nil {
				got = d.Protection.Kind
			}
			if got != c.want || d.Unencrypted {
				t.Errorf("%+v off %v: %q, unencrypted %v", c.def, c.off, got, d.Unencrypted)
			}
		}
		for _, mustAsk := range []bool{true, false} {
			deps := b.deps()
			deps.Requirement = func(ctx context.Context, a model.Account, sender string, kind model.ProtectionKind, r []string) (model.ProtectionRequirement, error) {
				if kind.Encrypts() {
					return model.ProtectionRequirement{}, &model.KeyMissingError{Recipients: r}
				}
				return (&asked{}).requirement(ctx, a, sender, kind, r)
			}
			deps.Defaults = (&defaulting{def: Defaults{Sign: true, Encrypt: true, MustAsk: mustAsk}}).defaults
			d, err := Compose(ctx, deps, Request{Kind: KindNew, To: []string{"bo@example.org"}, Text: "Hej"})
			if err != nil || d.Protection == nil || d.Protection.Kind != model.ProtectSign || d.Unencrypted != mustAsk {
				t.Errorf("required encryption that cannot be done, must ask %v: %+v, unencrypted %v, %v", mustAsk, d.Protection, d.Unencrypted, err)
			}
		}
		for protect, want := range map[Protect]bool{ProtectNone: true, ProtectSign: true, ProtectEncrypt: false, ProtectBoth: false} {
			deps := b.deps()
			deps.Requirement = (&asked{}).requirement
			deps.Defaults = (&defaulting{def: Defaults{MustAsk: true}}).defaults
			if d, err := Compose(ctx, deps, Request{Kind: KindNew, To: []string{"bo@example.org"}, Protect: protect}); err != nil || d.Unencrypted != want {
				t.Errorf("asking less than required, %s: unencrypted %v, %v", protect, d.Unencrypted, err)
			}
		}
		sealed := b.add(anna, encryptedMail("Hemligt"), true)
		plain := b.add(anna, written(t, mime.Outgoing{From: addr("bo@example.org"), To: addrs("anna@example.org"), TextBody: "x", MessageID: "pl@example.org"}), true)
		told := &defaulting{}
		deps := b.deps()
		deps.Requirement = (&asked{}).requirement
		deps.Defaults = told.defaults
		for _, id := range []model.MessageID{sealed, plain} {
			if _, err := Compose(ctx, deps, Request{Kind: KindReply, From: id, Text: "Svar"}); err != nil {
				t.Fatal(err)
			}
		}
		if len(told.encrypted) != 2 || !told.encrypted[0] || told.encrypted[1] {
			t.Fatalf("a reply tells the defaults of an encrypted original: %v", told.encrypted)
		}
	}) {
		return
	}

	if !t.Run("a protected write asks the registry, a plain one does not, a missing protection or key refuses", func(t *testing.T) {
		for protect, kind := range map[Protect]model.ProtectionKind{
			ProtectSign: model.ProtectSign, ProtectEncrypt: model.ProtectEncryptUnsigned, ProtectBoth: model.ProtectEncrypt,
		} {
			a := &asked{}
			deps := b.deps()
			deps.Requirement = a.requirement
			d, err := Compose(ctx, deps, Request{Kind: KindNew, To: []string{"Cy@example.org, bo@example.org"}, Bcc: []string{"dee@example.org"}, Text: "Hej", Protect: protect})
			if err != nil {
				t.Fatalf("%s: %v", protect, err)
			}
			want := []string{"bo@example.org", "cy@example.org", "dee@example.org"}
			if !reflect.DeepEqual(a.kinds, []model.ProtectionKind{kind}) || !reflect.DeepEqual(a.recipients, [][]string{want}) {
				t.Errorf("%s asked %v for %v", protect, a.kinds, a.recipients)
			}
			if d.Protection == nil || d.Protection.Kind != kind || d.Protection.Protection != "test" {
				t.Errorf("%s: kept %+v", protect, d.Protection)
			}
			if _, err := Compose(ctx, b.deps(), Request{Kind: KindNew, To: []string{"bo@example.org"}, Protect: protect}); !errors.Is(err, model.ErrProtectionUnavailable) {
				t.Errorf("%s without a protection: %v", protect, err)
			}
		}
		for _, protect := range []Protect{"", ProtectNone} {
			a := &asked{}
			deps := b.deps()
			deps.Requirement = a.requirement
			if d, err := Compose(ctx, deps, Request{Kind: KindNew, To: []string{"bo@example.org"}, Protect: protect}); err != nil || d.Protection != nil || len(a.kinds) != 0 {
				t.Errorf("%q: %+v, asked %v, %v", protect, d.Protection, a.kinds, err)
			}
		}
		deps := b.deps()
		deps.Requirement = (&asked{err: &model.KeyMissingError{Recipients: []string{"cy@example.org"}}}).requirement
		_, err := Compose(ctx, deps, Request{Kind: KindNew, To: []string{"bo@example.org", "cy@example.org"}, Protect: ProtectBoth})
		var missing *model.KeyMissingError
		if !errors.As(err, &missing) || !reflect.DeepEqual(missing.Recipients, []string{"cy@example.org"}) {
			t.Fatalf("a missing key: %v", err)
		}
		if _, err := Compose(ctx, b.deps(), Request{Kind: KindNew, Protect: "shout"}); !errors.Is(err, ErrUnknownProtect) {
			t.Fatalf("an unknown protect: %v", err)
		}
		first := compose(t, b, Request{Kind: KindNew, To: []string{"bo@example.org"}, Text: "Utkast"})
		draft := b.add(anna, first.Raw, true)
		kept := &model.ProtectionRequirement{Protection: "test", Recipients: []string{"bo@example.org"}, Kind: model.ProtectEncrypt}
		b.protections = map[model.MessageID]*model.ProtectionRequirement{draft: kept}
		if again := compose(t, b, Request{Kind: KindDraft, From: draft, Text: "Utkast, klart"}); !reflect.DeepEqual(again.Protection, kept) {
			t.Fatalf("a draft written again keeps its protection: %+v", again.Protection)
		}
		if plain := compose(t, b, Request{Kind: KindDraft, From: draft, Protect: ProtectNone}); plain.Protection != nil {
			t.Fatalf("protect none drops it: %+v", plain.Protection)
		}
	}) {
		return
	}

	if !t.Run("an encrypted original is quoted opened, a failed one says failed, a claimed own From reaches no one else", func(t *testing.T) {
		id := b.add(anna, encryptedMail("Hemligt"), true)
		inner := textMail(t, "Hemligt", "Den hemliga texten.")
		deps := b.deps()
		deps.Open = func(_ context.Context, account model.AccountID, raw []byte) model.OpenedMessage {
			if account != anna.ID || !bytes.Contains(raw, []byte("multipart/encrypted")) {
				t.Errorf("opened %q for %v", raw, account)
			}
			return model.OpenedMessage{Content: inner}
		}
		d, err := Compose(ctx, deps, Request{Kind: KindReply, From: id})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(parsed(t, d).TextBody, "> Den hemliga texten.") || d.Start.Original != OriginalDecrypted {
			t.Errorf("text %q original %q", parsed(t, d).TextBody, d.Start.Original)
		}
		d = compose(t, b, Request{Kind: KindReply, From: id})
		if d.Quoted || d.Start.Original != OriginalFailed || !d.Start.Unquoted {
			t.Errorf("not opened: quoted %v original %q unquoted %v", d.Quoted, d.Start.Original, d.Start.Unquoted)
		}
		for _, outcome := range []model.Decryption{model.DecryptionFailed, model.DecryptionKeyNotHere} {
			deps := b.deps()
			deps.Open = func(context.Context, model.AccountID, []byte) model.OpenedMessage {
				return model.OpenedMessage{Content: []byte("From: Bo <bo@example.org>\r\nSubject: ...\r\n\r\n"), Facts: &model.ProtectionFacts{Decryption: outcome}}
			}
			if d, err := Compose(ctx, deps, Request{Kind: KindReply, From: id}); err != nil || d.Start.Original != OriginalFailed {
				t.Errorf("%v: original %q, %v", outcome, d.Start.Original, err)
			}
		}
		claiming := mailWith(t, "anna@example.org", []string{"mallory@example.org"}, nil, nil)
		for _, vouched := range []bool{false, true} {
			deps := b.deps()
			deps.Open = func(context.Context, model.AccountID, []byte) model.OpenedMessage {
				return model.OpenedMessage{Content: claiming, Facts: &model.ProtectionFacts{Decryption: model.Decrypted, FromIsProtected: vouched}}
			}
			d, err := Compose(ctx, deps, Request{Kind: KindReply, From: id})
			if err != nil {
				t.Fatal(err)
			}
			to := strings.Join(modelEmails(d.To), ",")
			if vouched != (to == "mallory@example.org") || (!vouched && strings.Contains(to, "anna@example.org")) {
				t.Errorf("vouched %v: to %q", vouched, to)
			}
		}
	}) {
		return
	}

	t.Run("a start says what the screen shows, a quoted name is not split", func(t *testing.T) {
		file := mime.Attachment{Filename: "notes.txt", MIMEType: "text/plain", Data: []byte("notes")}
		id := b.add(bo, written(t, mime.Outgoing{From: mime.Address{Name: "Bo", Email: "bo@example.org"},
			To: addrs(bo.Email), Subject: "Plan", TextBody: "Läs filen.", Attachments: []mime.Attachment{file}, MessageID: "st@example.org"}), true)
		s := compose(t, b, Request{Kind: KindForward, From: id}).Start
		if s.Signature != "Bo B" || s.Text != "\n\nBo B" || !strings.Contains(s.HTML, `<div id="Signature">`) {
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
		if reply := compose(t, b, Request{Kind: KindReply, From: id}).Start; !reply.Reply || len(reply.Files) != 0 {
			t.Errorf("reply %+v", reply)
		}
		draft := b.add(bo, written(t, mime.Outgoing{From: addr(bo.Email), To: addrs("bo@example.org"), Subject: "U",
			TextBody: "x", HTMLBody: "<p><b>x</b></p>", Attachments: []mime.Attachment{file}, MessageID: "st2@example.org"}), true)
		if own := compose(t, b, Request{Kind: KindDraft, From: draft}).Start; own.Text != "x" || !strings.Contains(own.HTML, "<b>x</b>") ||
			len(own.Files) != 1 || own.Files[0].Index != 0 {
			t.Errorf("draft %+v", own)
		}
		found, rest := splitRecipients(`"Ek, Bo" <bo@example.org>, eva@example.org`)
		if len(rest) != 0 || len(found) != 2 || found[0] != (model.Address{Name: "Ek, Bo", Email: "bo@example.org"}) || found[1].Email != "eva@example.org" {
			t.Errorf("found %+v rest %q", found, rest)
		}
		if found, rest = splitRecipients(`"Ek, Bo <bo@example.org>, eva@example.org`); len(found) != 0 || len(rest) != 1 {
			t.Errorf("unclosed: found %+v rest %q", found, rest)
		}
	})
}
