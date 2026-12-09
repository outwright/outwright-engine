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

// The tests of Tests/OutwrightMIMETests/ParserTests.swift.

func parse(t *testing.T, b []byte) Message {
	t.Helper()
	m, err := Parse(b, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestParseDecodesEncodedWordsInSubjectAndNames(t *testing.T) {
	m := parse(t, fixtureAlternative)
	if m.Subject != "Ärende" || len(m.From) != 1 || m.From[0].Name != "Göran" || strings.ToLower(m.From[0].Email) != "j@example.org" {
		t.Fatalf("got %+v", m)
	}
	if len(m.To) != 2 || m.To[1].Name != "Bo B" || m.MessageID != "m1@example.org" || m.Date.IsZero() {
		t.Fatalf("got %+v", m)
	}
}

func TestReadsBccOfADraft(t *testing.T) {
	m := parse(t, crlf("From: a@example.org\nTo: b@example.org\nBcc: Cy <c@example.org>, d@example.org\nSubject: draft\n\ntext"))
	if len(m.Bcc) != 2 || m.Bcc[0].Email != "c@example.org" || m.Bcc[1].Email != "d@example.org" {
		t.Fatalf("got %+v", m.Bcc)
	}
	if len(parse(t, fixtureAlternative).Bcc) != 0 {
		t.Fatal("a Bcc out of nowhere")
	}
}

func TestPicksTextAndHTMLFromAlternative(t *testing.T) {
	m := parse(t, fixtureAlternative)
	if !strings.Contains(m.TextBody, "Hello plain") || !strings.Contains(m.HTMLBody, "Hello html") {
		t.Fatalf("got %q %q", m.TextBody, m.HTMLBody)
	}
}

func TestDecodesLatin1AndWindows1252Bodies(t *testing.T) {
	if m := parse(t, crlf("From: a@example.org\nContent-Type: text/plain; charset=windows-1252\nContent-Transfer-Encoding: quoted-printable\n\n=E5=E4=F6")); m.TextBody != "åäö" {
		t.Errorf("windows-1252: %q", m.TextBody)
	}
	if m := parse(t, crlf("From: a@example.org\nContent-Type: text/plain; charset=ISO-8859-1\nContent-Transfer-Encoding: quoted-printable\n\n=C5=E4=F6 =E9")); m.TextBody != "Åäö é" {
		t.Errorf("latin-1: %q", m.TextBody)
	}
	binary := append(crlf("From: a@example.org\nContent-Type: text/plain; charset=iso-8859-1\n\n"), 0xE5, 0xE4, 0xF6)
	if m := parse(t, binary); m.TextBody != "åäö" {
		t.Errorf("8bit latin-1: %q", m.TextBody)
	}
}

func TestUnknownCharsetFallsBack(t *testing.T) {
	if m := parse(t, crlf("From: a@example.org\nContent-Type: text/plain; charset=x-nonsense\n\nPlain words")); m.TextBody == "" {
		t.Fatal("no text")
	}
}

func TestCollectsAttachmentsAndInlineCid(t *testing.T) {
	m := parse(t, fixtureMixed)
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
	if img == nil || img.ContentID != "logo@example.org" || !img.Inline {
		t.Fatalf("image %+v", img)
	}
	if !strings.Contains(m.HTMLBody, "cid:") {
		t.Fatal("no cid in the HTML")
	}
}

func TestFlagsBulkAndInvitation(t *testing.T) {
	if m := parse(t, fixtureMixed); !m.Bulk || !m.Invitation {
		t.Errorf("mixed: %v %v", m.Bulk, m.Invitation)
	}
	if m := parse(t, fixtureAlternative); m.Bulk || m.Invitation {
		t.Errorf("alternative: %v %v", m.Bulk, m.Invitation)
	}
	if m := parse(t, crlf("From: a@example.org\nPrecedence: bulk\n\nx")); !m.Bulk {
		t.Error("Precedence: bulk")
	}
}

func TestReadsThreadingHeaders(t *testing.T) {
	m := parse(t, fixtureMixed)
	if !slices.Equal(m.InReplyTo, []string{"p1@example.org"}) || !slices.Equal(m.References, []string{"r1@example.org", "r2@example.org"}) {
		t.Fatalf("got %v %v", m.InReplyTo, m.References)
	}
}

func TestHeadersOnlyLeavesBodiesOut(t *testing.T) {
	m, err := ParseHeaders(fixtureAlternative, DefaultLimits())
	if err != nil || m.Subject != "Ärende" || m.HasText || m.HasHTML || len(m.Attachments) != 0 {
		t.Fatalf("got %+v %v", m, err)
	}
}

func TestLimitsAreEnforced(t *testing.T) {
	small := DefaultLimits()
	small.MessageBytes = 10
	shallow := DefaultLimits()
	shallow.Depth = 1
	few := DefaultLimits()
	few.Parts = 2
	for _, c := range []struct {
		b    []byte
		l    Limits
		want error
	}{
		{fixtureAlternative, small, ErrTooLarge}, {fixtureMixed, shallow, ErrTooDeep},
		{fixtureMixed, few, ErrTooManyParts}, {nil, DefaultLimits(), ErrNotAMessage},
	} {
		if _, err := Parse(c.b, c.l); !errors.Is(err, c.want) {
			t.Errorf("want %v, got %v", c.want, err)
		}
	}
}

func TestAHeaderOverItsLimitIsRefusedByTheParser(t *testing.T) {
	raw := crlf("From: a@example.org\nSubject: " + strings.Repeat("x", 2000) + "\n\nbody")
	tight := DefaultLimits()
	tight.HeaderBytes = 1000
	if _, err := Parse(raw, tight); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v", err)
	}
	roomy := DefaultLimits()
	roomy.HeaderBytes = 4000
	if m, err := Parse(raw, roomy); err != nil || m.TextBody != "body" {
		t.Fatalf("got %q %v", m.TextBody, err)
	}
}

func preview(body, headers string) string {
	return PreviewFromPartial([]byte(body), []byte(headers), 200)
}

func TestPreviewReadsCharacterReferences(t *testing.T) {
	head := "Content-Type: text/html; charset=us-ascii\r\n\r\n"
	for in, want := range map[string]string{
		"<p>TIDSBEGR&#196;NSAT tr&#xE4;ckern</p>":                     "TIDSBEGRÄNSAT träckern",
		"<p>&auml;r &Ouml;stra &aring; &eacute; &euro;5 &hellip;</p>": "är Östra å é €5 …",
		"<p>&amp;lt; is &lt;</p>":                                     "&lt; is <",
		"<p>&#99999999999; &#xD800; &bogus; & x</p>":                  "\uFFFD \uFFFD &bogus; & x",
	} {
		if got := preview(in, head); got != want {
			t.Errorf("%q: got %q", in, got)
		}
	}
}

func TestPreviewSkipsQuotesAndTags(t *testing.T) {
	if got := preview("<p>Hej</p><blockquote>old</blockquote>", "Content-Type: text/html; charset=utf-8\r\n\r\n"); got != "Hej" {
		t.Errorf("html: %q", got)
	}
	if got := preview("Hi there\r\n> quoted\r\nbye", "Content-Type: text/plain\r\n\r\n"); got != "Hi there bye" {
		t.Errorf("plain: %q", got)
	}
}

// An HTML mail's head (its title, styles and an Outlook-only comment) is never its preview, nor is
// a comment in its body; a sample that ends in the head gives none.
func TestPreviewLeavesOutTheHeadAndComments(t *testing.T) {
	head := "Content-Type: text/html; charset=utf-8\r\n\r\n"
	start := "<!doctype html><html><head><title>Notice</title><!--[if mso]><xml><o:OfficeDocumentSettings>" +
		"<o:PixelsPerInch>96</o:PixelsPerInch></o:OfficeDocumentSettings></xml><![endif]-->" +
		"<style>p { margin:13px 0; }</style></head><body>"
	if got := preview(start+"<p>Your key<!-- 42 --> expires</p><blockquote>old</blockquote>", head); got != "Your key expires" {
		t.Errorf("got %q", got)
	}
	if got := preview(start[:strings.Index(start, "</o:Pixels")], head); got != "" {
		t.Errorf("cut in the head: %q", got)
	}
}

// One part's start, fetched on its own, is read in its charset and transfer encoding, cut anywhere.
func TestPreviewFromAPartsStart(t *testing.T) {
	if got := PreviewFromPart([]byte("<head><style>p{}</style></head><p>R=E4kningen =E4r h=E4r</p>=\r\n<p>m=E"), true, "iso-8859-1", "quoted-printable", 200); got != "Räkningen är här m" {
		t.Errorf("got %q", got)
	}
	if got := PreviewFromPart([]byte("Hej v"), false, "utf-8", "7bit", 200); got != "Hej v" {
		t.Errorf("plain: %q", got)
	}
}

func TestPreviewFromTruncatedMultipartQuotedPrintable(t *testing.T) {
	head := "Content-Type: multipart/alternative; boundary=\"b1\"\r\n\r\n"
	body := string(crlf("--b1\nContent-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: quoted-printable\n\nHej =C3=A5=C3=A4 v="))
	if got := preview(body, head); got != "Hej åä v" {
		t.Errorf("got %q", got)
	}
	if got := preview(body[:len(body)-1]+"=C", head); !strings.HasPrefix(got, "Hej åä") {
		t.Errorf("cut: %q", got)
	}
}

func TestPreviewFromBase64Part(t *testing.T) {
	enc := base64.StdEncoding.EncodeToString([]byte("Hej världen"))
	got := preview(enc[:len(enc)-3], "Content-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n")
	if !strings.HasPrefix(got, "Hej v") || utf8.RuneCountInString(got) < 5 {
		t.Errorf("got %q", got)
	}
}

func TestPreviewTrimsCutUTF8(t *testing.T) {
	head := "Content-Type: text/plain; charset=utf-8\r\n\r\n"
	b := "åäö"
	if got := preview(b[:5], head); got != "åä" {
		t.Errorf("got %q", got)
	}
	if got := preview(b[:1], head); got != "" {
		t.Errorf("got %q", got)
	}
}

func TestLongAddressInputIsLinearInTheParser(t *testing.T) {
	value := strings.Repeat("a", 500_000) + "@" + strings.Repeat(":", 500_000)
	raw := []byte("From: " + value + "\r\n\r\n")
	counts := steps(t, func() { _, _ = ParseHeaders(raw, DefaultLimits()) })
	atMostOnePass(t, counts, "header", len(raw))
	// Each character is written once to the name's text and once to the address's.
	atMostOnePass(t, counts, "address", 2*len(value))
	atMostOnePass(t, counts, "addrspec", len(value))
}

// Multiparts nested and side by side, with lines that look like delimiters and are not, CR-only
// and bare-LF line ends: every part reads back as written.
func TestNestedPartsReadBackWhateverTheirLines(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xB0B0000, 0))
	noise := []string{"--", "--x", "-- b0", "--b0x", "plain", "\r", "a\rb", ""}
	for round := range 60 {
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
		m := parse(t, []byte("From: a@example.org\r\nSubject: x\r\nMIME-Version: 1.0\r\n"+inner))
		var read []string
		for _, a := range m.Attachments {
			read = append(read, string(a.Data))
		}
		slices.Sort(read)
		slices.Sort(texts)
		if !slices.Equal(read, texts) {
			t.Fatalf("round %d: read %q, wrote %q", round, read, texts)
		}
	}
}

