// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// The tests of Tests/OutwrightMIMETests/FuzzTests.swift, and the fuzz targets they seed.

// delimiterLines are the line ranges of the lines that start with "--".
func delimiterLines(b []byte) [][2]int {
	var out [][2]int
	for start := 0; start < len(b); {
		end := len(b)
		if i := bytes.IndexByte(b[start:], '\n'); i >= 0 {
			end = start + i + 1
		}
		if b[start] == '-' && start+1 < len(b) && b[start+1] == '-' {
			out = append(out, [2]int{start, end})
		}
		start = end
	}
	return out
}

// mutate is a seed changed one of five ways: noise, flipped bytes, cut short, a delimiter line
// gone, or one gone with some bytes around it.
func mutate(seed []byte, kind int, rng *rand.Rand) []byte {
	b := slices.Clone(seed)
	switch kind {
	case 0:
		out := make([]byte, rng.IntN(600))
		for i := range out {
			out[i] = byte(rng.IntN(256))
		}
		return out
	case 1:
		for range 1 + rng.IntN(11) {
			if len(b) > 0 {
				b[rng.IntN(len(b))] = byte(rng.IntN(256))
			}
		}
		return b
	case 2:
		if len(b) == 0 {
			return b
		}
		return b[:rng.IntN(len(b))]
	}
	lines := delimiterLines(b)
	if len(lines) == 0 {
		return seed
	}
	cut := lines[rng.IntN(len(lines))]
	if kind == 4 {
		cut[0] -= rng.IntN(min(40, cut[0]) + 1)
		cut[1] += rng.IntN(min(40, len(b)-cut[1]) + 1)
	}
	return append(b[:cut[0]], b[cut[1]:]...)
}

var previewHeaders = []string{
	"Content-Type: multipart/alternative; boundary=\"b1\"\r\n\r\n",
	"Content-Type: multipart/mixed; boundary=\"outer\"\r\n\r\n",
	"Content-Type: text/html\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n",
	"Content-Transfer-Encoding: base64\r\n\r\n",
	"",
}

func TestParserNeverPanicsOnMutatedInput(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 0))
	seeds := [][]byte{fixtureAlternative, fixtureMixed}
	for range 2000 {
		in := mutate(seeds[rng.IntN(len(seeds))], rng.IntN(5), rng)
		_, _ = Parse(in, DefaultLimits())
		_, _ = ParseHeaders(in, DefaultLimits())
		if p := PreviewFromPartial(in, []byte(previewHeaders[rng.IntN(len(previewHeaders))]), 200); utf8.RuneCountInString(p) > 200 {
			t.Fatalf("a preview of %d characters", utf8.RuneCountInString(p))
		}
	}
}

func TestHugeBufferIsRefused(t *testing.T) {
	big := make([]byte, 70<<20)
	if _, err := Parse(big, DefaultLimits()); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got %v", err)
	}
	if p := PreviewFromPartial(big[:1<<20], nil, 200); utf8.RuneCountInString(p) > 200 {
		t.Fatal("preview too long")
	}
}

func TestDeepNestingIsBounded(t *testing.T) {
	var open, close strings.Builder
	for level := range 500 {
		fmt.Fprintf(&open, "Content-Type: multipart/mixed; boundary=\"b%d\"\r\n\r\n--b%d\r\n", level, level)
	}
	for level := 499; level >= 0; level-- {
		fmt.Fprintf(&close, "\r\n--b%d--\r\n", level)
	}
	raw := "From: a@example.org\r\n" + open.String() + "leaf\r\n" + close.String()
	if _, err := Parse([]byte(raw), DefaultLimits()); !errors.Is(err, ErrTooDeep) {
		t.Fatalf("got %v", err)
	}
}

func TestInvitationMutationsNeverPanicAndStayWithinTheCap(t *testing.T) {
	rng := rand.New(rand.NewPCG(6047, 0))
	seeds := [][]byte{fixtureOutlookInvitation, fixtureICSAttachment("REQUEST"), fixtureICSAttachment("CANCEL"), fixtureICSAttachment("REPLY")}
	for range 3000 {
		in := mutate(seeds[rng.IntN(len(seeds))], 1+rng.IntN(4), rng)
		if m, err := Parse(in, DefaultLimits()); err == nil {
			if m.Calendar != nil && len(m.Calendar.Data) > DefaultLimits().CalendarPartBytes {
				t.Fatal("a calendar past the cap")
			}
			if m.Invitation != (m.Calendar != nil && m.Calendar.IsInvitation()) {
				t.Fatal("Invitation disagrees with the calendar")
			}
		}
		_, _ = ParseHeaders(in, DefaultLimits())
	}
}

func TestACalendarPartAtTheCapIsReadAndOneByteMoreIsNot(t *testing.T) {
	small := DefaultLimits()
	small.CalendarPartBytes = 16
	raw := func(body string) []byte {
		return crlf("From: a@example.org\nContent-Type: text/calendar; method=REQUEST\n\n" + body)
	}
	if m, _ := Parse(raw(strings.Repeat("a", 16)), small); m.Calendar == nil {
		t.Error("at the cap: none")
	}
	if m, _ := Parse(raw(strings.Repeat("a", 17)), small); m.Calendar != nil {
		t.Error("past the cap: read")
	}
}

