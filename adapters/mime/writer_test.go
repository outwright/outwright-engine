// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/textcodec"
)

// The tests of Tests/OutwrightMIMETests/WriterTests.swift and ExtraHeaderTests.swift.

func outgoing(subject string) Outgoing {
	data := make([]byte, 200)
	for i := range data {
		data[i] = byte(i)
	}
	return Outgoing{
		From: Address{Name: "Göran", Email: "j@example.org"}, To: []Address{{Name: "Bo", Email: "bo@example.org"}},
		Cc: []Address{{Email: "cc@example.org"}}, Bcc: []Address{{Email: "hidden@example.org"}},
		Subject:     subject,
		TextBody:    "Hej Bo!\nÅäö är bra. " + strings.Repeat("lång rad ", 30),
		HTMLBody:    "<p>Hej <b>Bo</b> åäö</p>",
		Attachments: []Attachment{{Filename: "räkning.pdf", MIMEType: "application/pdf", Data: data}},
		InReplyTo:   "p1@example.org", References: []string{"r1@example.org", "p1@example.org"},
		Date: time.Unix(1_800_000_000, 0), MessageID: "out1@example.org",
	}
}

func write(t *testing.T, m Outgoing, bcc bool) []byte {
	t.Helper()
	b, err := Write(m, bcc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func headLines(b []byte) []string {
	head, _, _ := strings.Cut(string(b), "\r\n\r\n")
	return strings.Split(head, "\r\n")
}

func linesWithin(t *testing.T, b []byte) {
	t.Helper()
	for _, l := range strings.Split(string(b), "\r\n") {
		if len(l) > 998 {
			t.Fatalf("a line of %d bytes", len(l))
		}
	}
}

func TestInlinePicturesGoWithTheHTMLInARelatedPart(t *testing.T) {
	m := outgoing("Räkning åäö")
	m.HTMLBody = `<p>Se <img src="cid:pic@example.org"></p>`
	m.Attachments = append(m.Attachments, Attachment{Filename: "pic.png", MIMEType: "image/png", ContentID: "pic@example.org", Inline: true, Data: []byte{1, 2, 3}})
	b := write(t, m, false)
	s := string(b)
	related, picture, file := strings.Index(s, "Content-Type: multipart/related"), strings.Index(s, "Content-ID: <pic@example.org>"), strings.Index(s, "Content-Disposition: attachment")
	if !strings.HasPrefix(s, "Date:") || !strings.Contains(s, "Content-Type: multipart/mixed") || related < 0 || picture < related || file < picture {
		t.Fatalf("order %d %d %d", related, picture, file)
	}
	r := parse(t, b)
	var names []string
	for _, a := range r.Attachments {
		names = append(names, a.Filename)
		if a.ContentID == "pic@example.org" && !a.Inline {
			t.Error("the picture is not inline")
		}
	}
	slices.Sort(names)
	if !strings.Contains(r.HTMLBody, "cid:pic@example.org") || !slices.Equal(names, []string{"pic.png", "räkning.pdf"}) {
		t.Fatalf("read %q %v", r.HTMLBody, names)
	}
}

func TestAUTF8TextAttachmentSaysItsCharset(t *testing.T) {
	m := outgoing("x")
	m.Attachments = []Attachment{{Filename: "report.txt", MIMEType: "text/plain", Data: []byte("Räkning åäö")}}
	b := write(t, m, false)
	s := string(b)
	part := strings.Index(s, "Content-Disposition: attachment")
	if !strings.HasSuffix(s[:part], "\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n") {
		t.Fatalf("headers %q", s[max(0, part-120):part])
	}
	if r := parse(t, b); len(r.Attachments) != 1 || r.Attachments[0].MIMEType != "text/plain" {
		t.Fatalf("read %+v", r.Attachments)
	}
}

func TestALineStartingFromIsNeverWrittenAsIs(t *testing.T) {
	m := outgoing("x")
	m.TextBody, m.HTMLBody, m.Attachments = "From the meeting:\nFrom here on\nnot From here", "", nil
	b := write(t, m, false)
	for _, l := range strings.Split(string(b), "\r\n") {
		if strings.HasPrefix(l, "From ") {
			t.Fatalf("written as is: %q", l)
		}
	}
	if r := parse(t, b); r.TextBody != m.TextBody {
		t.Fatalf("read %q", r.TextBody)
	}
}

func TestWriterRoundTripsThroughParser(t *testing.T) {
	src := outgoing("Räkning åäö")
	m := parse(t, write(t, src, false))
	if m.Subject != src.Subject || len(m.From) != 1 || !m.From[0].Equal(src.From) || m.From[0].Name != "Göran" ||
		len(m.To) != 1 || m.To[0].Name != "Bo" || len(m.Cc) != 1 || !m.Cc[0].Equal(src.Cc[0]) {
		t.Fatalf("addresses %+v %+v %+v", m.From, m.To, m.Cc)
	}
	if m.TextBody != src.TextBody || m.HTMLBody != src.HTMLBody || len(m.Attachments) != 1 ||
		m.Attachments[0].Filename != "räkning.pdf" || !bytes.Equal(m.Attachments[0].Data, src.Attachments[0].Data) {
		t.Fatalf("bodies %q %q %+v", m.TextBody, m.HTMLBody, m.Attachments)
	}
	if m.MessageID != "out1@example.org" || !slices.Equal(m.InReplyTo, []string{"p1@example.org"}) ||
		!slices.Equal(m.References, src.References) || !m.Date.Equal(src.Date) {
		t.Fatalf("ids %q %v %v %v", m.MessageID, m.InReplyTo, m.References, m.Date)
	}
}

func TestStripsCRLFNULFromHeaders(t *testing.T) {
	b := write(t, outgoing("a\r\nBcc: x@example.org\x00"), false)
	n := 0
	for _, l := range headLines(b) {
		if strings.HasPrefix(l, "Subject:") {
			n++
		}
		if strings.HasPrefix(l, "Bcc:") {
			t.Fatal("an injected Bcc")
		}
	}
	if n != 1 || bytes.IndexByte(b, 0) >= 0 {
		t.Fatalf("%d subjects, NUL %v", n, bytes.IndexByte(b, 0) >= 0)
	}
}

func TestOmitsBccUnlessAsked(t *testing.T) {
	if strings.Contains(string(write(t, outgoing("x"), false)), "Bcc:") {
		t.Error("a Bcc unasked")
	}
	if !strings.Contains(string(write(t, outgoing("x"), true)), "Bcc: hidden@example.org") {
		t.Error("no Bcc asked for")
	}
}

func TestUsesCRLFAndShortLines(t *testing.T) {
	b := write(t, outgoing("x"), false)
	if strings.Contains(strings.ReplaceAll(string(b), "\r\n", ""), "\n") {
		t.Fatal("a bare LF")
	}
	linesWithin(t, b)
}

func TestPlainMessageHasNoMultipart(t *testing.T) {
	m := outgoing("x")
	m.HTMLBody, m.Attachments = "", nil
	b := write(t, m, false)
	if strings.Contains(string(b), "multipart") || parse(t, b).TextBody != m.TextBody {
		t.Fatal("a plain message is not plain")
	}
}

func TestNoHeaderLinePassesTheLimitAndItAllReadsBack(t *testing.T) {
	longName := strings.Repeat("😀", 110) + ".pdf"
	m := outgoing("x")
	m.From = Address{Name: strings.Repeat("Anna Lind ", 200), Email: "j@example.org"}
	m.To = []Address{{Name: strings.Repeat("Ärlig ", 300), Email: "bo@example.org"}}
	m.Attachments = []Attachment{{Filename: longName, MIMEType: "application/pdf", Data: []byte{1, 2, 3}}}
	b := write(t, m, false)
	linesWithin(t, b)
	r := parse(t, b)
	if r.Attachments[0].Filename != longName || r.From[0].Name != strings.TrimSpace(m.From.Name) || r.To[0].Name != strings.TrimSpace(m.To[0].Name) {
		t.Fatalf("read %q %q %q", r.Attachments[0].Filename, r.From[0].Name, r.To[0].Name)
	}
}

func TestAnIDTooLongForALineIsLeftOut(t *testing.T) {
	huge := strings.Repeat("x", 1200) + "@example.org"
	m := outgoing("x")
	m.InReplyTo, m.References = huge, []string{"r1@example.org", huge}
	m.Attachments = []Attachment{{Filename: "a.png", MIMEType: "image/png", ContentID: huge, Inline: true, Data: []byte{1}}}
	b := write(t, m, false)
	linesWithin(t, b)
	if r := parse(t, b); !slices.Equal(r.References, []string{"r1@example.org"}) {
		t.Fatalf("references %v", r.References)
	}
}

func TestAnOwnMessageIDTooLongIsRefused(t *testing.T) {
	m := outgoing("x")
	m.MessageID = strings.Repeat("x", 1200) + "@example.org"
	if _, err := Write(m, false); !errors.Is(err, ErrNotAMessage) {
		t.Fatalf("got %v", err)
	}
}

func TestArbitraryHeaderTextStaysWithinTheLimit(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xC0FFEE, 0))
	pieces := []string{"a", " ", "ö", "😀", "\"", "=?", "x", "\\", "\t", ";", ","}
	noise := func() string {
		var b strings.Builder
		for range rng.IntN(1500) {
			b.WriteString(pieces[rng.IntN(len(pieces))])
		}
		return b.String()
	}
	for range 60 {
		m := outgoing(noise())
		m.From = Address{Name: noise(), Email: "j@example.org"}
		m.To = []Address{{Name: noise(), Email: "bo@example.org"}}
		m.Attachments = []Attachment{{Filename: noise(), MIMEType: "text/plain", Data: []byte{1}}}
		linesWithin(t, write(t, m, false))
	}
}

