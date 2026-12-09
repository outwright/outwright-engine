// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
)

// longHead is an HTML head past the 4096 bytes a summary samples, as a mail template's styles make
// it, with an Outlook-only comment in it.
var longHead = "<!doctype html><html><head><title></title><!--[if mso]><o:PixelsPerInch>96</o:PixelsPerInch><![endif]--><style>" +
	strings.Repeat("p { margin:13px 0; }\r\n", 400) + "</style></head><body>"

func htmlMail(contentType, body string) []byte {
	return []byte("From: a@example.org\r\nTo: b@example.org\r\nSubject: Notice\r\nDate: " + recent + "\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: " + contentType + "\r\n\r\n" + body)
}

// An HTML mail whose text starts past the sample gets the start of its HTML part fetched again,
// longer, wherever the part sits; a mail with a text part, or whose sample is all of it, does not.
func TestAnHTMLMailsStartIsFetchedPastItsSample(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	single := s.Deliver(htmlMail("text/html; charset=utf-8", longHead+"<p>Your key expires</p></body></html>"), "INBOX")
	nested := s.Deliver(htmlMail(`multipart/mixed; boundary="m"`,
		"--m\r\nContent-Type: multipart/alternative; boundary=\"a\"\r\n\r\n"+
			"--a\r\nContent-Type: text/html; charset=iso-8859-1\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n"+
			longHead+"<p>R=E4kningen =E4r h=E4r</p></body></html>\r\n--a--\r\n"+
			"--m\r\nContent-Type: application/pdf; name=\"a.pdf\"\r\nContent-Disposition: attachment; filename=\"a.pdf\"\r\n\r\nJVBERi0=\r\n--m--\r\n"), "INBOX")
	plain := s.Deliver(htmlMail(`multipart/alternative; boundary="a"`,
		"--a\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n"+strings.Repeat("plain text ", 600)+"\r\n"+
			"--a\r\nContent-Type: text/html; charset=utf-8\r\n\r\n"+longHead+"<p>x</p>\r\n--a--\r\n"), "INBOX")
	short := s.Deliver(htmlMail("text/html; charset=utf-8", "<p>Short</p>"), "INBOX")
	c := inbox(t, s)
	summaries, err := c.Summaries(bg, []uint32{single, nested, plain, short})
	if err != nil || len(summaries) != 4 {
		t.Fatalf("summaries %+v, %v", summaries, err)
	}
	for i, want := range []struct {
		section, charset, encoding, text string
	}{
		{"1", "utf-8", "7BIT", "Your key expires"},
		{"1.1", "iso-8859-1", "QUOTED-PRINTABLE", "R=E4kningen"},
	} {
		p := summaries[i].PreviewPart
		if p == nil || p.Section != want.section || !strings.EqualFold(p.Charset, want.charset) ||
			!strings.EqualFold(p.Encoding, want.encoding) || !bytes.Contains(p.Start, []byte(want.text)) {
			t.Errorf("%d: preview part %+v", i, p)
		}
	}
	for i, sum := range summaries[2:] {
		if sum.PreviewPart != nil && sum.PreviewPart.Start != nil {
			t.Errorf("%d: fetched again", i+2)
		}
	}
}

// The HTML part after a file is still the one the preview is made from.
func TestTheHTMLAfterAFileIsThePreviewPart(t *testing.T) {
	pdf := `("APPLICATION" "PDF" ("NAME" "a.pdf") NIL NIL "BASE64" 200 NIL ("ATTACHMENT" ("FILENAME" "a.pdf")) NIL NIL)`
	html := `("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "7BIT" 9000 90 NIL NIL NIL NIL)`
	s, ok := fetchItems(mustParse(t, `* 1 FETCH (UID 9 BODYSTRUCTURE (`+pdf+html+` "MIXED" ("BOUNDARY" "m") NIL NIL))`).values).summary()
	if !ok || s.PreviewPart == nil || s.PreviewPart.Section != "2" || !s.HasFile {
		t.Fatalf("summary %+v, preview part %+v", s, s.PreviewPart)
	}
}

// A server that will not give a part's start, for whatever reason, leaves the summaries as they
// were; one that gives more than was asked has the rest dropped.
func TestAPartsStartIsAskedForAndKeptWithinBounds(t *testing.T) {
	sample := strings.Repeat("<style>p{}</style>", 4096/18+1)[:4096]
	summaryLine := func(uid string) string {
		return `* ` + uid + ` FETCH (UID ` + uid + ` FLAGS () RFC822.SIZE 99999 BODYSTRUCTURE ("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "7BIT" 99999 9)` +
			` BODY[HEADER] "Content-Type: text/html; charset=utf-8\r\n\r\n" BODY[TEXT]<0> {4096}` + "\r\n" + sample + `)`
	}
	for _, answer := range []string{"NO [SERVERBUG] Internal error", "NO [UNAVAILABLE] Later", "NO no", "BAD what"} {
		e := scripted(t, []string{ready}, func(tag, line string) []string {
			switch {
			case strings.Contains(line, "BODY.PEEK[1]<0."):
				return []string{tag + " " + answer}
			case strings.Contains(line, "UID FETCH"):
				return []string{summaryLine("1"), tag + " OK fetched"}
			}
			return []string{tag + " OK done"}
		})
		summaries, err := scriptedClient(t, e, quick()).Summaries(bg, []uint32{1})
		if err != nil || len(summaries) != 1 || summaries[0].PreviewPart == nil || summaries[0].PreviewPart.Start != nil {
			t.Errorf("%s: %d summaries, %v", answer, len(summaries), err)
		}
	}
	big := strings.Repeat("x", previewStart+1000)
	e := scripted(t, []string{ready}, func(tag, line string) []string {
		switch {
		case strings.Contains(line, "BODY.PEEK[1]<0."):
			return []string{`* 1 FETCH (UID 1 BODY[1]<0> {` + strconv.Itoa(len(big)) + "}\r\n" + big + `)`, tag + " OK fetched"}
		case strings.Contains(line, "UID FETCH"):
			return []string{summaryLine("1"), tag + " OK fetched"}
		}
		return []string{tag + " OK done"}
	})
	summaries, err := scriptedClient(t, e, quick()).Summaries(bg, []uint32{1})
	if err != nil || len(summaries) != 1 || summaries[0].PreviewPart == nil || len(summaries[0].PreviewPart.Start) != previewStart {
		t.Fatalf("%d summaries, %v", len(summaries), err)
	}
}