func TestATextAttachmentIsNotThePreview(t *testing.T) {
	body := "--m\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=log.txt\r\n\r\nERROR 42 in the log\r\n--m\r\nContent-Type: text/plain\r\n\r\nHej Bo, se loggen.\r\n--m--\r\n"
	if got := preview(body, "Content-Type: multipart/mixed; boundary=\"m\"\r\n\r\n"); got != "Hej Bo, se loggen." {
		t.Errorf("got %q", got)
	}
}

func TestAnInlineTextFileIsNotThePreview(t *testing.T) {
	body := "--m\r\nContent-Type: text/plain; name=log.txt\r\nContent-Disposition: inline; filename=log.txt\r\n\r\nERROR 42 in the log\r\n--m\r\nContent-Type: text/plain\r\n\r\nHej Bo, se loggen.\r\n--m--\r\n"
	if got := preview(body, "Content-Type: multipart/mixed; boundary=\"m\"\r\n\r\n"); got != "Hej Bo, se loggen." {
		t.Errorf("got %q", got)
	}
}

func withText(n int) Limits {
	l := DefaultLimits()
	l.TextBytes = n
	return l
}

func TestATextLimitCutsTheTextWhileItIsRead(t *testing.T) {
	long := strings.Repeat("abcdefghij", 1000)
	raw := []byte("From: bo@example.org\r\nContent-Type: text/plain\r\n\r\n" + long)
	cut, err := Parse(raw, withText(100))
	if err != nil || len(cut.TextBody) != 100 || !cut.TextShortened {
		t.Fatalf("got %d %v %v", len(cut.TextBody), cut.TextShortened, err)
	}
	if whole := parse(t, raw); whole.TextBody != long || whole.TextShortened {
		t.Fatal("the whole text was cut")
	}
}