func TestALongPlainSubjectIsFoldedNotEncoded(t *testing.T) {
	subject := strings.TrimSpace(strings.Repeat("Minutes of the planning meeting ", 6))
	b := write(t, outgoing(subject), false)
	lines := headLines(b)
	start := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "Subject:") })
	folded := []string{lines[start]}
	for _, l := range lines[start+1:] {
		if !strings.HasPrefix(l, " ") {
			break
		}
		folded = append(folded, l)
	}
	if len(folded) < 2 {
		t.Fatal("not folded")
	}
	for _, l := range folded {
		if strings.Contains(l, "=?") || len(l) > 78 {
			t.Fatalf("line %q", l)
		}
	}
	if parse(t, b).Subject != subject {
		t.Fatal("read back differently")
	}
}

func TestABlankSenderAddressIsRefused(t *testing.T) {
	m := outgoing("x")
	m.From = Address{Name: "Göran", Email: "  \t "}
	if _, err := Write(m, false); !errors.Is(err, ErrNotAMessage) {
		t.Fatalf("got %v", err)
	}
}

func TestABlankRecipientAddressIsLeftOut(t *testing.T) {
	m := outgoing("x")
	m.To = []Address{{Name: "Nobody", Email: " "}, {Name: "Bo", Email: "bo@example.org"}}
	b := write(t, m, false)
	if strings.Contains(string(b), "<>") {
		t.Fatal("Name <> written")
	}
	if r := parse(t, b); len(r.To) != 1 || r.To[0].Email != "bo@example.org" {
		t.Fatalf("to %+v", r.To)
	}
}