func TestTenThousandMultipartsAroundACalendarAreBounded(t *testing.T) {
	leaf := "Content-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"
	var b strings.Builder
	b.WriteString("From: a@example.org\r\n")
	for level := 9999; level >= 0; level-- {
		fmt.Fprintf(&b, "Content-Type: multipart/mixed; boundary=\"n%d\"\r\n\r\n--n%d\r\n", level, level)
	}
	b.WriteString(leaf)
	for level := range 10000 {
		fmt.Fprintf(&b, "\r\n--n%d--\r\n", level)
	}
	if _, err := Parse([]byte(b.String()), DefaultLimits()); !errors.Is(err, ErrTooDeep) {
		t.Errorf("nested: %v", err)
	}
	siblings := "From: a@example.org\r\nContent-Type: multipart/mixed; boundary=\"s\"\r\n\r\n" + strings.Repeat("--s\r\n"+leaf, 10000) + "--s--\r\n"
	if _, err := Parse([]byte(siblings), DefaultLimits()); !errors.Is(err, ErrTooManyParts) {
		t.Errorf("side by side: %v", err)
	}
}

func TestUnclosedBoundaryKeepsWhatWasRead(t *testing.T) {
	m := parse(t, []byte("From: a@example.org\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nkept\r\n--b\r\nContent-Disposition: attachment; filename=x\r\n\r\nalso"))
	if m.TextBody != "kept" || len(m.Attachments) != 1 || string(m.Attachments[0].Data) != "also" {
		t.Fatalf("got %q %+v", m.TextBody, m.Attachments)
	}
}

// An empty filename is none: the type's name stands, as a list from the structure has it.
func TestAnEmptyFilenameLeavesTheTypesName(t *testing.T) {
	if got := FileName(map[string]string{"filename": " "}, map[string]string{"name": "report.pdf"}); got != "report.pdf" {
		t.Errorf("name %q", got)
	}
	if got := FileName(map[string]string{"filename": "a.pdf"}, map[string]string{"name": "report.pdf"}); got != "a.pdf" {
		t.Errorf("name %q", got)
	}
}

// File name parameters: RFC 2231 continuations and charsets, an encoded word, a continuation past
// its cap with a NUL and a path (FuzzParameters fuzzes from them).
var trickyParameters = [][4]string{
	{"filename*0*", "utf-8''%C3%A5", "filename*1", "rsbok.pdf"},
	{"name", "=?UTF-8?Q?=C3=85r.pdf?=", "filename*", "iso-8859-1''l%E5n"},
	{"FILENAME*63*", "x'y'%", "filename*0", "\x00/../a\\b"},
}

func TestTrickyParametersGiveASafeFileName(t *testing.T) {
	for _, p := range trickyParameters {
		checkFileName(t, p[0], p[1], p[2], p[3])
	}
}

func checkFileName(t *testing.T, k1, v1, k2, v2 string) {
	params := Parameters([][2]string{{k1, v1}, {k2, v2}})
	name := FileName(params, params)
	if !utf8.ValidString(name) || strings.ContainsAny(name, "/\\\x00\r\n\x7f") {
		t.Fatalf("name %q from %q", name, params)
	}
}

// parseSeeds are FuzzParse's seeds, run as unit cases by TestParseSeeds.
func parseSeeds(_ testing.TB, add func(b []byte)) {
	for _, s := range [][]byte{fixtureAlternative, fixtureMixed, fixtureOutlookInvitation, fixtureICSAttachment("REQUEST"), fixtureSigned} {
		add(s)
	}
}

func TestParseSeeds(t *testing.T) {
	parseSeeds(t, func(b []byte) { checkParse(t, b) })
}

func checkParse(t *testing.T, b []byte) {
	if m, err := Parse(b, DefaultLimits()); err == nil && len(m.Attachments) > DefaultLimits().Parts {
		t.Fatal("more attachments than parts")
	}
	_, _ = ParseHeaders(b, DefaultLimits())
	_, _ = ParseEntity(b, DefaultLimits())
}

// previewFromPartialSeeds are FuzzPreviewFromPartial's seeds, run as unit cases by
// TestPreviewFromPartialSeeds.
func previewFromPartialSeeds(_ testing.TB, add func(b []byte, h int)) {
	add([]byte("<p>a&amp;b</p>"), 2)
	add(fixtureMixed, 1)
}

func TestPreviewFromPartialSeeds(t *testing.T) {
	previewFromPartialSeeds(t, func(b []byte, h int) { checkPreviewFromPartial(t, b, h) })
}

func checkPreviewFromPartial(t *testing.T, b []byte, h int) {
	head := previewHeaders[(h%len(previewHeaders)+len(previewHeaders))%len(previewHeaders)]
	if p := PreviewFromPartial(b, []byte(head), 200); utf8.RuneCountInString(p) > 200 {
		t.Fatal("too long")
	}
}

// previewFromPartSeeds are FuzzPreviewFromPart's seeds, run as unit cases by
// TestPreviewFromPartSeeds.
func previewFromPartSeeds(_ testing.TB, add func(b []byte, html bool, charset string, encoding string)) {
	add([]byte("<p>R=E4k</p>=\r\n"), true, "iso-8859-1", "quoted-printable")
}

func TestPreviewFromPartSeeds(t *testing.T) {
	previewFromPartSeeds(t, func(b []byte, html bool, charset string, encoding string) {
		checkPreviewFromPart(t, b, html, charset, encoding)
	})
}

func checkPreviewFromPart(t *testing.T, b []byte, html bool, charset string, encoding string) {
	if p := PreviewFromPart(b, html, charset, encoding, 200); utf8.RuneCountInString(p) > 200 {
		t.Fatal("too long")
	}
}