func TestATextLimitKeepsTheBeginningWhateverTheEncoding(t *testing.T) {
	text := strings.Repeat("Привет мир ", 2000)
	for _, enc := range []string{"quoted-printable", "base64"} {
		var body string
		if enc == "base64" {
			s := base64.StdEncoding.EncodeToString([]byte(text))
			var lines []string
			for len(s) > 76 {
				lines, s = append(lines, s[:76]), s[76:]
			}
			body = strings.Join(append(lines, s), "\r\n")
		} else {
			var hex strings.Builder
			for _, c := range []byte(text) {
				fmt.Fprintf(&hex, "=%02X", c)
			}
			s := hex.String()
			var lines []string
			for len(s) > 72 {
				lines, s = append(lines, s[:72]), s[72:]
			}
			body = strings.Join(append(lines, s), "=\r\n")
		}
		raw := []byte("From: bo@example.org\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: " + enc + "\r\n\r\n" + body)
		for _, limit := range []int{10_000, 10_001, 10_003} {
			cut, err := Parse(raw, withText(limit))
			if err != nil || !cut.TextShortened || !strings.HasPrefix(text, cut.TextBody) || len(cut.TextBody) <= limit-4 {
				t.Errorf("%s %d: %d bytes, %v %v", enc, limit, len(cut.TextBody), cut.TextShortened, err)
			}
		}
	}
}

