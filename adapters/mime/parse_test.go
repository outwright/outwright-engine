// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/unicode"
)

// The message parser over the sample messages (fixtures_test.go), each parsed once and then read
// every way the callers do (whole, by headers only, as an entity, as a preview), variants of them
// cut or swapped for each rule, and the bounds on what it reads set small and crossed with a few
// items.
func TestParseAMessage(t *testing.T) {
	alt, mix, invite := parse(t, fixtureAlternative), parse(t, fixtureMixed), parse(t, fixtureOutlookInvitation)

	step(t, "an alternative message gives its headers, decoded, and both bodies", func(t *testing.T) {
		m := alt
		if m.Subject != "Ärende" || len(m.From) != 1 || m.From[0].Name != "Göran" || strings.ToLower(m.From[0].Email) != "j@example.org" ||
			len(m.To) != 2 || m.To[1].Name != "Bo B" || m.MessageID != "m1@example.org" || m.Date.IsZero() {
			t.Fatalf("got %+v", m)
		}
		if !strings.Contains(m.TextBody, "Hello plain") || !strings.Contains(m.HTMLBody, "Hello html") || len(m.Bcc) != 0 {
			t.Errorf("bodies %q %q, bcc %+v", m.TextBody, m.HTMLBody, m.Bcc)
		}
		if got := Preview(m, 200); got != "Hello plain" {
			t.Errorf("preview %q", got)
		}
		if got := Preview(Message{HTMLBody: "<p>Hi <b>there</b></p>", HasHTML: true}, 200); got != "Hi there" {
			t.Errorf("html preview %q", got)
		}
		draft := parse(t, crlf("From: a@example.org\nTo: b@example.org\nBcc: Cy <c@example.org>, d@example.org\nSubject: draft\n\ntext"))
		if len(draft.Bcc) != 2 || draft.Bcc[0].Email != "c@example.org" || draft.Bcc[1].Email != "d@example.org" {
			t.Errorf("bcc %+v", draft.Bcc)
		}
		headers, err := ParseHeaders(fixtureAlternative, DefaultLimits())
		if err != nil || headers.Subject != "Ärende" || headers.HasText || headers.HasHTML || len(headers.Attachments) != 0 {
			t.Errorf("headers only: %+v %v", headers, err)
		}
	})

	step(t, "a mixed message gives its attachments, inline pictures, threading and the bulk and invitation flags", func(t *testing.T) {
		m := mix
		var pdf, img *Attachment
		for i := range m.Attachments {
			switch m.Attachments[i].MIMEType {
			case "application/pdf":
				pdf = &m.Attachments[i]
			case "image/png":
				img = &m.Attachments[i]
			}
		}
		if pdf == nil || pdf.Filename != "räkning.pdf" || pdf.Inline || string(pdf.Data) != "%PDF-" {
			t.Fatalf("pdf %+v", pdf)
		}
		if img == nil || img.ContentID != "logo@example.org" || !img.Inline || !strings.Contains(m.HTMLBody, "cid:") {
			t.Fatalf("image %+v", img)
		}
		if !slices.Equal(m.InReplyTo, []string{"p1@example.org"}) || !slices.Equal(m.References, []string{"r1@example.org", "r2@example.org"}) {
			t.Errorf("threading %v %v", m.InReplyTo, m.References)
		}
		if !m.Bulk || !m.Invitation || alt.Bulk || alt.Invitation ||
			!parse(t, crlf("From: a@example.org\nPrecedence: bulk\n\nx")).Bulk {
			t.Error("bulk or invitation flags")
		}
	})

	step(t, "reading the headers alone gives what the whole read gave, and no bodies", func(t *testing.T) {
		for name, whole := range map[string]struct {
			raw []byte
			m   Message
		}{"alternative": {fixtureAlternative, alt}, "mixed": {fixtureMixed, mix}, "invitation": {fixtureOutlookInvitation, invite}} {
			h, err := ParseHeaders(whole.raw, DefaultLimits())
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if h.Subject != whole.m.Subject || h.MessageID != whole.m.MessageID || !h.Date.Equal(whole.m.Date) || len(h.From) != len(whole.m.From) ||
				len(h.To) != len(whole.m.To) || !slices.Equal(h.InReplyTo, whole.m.InReplyTo) || !slices.Equal(h.References, whole.m.References) ||
				h.Bulk != whole.m.Bulk {
				t.Errorf("%s: headers %+v, whole %+v", name, h, whole.m)
			}
			if h.TextBody != "" || h.HTMLBody != "" || len(h.Attachments) != 0 {
				t.Errorf("%s: the headers alone carry a body", name)
			}
		}
	})

	step(t, "bodies are decoded from their charset and transfer encoding, and an unknown charset still reads", func(t *testing.T) {
		for name, c := range map[string]struct{ raw, want string }{
			"windows-1252":  {"Content-Type: text/plain; charset=windows-1252\nContent-Transfer-Encoding: quoted-printable\n\n=E5=E4=F6", "åäö"},
			"latin-1":       {"Content-Type: text/plain; charset=ISO-8859-1\nContent-Transfer-Encoding: quoted-printable\n\n=C5=E4=F6 =E9", "Åäö é"},
			"unknown":       {"Content-Type: text/plain; charset=x-nonsense\n\nPlain words", "Plain words"},
			"unclosed part": {"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain\n\nkept\n--b\nContent-Disposition: attachment; filename=x\n\nalso", "kept"},
		} {
			if m := parse(t, crlf("From: a@example.org\n"+c.raw)); m.TextBody != c.want {
				t.Errorf("%s: %q", name, m.TextBody)
			}
		}
		binary := append(crlf("From: a@example.org\nContent-Type: text/plain; charset=iso-8859-1\n\n"), 0xE5, 0xE4, 0xF6)
		if m := parse(t, binary); m.TextBody != "åäö" {
			t.Errorf("8bit latin-1: %q", m.TextBody)
		}
		if m := parse(t, []byte("From: a@example.org\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nkept\r\n--b\r\nContent-Disposition: attachment; filename=x\r\n\r\nalso")); len(m.Attachments) != 1 || string(m.Attachments[0].Data) != "also" {
			t.Errorf("an unclosed boundary lost what was read: %+v", m.Attachments)
		}
	})

	step(t, "nested parts read back as written, whatever their lines look like", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(0xB0B0000, 0))
		noise := []string{"--", "--x", "-- b0", "--b0x", "plain", "\r", "a\rb", ""}
		for round := range 12 {
			var texts []string
			text := func() string {
				var parts []string
				for range 1 + rng.IntN(5) {
					parts = append(parts, noise[rng.IntN(len(noise))])
				}
				sep := "\n"
				if rng.IntN(2) == 0 {
					sep = "\r\n"
				}
				marked := fmt.Sprintf("part%d ", len(texts)) + strings.Join(parts, sep)
				texts = append(texts, marked)
				return marked
			}
			inner := "Content-Type: text/plain\r\nContent-Disposition: attachment; filename=i.txt\r\n\r\n" + text()
			for level := range 1 + rng.IntN(4) {
				b := fmt.Sprintf("b%d-%d", round, level)
				sibling := fmt.Sprintf("Content-Type: text/plain\r\nContent-Disposition: attachment; filename=s%d.txt\r\n\r\n", level) + text()
				inner = "Content-Type: multipart/mixed; boundary=\"" + b + "\"\r\n\r\n--" + b + "\r\n" + inner + "\r\n--" + b + "\r\n" + sibling + "\r\n--" + b + "--\r\n"
			}
			var read []string
			for _, a := range parse(t, []byte("From: a@example.org\r\nSubject: x\r\nMIME-Version: 1.0\r\n"+inner)).Attachments {
				read = append(read, string(a.Data))
			}
			slices.Sort(read)
			slices.Sort(texts)
			if !slices.Equal(read, texts) {
				t.Fatalf("round %d: read %q, wrote %q", round, read, texts)
			}
		}
	})

	step(t, "what is a file: attachments and named files are, pictures in the text, inline text and signatures are not", func(t *testing.T) {
		for name, tc := range map[string]struct {
			part string
			file bool
		}{
			"an attachment":                   {"Content-Type: text/csv\r\nContent-Disposition: attachment; filename=\"a.csv\"\r\n\r\na,b", true},
			"a named pdf sent inline":         {"Content-Type: application/pdf; name=\"a.pdf\"\r\nContent-Disposition: inline; filename=\"a.pdf\"\r\n\r\n%PDF", true},
			"a pdf without a name":            {"Content-Type: application/pdf\r\n\r\n%PDF", true},
			"a picture in the text":           {"Content-Type: image/png\r\nContent-ID: <p1@example.org>\r\n\r\nPNG", false},
			"a picture sent inline":           {"Content-Type: image/jpeg; name=\"p.jpg\"\r\nContent-Disposition: inline; filename=\"p.jpg\"\r\n\r\nJPG", false},
			"more text sent inline":           {"Content-Type: text/plain\r\nContent-Disposition: inline\r\n\r\nMore.", false},
			"an invitation":                   {"Content-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR", false},
			"a named calendar":                {"Content-Type: text/calendar; name=\"trip.ics\"\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR", true},
			"an attached message sent inline": {"Content-Type: message/rfc822\r\nContent-Disposition: inline\r\n\r\nSubject: Fwd\r\n\r\nHi.", true},
			"a detached signature file":       {"Content-Type: application/pgp-signature; name=\"r.tar.gz.asc\"\r\nContent-Disposition: attachment; filename=\"r.tar.gz.asc\"\r\n\r\nSIG", true},
		} {
			if got := files(t, mixed(tc.part)); got != tc.file {
				t.Errorf("%s: file %v", name, got)
			}
		}
		signed := func(inner string) []byte {
			return []byte("From: bo@example.org\r\nSubject: x\r\n" +
				"Content-Type: multipart/signed; micalg=pgp-sha256; protocol=\"application/pgp-signature\"; boundary=\"s\"\r\n\r\n" +
				"--s\r\n" + inner + "\r\n--s\r\n" +
				"Content-Type: application/pgp-signature; name=\"OpenPGP_signature.asc\"\r\n" +
				"Content-Disposition: attachment; filename=\"OpenPGP_signature.asc\"\r\n\r\nSIG\r\n--s--\r\n")
		}
		if files(t, signed("Content-Type: text/plain\r\n\r\nHello.")) {
			t.Error("the signature alone is a file")
		}
		if !files(t, signed("Content-Type: multipart/mixed; boundary=\"m\"\r\n\r\n--m\r\nContent-Type: text/plain\r\n\r\nHi.\r\n"+
			"--m\r\nContent-Type: text/csv\r\nContent-Disposition: attachment; filename=\"a.csv\"\r\n\r\na,b\r\n--m--")) {
			t.Error("the signed file is no file")
		}
		if got := FileName(map[string]string{"filename": " "}, map[string]string{"name": "report.pdf"}); got != "report.pdf" {
			t.Errorf("an empty filename leaves the type's name: %q", got)
		}
		if got := FileName(map[string]string{"filename": "a.pdf"}, map[string]string{"name": "report.pdf"}); got != "a.pdf" {
			t.Errorf("name %q", got)
		}
	})

	step(t, "the root type, its direct parts and the encrypted shape are read without decoding the parts below", func(t *testing.T) {
		e, err := ParseEntity(fixtureSigned, DefaultLimits())
		if err != nil {
			t.Fatal(err)
		}
		var types []string
		for _, p := range e.Parts {
			types = append(types, p.Type)
		}
		if e.Type != "multipart/signed" || e.Params["protocol"] != "application/pgp-signature" || !slices.Equal(types, []string{"text/plain", "application/pgp-signature"}) {
			t.Fatalf("got %s %v %v", e.Type, e.Params, types)
		}
		if text := e.Parts[0]; string(text.Raw) != string(crlf("Content-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: quoted-printable\n\ncaf=C3=A9")) ||
			string(text.Body) != "café" || text.Params["charset"] != "utf-8" || string(e.Parts[1].Body) != "sig" || len(e.Parts[1].Headers) != 2 {
			t.Errorf("text part %q %q", text.Raw, text.Body)
		}
		mixedEntity, err := ParseEntity(fixtureMixed, DefaultLimits())
		if err != nil || mixedEntity.Parts[0].Type != "multipart/related" || len(mixedEntity.Parts[0].Parts) != 0 {
			t.Fatalf("mixed: %v", err)
		}
		if again, err := ParseEntity(mixedEntity.Parts[0].Raw, DefaultLimits()); err != nil || len(again.Parts) == 0 {
			t.Errorf("re-read of a part: %v", err)
		}
		if plain, err := ParseEntity(crlf("From: a@example.org\n\nhello"), DefaultLimits()); err != nil || plain.Type != "text/plain" || len(plain.Parts) != 0 || string(plain.Body) != "hello" {
			t.Errorf("a message without a content type is plain text: %+v %v", plain, err)
		}
		for raw, want := range map[string]bool{
			"Content-Type: application/pkcs7-mime; smime-type=enveloped-data; name=smime.p7m\r\n\r\nMIIB":      true,
			"Content-Type: application/pkcs7-mime; smime-type=signed-data\r\n\r\nMIIB":                         false,
			"Content-Type: application/x-pkcs7-mime; name=\"smime.p7m\"\r\n\r\nMIIB":                           true,
			"Content-Type: application/x-pkcs7-mime\r\n\r\nMIIB":                                               false,
			"Content-Type: application/pkcs7-mime; smime-type=authEnveloped-data\r\n\r\nMIIB":                  true,
			"Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=x\r\n\r\n--x": true,
			"From: a@example.org\r\nSubject: s\r\n\r\nhi":                                                      false,
			"Content-Type: application/pkcs7-mime; name*=utf-8''smime.p7m\r\n\r\nMIIB":                         true,
			"Content-Type: application/pkcs7-mime; name*0=\"smime\"; name*1=\".p7m\"\r\n\r\nMIIB":              true,
			"Content-Type: application/pkcs7-mime; name=\"a;b.p7m\"\r\n\r\nMIIB":                               true,
			"Content-Type: application/pkcs7-mime; smime-type*=us-ascii''enveloped-data\r\n\r\nMIIB":           true,
			"Content-Type: application/pkcs7-mime; smime-type=\"signed-data\"; name=smime.p7m\r\n\r\nMIIB":     false,
		} {
			if got := IsEncryptedShape([]byte(raw)); got != want {
				t.Errorf("%q: got %v", raw, got)
			}
		}
	})

	step(t, "an invitation's calendar part is read where it is, and only a handled method makes an invitation", func(t *testing.T) {
		m := invite
		if m.Calendar == nil || m.Calendar.Method != "REQUEST" || !strings.Contains(string(m.Calendar.Data), "UID:u1@example.org") ||
			!m.Invitation || m.TextBody != "Planning meeting" || m.HTMLBody != "<p>Planning meeting</p>" {
			t.Fatalf("outlook style: %+v", m)
		}
		cancel := parse(t, fixtureICSAttachment("CANCEL"))
		if cancel.Calendar == nil || cancel.Calendar.Method != "CANCEL" || !cancel.Invitation || !slices.ContainsFunc(cancel.Attachments, func(a Attachment) bool { return a.Filename == "invite.ics" }) {
			t.Errorf("a method only in the body: %+v", cancel)
		}
		if r := parse(t, fixtureICSAttachment("reply")); r.Calendar == nil || r.Calendar.Method != "REPLY" || !r.Invitation {
			t.Errorf("reply: %+v", r.Calendar)
		}
		if p := parse(t, fixtureICSAttachment("PUBLISH")); p.Calendar == nil || p.Calendar.Method != "PUBLISH" || p.Invitation || len(p.Attachments) != 1 {
			t.Errorf("publish: %+v", p)
		}
		if alt.Calendar != nil || mix.Calendar == nil {
			t.Error("a calendar out of nowhere, or missing where the sample has one")
		}
		for _, method := range []string{"REQUEST", "add", "CANCEL", "REPLY", "COUNTER", "declinecounter"} {
			if m, _ := ParseHeaders(crlf("From: a@example.org\nContent-Type: text/calendar; method="+method+"\n\nx"), DefaultLimits()); !m.Invitation {
				t.Errorf("%s from the headers alone", method)
			}
		}
		if m, _ := ParseHeaders(crlf("From: a@example.org\nContent-Type: text/calendar; method=PUBLISH\n\nx"), DefaultLimits()); m.Invitation {
			t.Error("PUBLISH from the headers alone")
		}
	})

	step(t, "a preview comes from the start of a part, in its charset and encoding, cut anywhere", func(t *testing.T) {
		html := "Content-Type: text/html; charset=utf-8\r\n\r\n"
		for in, want := range map[string]string{
			"<p>TIDSBEGR&#196;NSAT tr&#xE4;ckern</p>":                     "TIDSBEGRÄNSAT träckern",
			"<p>&auml;r &Ouml;stra &aring; &eacute; &euro;5 &hellip;</p>": "är Östra å é €5 …",
			"<p>&amp;lt; is &lt;</p>":                                     "&lt; is <",
			"<p>&#99999999999; &#xD800; &bogus; & x</p>":                  "� � &bogus; & x",
			"<p>Hej</p><blockquote>old</blockquote>":                      "Hej",
		} {
			if got := preview(in, html); got != want {
				t.Errorf("%q: got %q", in, got)
			}
		}
		if got := preview("Hi there\r\n> quoted\r\nbye", "Content-Type: text/plain\r\n\r\n"); got != "Hi there bye" {
			t.Errorf("plain: %q", got)
		}
		start := "<!doctype html><html><head><title>Notice</title><!--[if mso]><xml><o:OfficeDocumentSettings>" +
			"<o:PixelsPerInch>96</o:PixelsPerInch></o:OfficeDocumentSettings></xml><![endif]-->" +
			"<style>p { margin:13px 0; }</style></head><body>"
		if got := preview(start+"<p>Your key<!-- 42 --> expires</p><blockquote>old</blockquote>", html); got != "Your key expires" {
			t.Errorf("the head and comments: %q", got)
		}
		if got := preview(start[:strings.Index(start, "</o:Pixels")], html); got != "" {
			t.Errorf("cut in the head: %q", got)
		}
		if got := PreviewFromPart([]byte("<head><style>p{}</style></head><p>R=E4kningen =E4r h=E4r</p>=\r\n<p>m=E"), true, "iso-8859-1", "quoted-printable", 200); got != "Räkningen är här m" {
			t.Errorf("a part's start: %q", got)
		}
		qp := string(crlf("--b1\nContent-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: quoted-printable\n\nHej =C3=A5=C3=A4 v="))
		if got := preview(qp, "Content-Type: multipart/alternative; boundary=\"b1\"\r\n\r\n"); got != "Hej åä v" {
			t.Errorf("truncated quoted-printable multipart: %q", got)
		}
		enc := base64.StdEncoding.EncodeToString([]byte("Hej världen"))
		if got := preview(enc[:len(enc)-3], "Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n"); !strings.HasPrefix(got, "Hej v") {
			t.Errorf("base64: %q", got)
		}
		if got := preview("åäö"[:5], "Content-Type: text/plain; charset=utf-8\r\n\r\n"); got != "åä" {
			t.Errorf("a cut character: %q", got)
		}
		for _, mixedBody := range []string{
			"--m\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=log.txt\r\n\r\nERROR 42 in the log\r\n--m\r\nContent-Type: text/plain\r\n\r\nHej Bo, se loggen.\r\n--m--\r\n",
			"--m\r\nContent-Type: text/plain; name=log.txt\r\nContent-Disposition: inline; filename=log.txt\r\n\r\nERROR 42 in the log\r\n--m\r\nContent-Type: text/plain\r\n\r\nHej Bo, se loggen.\r\n--m--\r\n",
		} {
			if got := preview(mixedBody, "Content-Type: multipart/mixed; boundary=\"m\"\r\n\r\n"); got != "Hej Bo, se loggen." {
				t.Errorf("a text file is no preview: %q", got)
			}
		}
	})

	step(t, "the text limit cuts the text while it is read, on a whole character, whatever the encoding or charset", func(t *testing.T) {
		long := strings.Repeat("abcdefghij", 20)
		raw := []byte("From: bo@example.org\r\nContent-Type: text/plain\r\n\r\n" + long)
		cut, err := Parse(raw, withText(50))
		if err != nil || len(cut.TextBody) != 50 || !cut.TextShortened {
			t.Fatalf("got %d %v %v", len(cut.TextBody), cut.TextShortened, err)
		}
		if whole := parse(t, raw); whole.TextBody != long || whole.TextShortened {
			t.Fatal("the whole text was cut")
		}
		if first, err := Parse(fixtureAlternative, withText(5)); err != nil || first.TextBody != "Hello" || !first.TextShortened || first.HTMLBody != alt.HTMLBody {
			t.Errorf("the sample cut at 5: %q %v %v", first.TextBody, first.TextShortened, err)
		}
		text := strings.Repeat("Привет мир ", 40)
		for _, enc := range []string{"quoted-printable", "base64"} {
			var body string
			if enc == "base64" {
				body = strings.Join(chunks(base64.StdEncoding.EncodeToString([]byte(text)), 76), "\r\n")
			} else {
				var hex strings.Builder
				for _, c := range []byte(text) {
					fmt.Fprintf(&hex, "=%02X", c)
				}
				body = strings.Join(chunks(hex.String(), 72), "=\r\n")
			}
			raw := []byte("From: bo@example.org\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: " + enc + "\r\n\r\n" + body)
			for _, limit := range []int{100, 101, 103} {
				cut, err := Parse(raw, withText(limit))
				if err != nil || !cut.TextShortened || !strings.HasPrefix(text, cut.TextBody) || len(cut.TextBody) <= limit-4 {
					t.Errorf("%s %d: %d bytes, %v %v", enc, limit, len(cut.TextBody), cut.TextShortened, err)
				}
			}
		}
		jp := strings.Repeat("日本語のテキスト", 40)
		for label, b := range map[string][]byte{
			"shift_jis": mustEncode(t, japanese.ShiftJIS.NewEncoder().String, jp),
			"utf-16be":  mustEncode(t, unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM).NewEncoder().String, jp),
			"euc-jp":    mustEncode(t, japanese.EUCJP.NewEncoder().String, jp),
		} {
			raw := append([]byte("From: bo@example.org\r\nContent-Type: text/plain; charset="+label+"\r\nContent-Transfer-Encoding: 8bit\r\n\r\n"), b...)
			for _, limit := range []int{101, 102, 103} {
				if m, err := Parse(raw, withText(limit)); err != nil || m.TextBody == "" || !strings.HasPrefix(jp, m.TextBody) {
					t.Errorf("%s %d: %q %v", label, limit, m.TextBody, err)
				}
			}
		}
		rng := rand.New(rand.NewPCG(0x7E57B17E, 0))
		for range 60 {
			noise := make([]byte, rng.IntN(300))
			for i := range noise {
				noise[i] = byte(rng.IntN(256))
			}
			limit := 1 + rng.IntN(100)
			head := "From: a@example.org\r\nContent-Type: text/plain; charset=" + []string{"", "utf-8", "shift_jis", "utf-16", "iso-8859-1"}[rng.IntN(5)] +
				"\r\nContent-Transfer-Encoding: " + []string{"", "quoted-printable", "base64", "8bit"}[rng.IntN(4)] + "\r\n\r\n"
			if m, err := Parse(append([]byte(head), noise...), withText(limit)); err == nil && utf8.RuneCountInString(m.TextBody) > limit {
				t.Fatalf("%d characters kept with a limit of %d", utf8.RuneCountInString(m.TextBody), limit)
			}
		}
	})

	step(t, "each bound is crossed by one item: bytes, depth, parts, header, calendar part", func(t *testing.T) {
		small, shallow, few := DefaultLimits(), DefaultLimits(), DefaultLimits()
		small.MessageBytes, shallow.Depth, few.Parts = 10, 1, 2
		for name, c := range map[string]struct {
			b    []byte
			l    Limits
			want error
		}{
			"bytes": {fixtureAlternative, small, ErrTooLarge}, "depth": {fixtureMixed, shallow, ErrTooDeep},
			"parts": {fixtureMixed, few, ErrTooManyParts}, "empty": {nil, DefaultLimits(), ErrNotAMessage},
		} {
			if _, err := Parse(c.b, c.l); !errors.Is(err, c.want) {
				t.Errorf("%s: want %v, got %v", name, c.want, err)
			}
		}
		if _, err := ParseEntity(make([]byte, 600), small); !errors.Is(err, ErrTooLarge) {
			t.Errorf("an entity is bounded alike: %v", err)
		}
		raw := "From: a@example.org\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" + strings.Repeat("--b\r\n\r\nx\r\n", 6)
		l := DefaultLimits()
		l.Parts = 5
		if _, err := ParseEntity([]byte(raw), l); !errors.Is(err, ErrTooManyParts) {
			t.Errorf("entity parts: %v", err)
		}
		long := crlf("From: a@example.org\nSubject: " + strings.Repeat("x", 200) + "\n\nbody")
		tight, roomy := DefaultLimits(), DefaultLimits()
		tight.HeaderBytes, roomy.HeaderBytes = 100, 400
		if _, err := Parse(long, tight); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a header over its limit: %v", err)
		}
		if m, err := Parse(long, roomy); err != nil || m.TextBody != "body" {
			t.Errorf("a header under it: %q %v", m.TextBody, err)
		}
		var open, closing strings.Builder
		for level := range 6 {
			fmt.Fprintf(&open, "Content-Type: multipart/mixed; boundary=\"b%d\"\r\n\r\n--b%d\r\n", level, level)
			fmt.Fprintf(&closing, "\r\n--b%d--\r\n", 5-level)
		}
		deep := DefaultLimits()
		deep.Depth = 4
		if _, err := Parse([]byte("From: a@example.org\r\n"+open.String()+"leaf\r\n"+closing.String()), deep); !errors.Is(err, ErrTooDeep) {
			t.Errorf("nesting: %v", err)
		}
		leaf := "Content-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"
		siblings := "From: a@example.org\r\nContent-Type: multipart/mixed; boundary=\"s\"\r\n\r\n" + strings.Repeat("--s\r\n"+leaf, 6) + "--s--\r\n"
		if _, err := Parse([]byte(siblings), few); !errors.Is(err, ErrTooManyParts) {
			t.Errorf("side by side: %v", err)
		}
		cal := DefaultLimits()
		cal.CalendarPartBytes = 16
		calendar := func(body string) []byte {
			return crlf("From: a@example.org\nContent-Type: text/calendar; method=REQUEST\n\n" + body)
		}
		if m, _ := Parse(calendar(strings.Repeat("a", 16)), cal); m.Calendar == nil {
			t.Error("a calendar part at the cap: none")
		}
		if m, _ := Parse(calendar(strings.Repeat("a", 17)), cal); m.Calendar != nil || m.Invitation {
			t.Error("a calendar part past the cap: read")
		}
		big := "From: org@example.org\r\nContent-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n--mix\r\n" +
			"Content-Type: text/calendar; charset=utf-8; method=REQUEST\r\nContent-Disposition: attachment; filename=\"big.ics\"\r\n\r\n" +
			"BEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\n" + strings.Repeat("X-PAD:aaaaaaaa\r\n", 4) + "END:VCALENDAR\r\n--mix--\r\n"
		if m, _ := Parse([]byte(big), cal); m.Calendar != nil || m.Invitation || len(m.Attachments) != 1 || m.Attachments[0].MIMEType != "text/calendar" {
			t.Errorf("an oversized calendar part is only an attachment: %+v", m.Calendar)
		}
	})

	step(t, "many lines that look like boundaries are indexed and looked at in one bounded pass", func(t *testing.T) {
		l := DefaultLimits()
		l.Depth, l.MessageBytes, l.DashLines, l.Candidates = 4, 8<<10, 8, 64
		msg := worstDashMessage(l)
		counts := steps(t, func() { _, _ = Parse(msg, l) })
		atMostOnePass(t, counts, "dash", indexedBytes(msg, l.DashLines))
		atMostOnePass(t, counts, "candidate", candidateSteps(l.DashLines+1, "--b0"))

		under := DefaultLimits()
		under.Depth, under.DashLines, under.Candidates, under.MessageBytes = 4, 100, 400, 1024+400
		msg = worstDashMessage(under)
		counts = steps(t, func() { _, _ = Parse(msg, under) })
		atMostOnePass(t, counts, "dash", len(msg))
		atMostOnePass(t, counts, "candidate", candidateSteps(under.Candidates, fmt.Sprintf("--b%d", under.Depth-1)))

		var b strings.Builder
		b.WriteString("From: a@example.org\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n")
		b.WriteString("--b\r\nContent-Type: text/plain\r\n\r\nhello\r\n--b--\r\n")
		b.WriteString(strings.Repeat("--x\n", l.DashLines+1))
		if m, err := Parse([]byte(b.String()), l); err != nil || m.TextBody != "hello" {
			t.Errorf("a multipart that ends before the cap is read whole: %q %v", m.TextBody, err)
		}
	})
}

// chunks cuts s into pieces of at most n bytes, the last one whatever is left.
func chunks(s string, n int) []string {
	var out []string
	for len(s) > n {
		out, s = append(out, s[:n]), s[n:]
	}
	return append(out, s)
}