func TestABodyTooLargeIsRefusedWithoutAttachments(t *testing.T) {
	m := outgoing("x")
	m.HTMLBody, m.Attachments = "", nil
	m.TextBody = strings.Repeat("a", DefaultLimits().MessageBytes/2+1)
	if _, err := Write(m, false); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v", err)
	}
}

func TestADisplayNameWithoutSpacesStaysWithinTheLimit(t *testing.T) {
	address := strings.Repeat("a", 240) + "@example.org"
	for _, name := range []string{strings.Repeat("x", 900), strings.Repeat(`"`, 900), strings.Repeat(`\`, 800)} {
		m := outgoing("x")
		m.From = Address{Name: name, Email: address}
		m.To = []Address{{Name: name, Email: address}}
		b := write(t, m, false)
		linesWithin(t, b)
		if r := parse(t, b); r.From[0].Name != name || r.From[0].Email != address {
			t.Fatalf("%.10q…: read %.20q %q", name, r.From[0].Name, r.From[0].Email)
		}
	}
}

func TestNoHeaderLineIsOnlyWhiteSpace(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x5EEDF01D, 0))
	pieces := []string{"a", "bb", " ", "  ", "   "}
	blank := func(lines []string) bool {
		return slices.ContainsFunc(lines, func(l string) bool { return l != "" && strings.Trim(l, " \t") == "" })
	}
	for range 80 {
		var b strings.Builder
		for range rng.IntN(300) {
			b.WriteString(pieces[rng.IntN(len(pieces))])
		}
		m := outgoing(b.String())
		m.From = Address{Name: b.String(), Email: "j@example.org"}
		if blank(headLines(write(t, m, false))) {
			t.Fatalf("a blank header line for %q", b.String())
		}
	}
	if blank(headLines(write(t, outgoing(strings.Repeat("a", 70)+"  "+strings.Repeat("b", 100)), false))) {
		t.Fatal("a blank header line at the edge")
	}
}

func TestAnAddressLongerThanSMTPTakesIsRefused(t *testing.T) {
	m := outgoing("x")
	m.Cc = []Address{{Email: strings.Repeat("a", 250) + "@example.org"}}
	if _, err := Write(m, false); !errors.Is(err, ErrNotAMessage) {
		t.Fatalf("got %v", err)
	}
}

func TestTellsWhichMessageIDsCanBeWritten(t *testing.T) {
	if !CanWriteMessageID("a@example.org") || CanWriteMessageID(" ") || CanWriteMessageID(strings.Repeat("x", 1000)+"@example.org") {
		t.Fatal("wrong")
	}
}

func TestDatesBefore1970RoundTrip(t *testing.T) {
	for _, s := range []int64{-1, -86_400, -86_401, -1_000_000_000, -2_208_988_800} {
		d := time.Unix(s, 0)
		if back, ok := parseDate(formatDate(d)); !ok || !back.Equal(d) {
			t.Errorf("%d: %q", s, formatDate(d))
		}
	}
	if got := formatDate(time.Unix(-1, 0)); got != "Wed, 31 Dec 1969 23:59:59 +0000" {
		t.Errorf("got %q", got)
	}
	if d, _ := parseDate("Sun, 20 Jul 1969 20:17:40 +0000"); d.Unix() != -14_182_940 {
		t.Errorf("got %v", d)
	}
}

func TestADateBefore1900IsWrittenAs1900(t *testing.T) {
	if got := formatDate(time.Unix(-3_000_000_000, 0)); got != "Mon, 01 Jan 1900 00:00:00 +0000" {
		t.Errorf("got %q", got)
	}
}

var replyICS = []byte("BEGIN:VCALENDAR\r\nMETHOD:REPLY\r\nBEGIN:VEVENT\r\nUID:u1@example.org\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")

func reply(method string) Outgoing {
	m := outgoing("Accepted: Planning")
	m.TextBody, m.Attachments = "Göran has accepted.", nil
	m.Calendar = &CalendarPart{Method: method, Data: replyICS}
	return m
}

func TestCalendarReplyRoundTrips(t *testing.T) {
	b := write(t, reply("REPLY"), false)
	m := parse(t, b)
	if m.Calendar == nil || m.Calendar.Method != "REPLY" || !bytes.Equal(m.Calendar.Data, replyICS) ||
		m.TextBody != "Göran has accepted." || m.HasHTML || !m.Invitation {
		t.Fatalf("read %+v", m)
	}
	s := string(b)
	i := slices.IndexFunc(strings.Split(s, "\r\n"), func(l string) bool { return strings.HasPrefix(l, "Content-Type: text/calendar") })
	line := strings.Split(s, "\r\n")[i]
	if !strings.Contains(s, "multipart/alternative") || !strings.Contains(line, "method=REPLY") || !strings.Contains(line, "charset=utf-8") {
		t.Fatalf("written %q", line)
	}
}

func TestCalendarWithAttachmentsKeepsBoth(t *testing.T) {
	src := reply("REPLY")
	src.Attachments = outgoing("x").Attachments
	m := parse(t, write(t, src, false))
	if m.Calendar == nil || !bytes.Equal(m.Calendar.Data, replyICS) || !slices.ContainsFunc(m.Attachments, func(a Attachment) bool { return a.Filename == "räkning.pdf" }) {
		t.Fatalf("read %+v", m)
	}
}

func TestCalendarHeaderValuesAreStripped(t *testing.T) {
	b := write(t, reply("REPLY\r\nBcc: x@example.org\x00"), false)
	lines := strings.Split(string(b), "\r\n")
	n := 0
	for _, l := range lines {
		if strings.HasPrefix(l, "Bcc:") {
			t.Fatal("an injected Bcc")
		}
		if strings.HasPrefix(l, "Content-Type: text/calendar") {
			n++
		}
	}
	if bytes.IndexByte(b, 0) >= 0 || n != 1 || !bytes.Equal(parse(t, b).Calendar.Data, replyICS) {
		t.Fatal("wrong")
	}
}

func withExtra(h ...Header) Outgoing {
	return Outgoing{From: Address{Email: "j@example.org"}, To: []Address{{Email: "bo@example.org"}}, Subject: "Hi",
		TextBody: "text", Date: time.Unix(1_800_000_000, 0), MessageID: "x1@example.org", ExtraHeaders: h}
}

func TestExtraHeadersAreWrittenAmongTheHeaders(t *testing.T) {
	head, _, _ := strings.Cut(string(write(t, withExtra(Header{"X-Test", "one"}), false)), "\r\n\r\n")
	if !strings.Contains(head, "\r\nX-Test: one") {
		t.Fatalf("head %q", head)
	}
}

func TestExtraHeadersLoseTheirLineBreaks(t *testing.T) {
	b := write(t, withExtra(Header{"X-Te\r\nst", "a\r\nBcc: evil@example.org\x00b"}), false)
	lines := headLines(b)
	if slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "Bcc:") }) || bytes.IndexByte(b, 0) >= 0 ||
		!slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "X-Test: ") }) {
		t.Fatalf("lines %q", lines)
	}
}

// The injection the plan's Review Focus names, through every field a sender fills in.
func TestWrittenHeadersCannotBeInjected(t *testing.T) {
	evil := "x\r\nBcc: evil@example.org\nX-Evil: 1\x00"
	m := outgoing(evil)
	m.From.Name = evil
	m.To = []Address{{Name: evil, Email: "bo@example.org"}}
	m.Attachments = []Attachment{{Filename: evil, MIMEType: "text/plain\r\nX-Evil: 2", Data: []byte("a")}}
	m.ExtraHeaders = []Header{{Name: "X-Ok" + evil, Value: evil}}
	b := write(t, m, false)
	linesWithin(t, b)
	for _, l := range strings.Split(string(b), "\r\n") {
		if strings.HasPrefix(l, "Bcc:") || strings.HasPrefix(l, "X-Evil:") {
			t.Fatalf("injected: %q", l)
		}
	}
	r := parse(t, b)
	if len(r.To) != 1 || r.To[0].Email != "bo@example.org" || len(r.Bcc) != 0 || len(r.Attachments) != 1 {
		t.Fatalf("read %+v %+v %d", r.To, r.Bcc, len(r.Attachments))
	}
}

func TestWriteThenParseKeepsTheMessage(t *testing.T) {
	inline := outgoing("Bilder 🌅 och text")
	inline.HTMLBody = `<p><img src="cid:sun@example.org"></p>`
	inline.Attachments = append(inline.Attachments, Attachment{Filename: "sun.png", MIMEType: "image/png", ContentID: "sun@example.org", Inline: true, Data: []byte{9, 8, 7}})
	for name, src := range map[string]Outgoing{"full": outgoing("Räkning åäö"), "inline": inline, "calendar": reply("REPLY")} {
		m := parse(t, write(t, src, false))
		if m.Subject != src.Subject || m.TextBody != src.TextBody || m.From[0].Name != src.From.Name {
			t.Errorf("%s: %q %q", name, m.Subject, m.TextBody)
		}
		if src.Calendar == nil && m.HTMLBody != src.HTMLBody {
			t.Errorf("%s: html %q", name, m.HTMLBody)
		}
		if src.Calendar != nil {
			if m.Calendar == nil || !bytes.Equal(m.Calendar.Data, src.Calendar.Data) {
				t.Errorf("%s: calendar %+v", name, m.Calendar)
			}
			continue
		}
		if len(m.Attachments) != len(src.Attachments) {
			t.Errorf("%s: %d attachments", name, len(m.Attachments))
		}
	}
}

// Tricky text (encoded-word lookalikes, quotes and backslashes in a quoted local part, CR LF, NUL)
// is written with no line past 998 and read back with its subject.
func TestWriteThenParseKeepsTrickyText(t *testing.T) {
	for _, c := range [][4]string{
		{"Räkning åäö", "Göran", "Hej\nBo", "a.pdf"},
		{"=?x?=", "\"\\", "From x", "\x00\r\n"},
		{"a b", "Bob", "x", "a.pdf"},
		{"a\\\"b \r\n\"", "Bob", "x", "a.pdf"},
	} {
		subject, name, body, filename := c[0], c[1], c[2], c[3]
		m := outgoing(subject)
		m.From.Name, m.TextBody = name, body
		local := subject
		if len(local) > 60 {
			local = local[:60]
		}
		m.Cc = []Address{{Name: name, Email: "\"" + local + "\"@example.org"}}
		m.Attachments = []Attachment{{Filename: filename, MIMEType: "application/octet-stream", Data: []byte(body)}}
		b, err := Write(m, false)
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(b), "\r\n") {
			if len(l) > 998 {
				t.Fatalf("%q: a line of %d", subject, len(l))
			}
		}
		r, err := Parse(b, DefaultLimits())
		if err != nil {
			t.Fatalf("%q: written but not read: %v", subject, err)
		}
		if want := strings.TrimSpace(cleanHeader(subject)); strings.TrimSpace(r.Subject) != want {
			t.Fatalf("subject %q became %q", want, r.Subject)
		}
	}
}

// Runs of spaces, a long media type and a long extra header name: none may give a line past 998.
func TestNoLongRunOrTokenPassesTheLimit(t *testing.T) {
	long := "a" + strings.Repeat(" ", 2000) + "b"
	for name, m := range map[string]Outgoing{
		"subject": outgoing(long),
		"blank":   outgoing(strings.Repeat(" ", 1500)),
		"name":    func() Outgoing { m := outgoing("x"); m.From.Name = long; return m }(),
		"media type": func() Outgoing {
			m := outgoing("x")
			m.Attachments[0].MIMEType = "a/" + strings.Repeat("b", 2000)
			return m
		}(),
		"extra header": func() Outgoing {
			m := outgoing("x")
			m.ExtraHeaders = []Header{{Name: strings.Repeat("X", 2000), Value: "v"}}
			return m
		}(),
	} {
		b := write(t, m, false)
		for _, l := range strings.Split(string(b), "\r\n") {
			if len(l) > 998 {
				t.Errorf("%s: a line of %d bytes", name, len(l))
			}
		}
	}
	if r := parse(t, write(t, outgoing(long), false)); r.Subject != long {
		t.Errorf("the subject read back as %d characters", len(r.Subject))
	}
	m := outgoing("x")
	m.From.Name = long
	if r := parse(t, write(t, m, false)); r.From[0].Name != long {
		t.Errorf("the name read back as %d characters", len(r.From[0].Name))
	}
}

func TestAReplyToAQuotedLocalPartWritesItIntact(t *testing.T) {
	received, err := Parse([]byte("From: Bob <\"a b\"@example.org>\r\nTo: j@example.org\r\nSubject: Hi\r\n\r\nHello\r\n"), DefaultLimits())
	if err != nil || len(received.From) != 1 {
		t.Fatalf("%v %+v", err, received.From)
	}
	m := outgoing("Re: Hi")
	m.To, m.Cc, m.Bcc = received.From, nil, nil
	m.To[0].Name = strings.Repeat("Robert ", 10)
	b := write(t, m, false)
	reply, err := Parse(b, DefaultLimits())
	if err != nil || len(reply.To) != 1 || reply.To[0].Email != `"a b"@example.org` {
		t.Fatalf("%v %+v", err, reply.To)
	}
	if !strings.Contains(string(b), `<"a b"@example.org>`) {
		t.Fatal("the quoted local part was folded or changed")
	}
}

func TestAQuotedLocalPartWithALineBreakIsWrittenWithoutIt(t *testing.T) {
	m := outgoing("x")
	m.To = []Address{{Name: "Bo", Email: "\"a \r\nBcc: evil@example.org\"@example.org"}}
	b := write(t, m, false)
	for _, l := range headLines(b) {
		if strings.HasPrefix(l, "Bcc:") {
			t.Fatalf("a header was injected: %q", l)
		}
	}
	reply, err := Parse(b, DefaultLimits())
	if err != nil || len(reply.To) != 1 || reply.To[0].Email != `"a Bcc: evil@example.org"@example.org` {
		t.Fatalf("%v %+v", err, reply.To)
	}
}

// A parent's Message-ID with bytes outside printable ASCII is left out of In-Reply-To and
// References, so the reply needs no SMTPUTF8 and still goes; a message's own is made anew.
func TestAMessageIDOutsidePrintableASCIIIsLeftOut(t *testing.T) {
	m := outgoing("x")
	m.InReplyTo = "café@example.org"
	m.References = []string{"café@example.org", "r1@example.org"}
	b := write(t, m, false)
	head := string(b[:bytes.Index(b, []byte("\r\n\r\n"))])
	for i := 0; i < len(head); i++ {
		if c := head[i]; c >= 0x7f || (c < 0x20 && c != '\r' && c != '\n' && c != '\t') {
			t.Fatalf("byte %#x in the headers", c)
		}
	}
	if r := parse(t, b); len(r.InReplyTo) != 0 || !slices.Equal(r.References, []string{"r1@example.org"}) {
		t.Fatalf("in reply to %v, references %v", r.InReplyTo, r.References)
	}
	if CanWriteMessageID("café@example.org") {
		t.Fatal("a non-ASCII own id can be written")
	}
}

func TestQuotedPrintableNeverStartsALineWithFrom(t *testing.T) {
	for column := 60; column <= 90; column++ {
		for _, pad := range []string{"a", "=", " ", "é"} {
			text := strings.Repeat(pad, column) + "From me, and From you\nFrom here"
			encoded := encodeQuotedPrintable(text)
			for line := range strings.SplitSeq(string(encoded), "\r\n") {
				if strings.HasPrefix(line, "From ") {
					t.Fatalf("a line starts with From after %d of %q: %q", column, pad, encoded)
				}
				if len(line) > 76 {
					t.Fatalf("a line of %d characters: %q", len(line), line)
				}
			}
			if got := string(textcodec.QuotedPrintable(encoded, false)); got != strings.ReplaceAll(text, "\n", "\r\n") {
				t.Fatalf("read back %q from %q", got, encoded)
			}
		}
	}
}