func TestATextLimitCutsOnAWholeCharacterInAnyCharset(t *testing.T) {
	text := strings.Repeat("日本語のテキスト", 500)
	for _, c := range []struct {
		label string
		b     []byte
	}{
		{"shift_jis", mustEncode(t, japanese.ShiftJIS.NewEncoder().String, text)},
		{"utf-16be", mustEncode(t, unicode.UTF16(unicode.BigEndian, unicode.IgnoreBOM).NewEncoder().String, text)},
		{"euc-jp", mustEncode(t, japanese.EUCJP.NewEncoder().String, text)},
	} {
		raw := append([]byte("From: bo@example.org\r\nContent-Type: text/plain; charset="+c.label+"\r\nContent-Transfer-Encoding: 8bit\r\n\r\n"), c.b...)
		for _, limit := range []int{1001, 1002, 1003} {
			m, err := Parse(raw, withText(limit))
			if err != nil || m.TextBody == "" || !strings.HasPrefix(text, m.TextBody) {
				t.Errorf("%s %d: %q %v", c.label, limit, m.TextBody, err)
			}
		}
	}
}

func mustEncode(t *testing.T, f func(string) (string, error), s string) []byte {
	t.Helper()
	out, err := f(s)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(out)
}

// Any bytes, any small limit: reading never panics and never keeps more text than allowed.
func TestATextLimitHoldsOverArbitraryBytes(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x7E57B17E, 0))
	encodings := []string{"", "quoted-printable", "base64", "8bit"}
	charsets := []string{"", "utf-8", "shift_jis", "utf-16", "iso-8859-1"}
	for range 500 {
		noise := make([]byte, rng.IntN(600))
		for i := range noise {
			noise[i] = byte(rng.IntN(256))
		}
		limit := rng.IntN(200)
		head := "From: a@example.org\r\nContent-Type: text/plain; charset=" + charsets[rng.IntN(len(charsets))] +
			"\r\nContent-Transfer-Encoding: " + encodings[rng.IntN(len(encodings))] + "\r\n\r\n"
		m, err := Parse(append([]byte(head), noise...), withText(limit))
		if err == nil && utf8.RuneCountInString(m.TextBody) > max(limit, 0) && limit > 0 {
			t.Fatalf("%d characters kept with a limit of %d", utf8.RuneCountInString(m.TextBody), limit)
		}
	}
}

func TestOutlookStyleInvitationHasCalendarPart(t *testing.T) {
	m := parse(t, fixtureOutlookInvitation)
	if m.Calendar == nil || m.Calendar.Method != "REQUEST" || !strings.Contains(string(m.Calendar.Data), "UID:u1@example.org") {
		t.Fatalf("calendar %+v", m.Calendar)
	}
	if !m.Invitation || m.TextBody != "Planning meeting" || m.HTMLBody != "<p>Planning meeting</p>" {
		t.Fatalf("got %+v", m)
	}
}

func TestICSAttachmentWithMethodInBody(t *testing.T) {
	m := parse(t, fixtureICSAttachment("CANCEL"))
	if m.Calendar == nil || m.Calendar.Method != "CANCEL" || !m.Invitation ||
		!slices.ContainsFunc(m.Attachments, func(a Attachment) bool { return a.Filename == "invite.ics" }) {
		t.Fatalf("got %+v", m)
	}
}

func TestReplyIsAnInvitationMessage(t *testing.T) {
	if m := parse(t, fixtureICSAttachment("reply")); m.Calendar == nil || m.Calendar.Method != "REPLY" || !m.Invitation {
		t.Fatalf("got %+v", m.Calendar)
	}
}

func TestPublishIsNot(t *testing.T) {
	m := parse(t, fixtureICSAttachment("PUBLISH"))
	if m.Calendar == nil || m.Calendar.Method != "PUBLISH" || m.Invitation || len(m.Attachments) != 1 {
		t.Fatalf("got %+v", m)
	}
}

func TestAMessageWithoutCalendarHasNone(t *testing.T) {
	if parse(t, fixtureAlternative).Calendar != nil {
		t.Fatal("a calendar out of nowhere")
	}
}

func TestOversizedCalendarPartIsOnlyAnAttachment(t *testing.T) {
	line := "X-PAD:" + strings.Repeat("a", 70) + "\r\n"
	raw := "From: org@example.org\r\nContent-Type: multipart/mixed; boundary=\"mix\"\r\n\r\n--mix\r\n" +
		"Content-Type: text/calendar; charset=utf-8; method=REQUEST\r\nContent-Disposition: attachment; filename=\"big.ics\"\r\n\r\n" +
		"BEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\n" + strings.Repeat(line, (600<<10)/len(line)) + "END:VCALENDAR\r\n--mix--\r\n"
	m := parse(t, []byte(raw))
	if m.Calendar != nil || m.Invitation || len(m.Attachments) != 1 || m.Attachments[0].MIMEType != "text/calendar" {
		t.Fatalf("got %+v", m.Calendar)
	}
}

func TestHeadersAloneMarkEveryHandledMethod(t *testing.T) {
	for _, method := range []string{"REQUEST", "add", "CANCEL", "REPLY"} {
		if m, _ := ParseHeaders(crlf("From: a@example.org\nContent-Type: text/calendar; method="+method+"\n\nx"), DefaultLimits()); !m.Invitation {
			t.Errorf("%s", method)
		}
	}
	if m, _ := ParseHeaders(crlf("From: a@example.org\nContent-Type: text/calendar; method=PUBLISH\n\nx"), DefaultLimits()); m.Invitation {
		t.Error("PUBLISH")
	}
}

func TestPreviewOfAMessage(t *testing.T) {
	if got := Preview(parse(t, fixtureAlternative), 200); got != "Hello plain" {
		t.Errorf("text: %q", got)
	}
	if got := Preview(Message{HTMLBody: "<p>Hi <b>there</b></p>", HasHTML: true}, 200); got != "Hi there" {
		t.Errorf("html: %q", got)
	}
}
