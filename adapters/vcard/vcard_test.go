// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/ical"
)

// The tests of Tests/OutwrightDAVTests/VCardTests.swift, and of the photo check in
// Tests/OutwrightSyncTests/PhotoCheckTests.swift.

func vcf(version string, lines ...string) []byte {
	all := append(append([]string{"BEGIN:VCARD", "VERSION:" + version}, lines...), "END:VCARD", "")
	return []byte(strings.Join(all, "\r\n"))
}

func firstCard(t *testing.T, data []byte) Card {
	t.Helper()
	cards, err := Read(data)
	if err != nil || len(cards) != 1 {
		t.Fatalf("%d cards, %v", len(cards), err)
	}
	return cards[0]
}

func equalProps(a, b []Property) bool { return slices.EqualFunc(a, b, Property.Equal) }

func TestReadsAVersion4Card(t *testing.T) {
	card := firstCard(t, vcf("4.0",
		"UID:u-1", "FN:Bo Lind", "N:Lind;Bo;;;", "ORG:Example AB",
		"EMAIL;TYPE=work:bo@example.org", "EMAIL:b@example.org",
		"TEL;TYPE=cell:+46701234567",
		"ADR;TYPE=home:;;Storgatan 1;Lund;Skåne;22222;Sverige",
		"NOTE:a\\, b\\nc"))
	f := card.Fields()
	if card.Version != "4.0" || card.UID() != "u-1" || f.FamilyName != "Lind" || f.GivenName != "Bo" ||
		f.FormattedName != "Bo Lind" || f.Organization != "Example AB" || f.Note != "a, b\nc" {
		t.Errorf("got %+v", f)
	}
	if !slices.EqualFunc(f.Emails, []LabeledValue{{Label: "work", Value: "bo@example.org"}, {Value: "b@example.org"}}, LabeledValue.Equal) {
		t.Errorf("emails %+v", f.Emails)
	}
	if !slices.EqualFunc(f.Phones, []LabeledValue{{Label: "cell", Value: "+46701234567"}}, LabeledValue.Equal) {
		t.Errorf("phones %+v", f.Phones)
	}
	want := Address{Label: "home", Street: "Storgatan 1", Locality: "Lund", Region: "Skåne", PostalCode: "22222", Country: "Sverige"}
	if len(f.Addresses) != 1 || !f.Addresses[0].Equal(want) {
		t.Errorf("addresses %+v", f.Addresses)
	}
}

func TestReadsVersion3QuotedPrintableAndCharset(t *testing.T) {
	card := firstCard(t, []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nNOTE;ENCODING=QUOTED-PRINTABLE;CHARSET=ISO-8859-1:=E5=E4\r\nEND:VCARD\r\n"))
	if card.Version != "3.0" || card.Fields().Note != "åä" {
		t.Errorf("got %q %q", card.Version, card.Fields().Note)
	}
}

func TestUnfoldsContinuationLines(t *testing.T) {
	card := firstCard(t, []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Anna\r\n  Berg\nNOTE:one\n\ttwo\r\nEND:VCARD\r\n"))
	if f := card.Fields(); f.FormattedName != "Anna Berg" || f.Note != "onetwo" {
		t.Errorf("got %+v", f)
	}
}

func TestAnInlinePhotoIsRead(t *testing.T) {
	photo := make([]byte, 200)
	for i := range photo {
		photo[i] = byte(i % 251)
	}
	b64 := base64.StdEncoding.EncodeToString(photo)
	if got := firstCard(t, vcf("4.0", "PHOTO:data:image/jpeg;base64,"+b64)).Fields().Photo; !bytes.Equal(got, photo) {
		t.Error("4.0 photo")
	}
	if got := firstCard(t, vcf("3.0", "PHOTO;ENCODING=b;TYPE=JPEG:"+b64)).Fields().Photo; !bytes.Equal(got, photo) {
		t.Error("3.0 photo")
	}
}

func TestAPhotoAtAnAddressIsNeverRead(t *testing.T) {
	f := firstCard(t, vcf("4.0", "FN:A", "PHOTO:https://tracker.example.org/p.jpg")).Fields()
	if f.Photo != nil || f.FormattedName != "A" {
		t.Errorf("got %+v", f)
	}
}

func TestAnOversizedPhotoIsDropped(t *testing.T) {
	b64 := base64.StdEncoding.EncodeToString(make([]byte, 600*1024))
	f := firstCard(t, vcf("3.0", "FN:A", "PHOTO;ENCODING=b:"+b64, "NOTE:kept")).Fields()
	if f.Photo != nil || f.FormattedName != "A" || f.Note != "kept" {
		t.Errorf("got %+v", f.Note)
	}
}

func TestATitleIsReadAndWritten(t *testing.T) {
	card := firstCard(t, vcf("4.0", "FN:Bo", "TITLE:Chef\\, kök"))
	f := card.Fields()
	if f.Title != "Chef, kök" {
		t.Errorf("title %q", f.Title)
	}
	f.Title = "Kock"
	if got := firstCard(t, Write(card.Applying(f))).Fields().Title; got != "Kock" {
		t.Errorf("written %q", got)
	}
	f.Title = ""
	if slices.ContainsFunc(card.Applying(f).Properties, func(p Property) bool { return p.Name == "TITLE" }) {
		t.Error("an empty title is kept")
	}
}

func TestAPhotoIsWrittenInTheCardsVersion(t *testing.T) {
	photo := []byte{0xFF, 0xD8, 0xFF, 0xE0}
	for i := range 300 {
		photo = append(photo, byte(i%251))
	}
	for _, version := range []string{"4.0", "3.0"} {
		card := firstCard(t, vcf(version, "FN:Bo"))
		f := card.Fields()
		f.Photo = photo
		written := firstCard(t, Write(card.Applying(f)))
		if !bytes.Equal(written.Fields().Photo, photo) {
			t.Errorf("%s: photo", version)
		}
		i := slices.IndexFunc(written.Properties, func(p Property) bool { return p.Name == "PHOTO" })
		if i < 0 {
			t.Fatalf("%s: no PHOTO", version)
		}
		p := written.Properties[i]
		if version == "4.0" && !strings.HasPrefix(p.Value, "data:image/jpeg;base64,") {
			t.Errorf("4.0 value %.40q", p.Value)
		}
		if version == "3.0" && !slices.ContainsFunc(p.Params, func(q ical.Parameter) bool { return q.Name == "ENCODING" && slices.Equal(q.Values, []string{"b"}) }) {
			t.Errorf("3.0 params %+v", p.Params)
		}
		f.Photo = nil
		if slices.ContainsFunc(written.Applying(f).Properties, func(p Property) bool { return p.Name == "PHOTO" }) {
			t.Errorf("%s: a removed photo stays", version)
		}
	}
}

func TestAPhotoAtAnAddressIsLeftAlone(t *testing.T) {
	card := firstCard(t, vcf("4.0", "FN:Bo", "PHOTO:https://example.org/p.jpg"))
	f := card.Fields()
	f.Note = "changed"
	if !slices.ContainsFunc(card.Applying(f).Properties, func(p Property) bool { return p.Name == "PHOTO" && p.Value == "https://example.org/p.jpg" }) {
		t.Error("the photo at an address went")
	}
}

func TestAnEditKeepsUnknownProperties(t *testing.T) {
	card := firstCard(t, vcf("4.0",
		"FN:Bo Lind", "X-SOCIAL;TYPE=x:@bo", "item1.EMAIL;TYPE=work:bo@example.org",
		"item1.X-ABLabel:Jobb", "BDAY:19800101", "CATEGORIES:a,b", "N:Lind;Bo;;;"))
	f := card.Fields()
	f.Phones = append(f.Phones, LabeledValue{Label: "cell", Value: "+4670"})
	reread := firstCard(t, Write(card.Applying(f)))
	others := slices.DeleteFunc(slices.Clone(reread.Properties), func(p Property) bool { return p.Name == "TEL" })
	if !equalProps(others, card.Properties) {
		t.Errorf("properties %+v", others)
	}
	if !slices.EqualFunc(reread.Fields().Phones, []LabeledValue{{Label: "cell", Value: "+4670"}}, LabeledValue.Equal) {
		t.Errorf("phones %+v", reread.Fields().Phones)
	}
	if !slices.EqualFunc(reread.Fields().Emails, card.Fields().Emails, LabeledValue.Equal) {
		t.Error("emails changed")
	}
}

func TestAnEditChangesAndRemovesFields(t *testing.T) {
	card := firstCard(t, vcf("4.0", "FN:Bo Lind", "N:Lind;Bo;Extra;Dr;", "EMAIL:a@example.org", "EMAIL:b@example.org", "NOTE:old"))
	f := card.Fields()
	f.GivenName = "Bosse"
	f.Emails = []LabeledValue{{Label: "home", Value: "b@example.org"}}
	f.Note = ""
	reread := firstCard(t, Write(card.Applying(f)))
	got := reread.Fields()
	if got.GivenName != "Bosse" || got.FamilyName != "Lind" || got.Note != "" ||
		!slices.EqualFunc(got.Emails, []LabeledValue{{Label: "home", Value: "b@example.org"}}, LabeledValue.Equal) {
		t.Errorf("got %+v", got)
	}
	if !slices.ContainsFunc(reread.Properties, func(p Property) bool { return p.Name == "N" && p.Value == "Lind;Bosse;Extra;Dr;" }) {
		t.Error("N")
	}
	if slices.ContainsFunc(reread.Properties, func(p Property) bool { return p.Name == "NOTE" }) {
		t.Error("NOTE stays")
	}
}

func TestWritingFoldsAt75OctetsAndUsesCRLF(t *testing.T) {
	long := strings.Repeat("åäö漢字x", 60)
	card := firstCard(t, vcf("4.0", "FN:Z", "NOTE:"+long))
	data := Write(card)
	text := string(data)
	if !strings.HasSuffix(text, "\r\n") {
		t.Error("no CRLF at the end")
	}
	lines := strings.Split(text, "\r\n")
	lines = lines[:len(lines)-1]
	if len(lines) <= 3 {
		t.Errorf("%d lines", len(lines))
	}
	for _, l := range lines {
		if len(l) > 75 {
			t.Errorf("line of %d", len(l))
		}
	}
	if strings.Contains(strings.ReplaceAll(text, "\r\n", ""), "\n") {
		t.Error("a bare LF")
	}
	if got := firstCard(t, data).Fields().Note; got != long {
		t.Errorf("note %q", got)
	}
}

func TestWritingKeepsVersion3(t *testing.T) {
	if text := string(Write(firstCard(t, vcf("3.0", "FN:A")))); !strings.Contains(text, "VERSION:3.0\r\n") {
		t.Errorf("wrote %q", text)
	}
}

// TestA30CardIsWrittenAs30: a 3.0 card stays 3.0 through an edit, with its photo in 3.0's form.
func TestA30CardIsWrittenAs30(t *testing.T) {
	card := firstCard(t, vcf("3.0", "FN:A", "TEL;TYPE=CELL:+4670"))
	f := card.Fields()
	f.Note = "new"
	f.Photo = []byte{0x89, 'P', 'N', 'G', 1, 2, 3}
	text := string(Write(card.Applying(f)))
	if !strings.Contains(text, "\r\nVERSION:3.0\r\n") || strings.Contains(text, "VERSION:4.0") {
		t.Errorf("wrote %q", text)
	}
	if !strings.Contains(text, "PHOTO;ENCODING=b;TYPE=PNG:") || strings.Contains(text, "data:image") {
		t.Errorf("photo in %q", text)
	}
	if again := firstCard(t, []byte(text)); again.Version != "3.0" {
		t.Errorf("read back as %s", again.Version)
	}
	// A 4.0 card stays 4.0 alike.
	four := firstCard(t, vcf("4.0", "FN:A"))
	if text := string(Write(four.Applying(f))); !strings.Contains(text, "\r\nVERSION:4.0\r\n") || !strings.Contains(text, "PHOTO:data:image/png;base64,") {
		t.Errorf("4.0 wrote %q", text)
	}
}

func TestAGroupCardIsRecognised(t *testing.T) {
	if !firstCard(t, vcf("4.0", "FN:G", "KIND:group")).IsGroup() || !firstCard(t, vcf("3.0", "FN:G", "X-ADDRESSBOOKSERVER-KIND:group")).IsGroup() {
		t.Error("a group is not one")
	}
	if firstCard(t, vcf("4.0", "FN:G")).IsGroup() {
		t.Error("a card is a group")
	}
}

func TestParameterQuotingAndCaretEscapesRoundTrip(t *testing.T) {
	card := firstCard(t, vcf("4.0", "ADR;LABEL=\"Line 1^nLine 2: ^'x^'\";TYPE=home:;;S;L;;;"))
	i := slices.IndexFunc(card.Properties[0].Params, func(p ical.Parameter) bool { return p.Name == "LABEL" })
	if i < 0 || !slices.Equal(card.Properties[0].Params[i].Values, []string{"Line 1\nLine 2: \"x\""}) {
		t.Errorf("params %+v", card.Properties[0].Params)
	}
	if reread := firstCard(t, Write(card)); !reread.Equal(card) {
		t.Error("the round trip changed it")
	}
}

func TestTooManyCardsAndOversizedInputAreRefused(t *testing.T) {
	one := string(vcf("4.0", "FN:A"))
	if _, err := Read([]byte(strings.Repeat(one, 17))); !errors.Is(err, ErrTooLarge) {
		t.Errorf("17 cards: %v", err)
	}
	if cards, err := Read([]byte(strings.Repeat(one, 16))); err != nil || len(cards) != 16 {
		t.Errorf("16 cards: %d %v", len(cards), err)
	}
	if _, err := Read(make([]byte, MaxBytes+1)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("oversized: %v", err)
	}
	if _, err := Read([]byte("hello")); !errors.Is(err, ErrMalformed) {
		t.Errorf("hello: %v", err)
	}
}

func TestRewritingDecodedQuotedPrintableAndLatin1KeepsText(t *testing.T) {
	raw := append([]byte("BEGIN:VCARD\r\nVERSION:3.0\r\nNOTE;ENCODING=QUOTED-PRINTABLE;CHARSET=ISO-8859-1:=E5=E4 =3DE5\r\nFN;CHARSET=ISO-8859-1:"), 0xE5, 0xE4)
	raw = append(raw, []byte("\r\nEND:VCARD\r\n")...)
	card := firstCard(t, raw)
	if f := card.Fields(); f.Note != "åä =E5" || f.FormattedName != "åä" {
		t.Errorf("got %+v", f)
	}
	again := firstCard(t, Write(card))
	if !equalProps(again.Properties, card.Properties) {
		t.Errorf("properties %+v", again.Properties)
	}
	if f := again.Fields(); f.Note != "åä =E5" || f.FormattedName != "åä" {
		t.Errorf("again %+v", f)
	}
}

func TestAnUnchangedLabelKeepsItsTypeParameter(t *testing.T) {
	card := firstCard(t, vcf("4.0", "TEL;TYPE=cell,voice:+4670"))
	f := card.Fields()
	f.Phones[0].Value = "+4671"
	edited := card.Applying(f)
	if p := edited.Properties[0].Params; len(p) != 1 || p[0].Name != "TYPE" || !slices.Equal(p[0].Values, []string{"cell", "voice"}) {
		t.Errorf("params %+v", p)
	}
	if !slices.EqualFunc(edited.Fields().Phones, []LabeledValue{{Label: "cell", Value: "+4671"}}, LabeledValue.Equal) {
		t.Errorf("phones %+v", edited.Fields().Phones)
	}
}

var appleCard = []string{
	"FN:Bo Lind",
	"item1.EMAIL;TYPE=work;PREF=1:a@example.org", "item1.X-ABLabel:Jobb",
	"item2.EMAIL;TYPE=home:b@example.org", "item2.X-ABLabel:Privat",
	"TEL;TYPE=cell;PREF=1:+461", "TEL;TYPE=home,voice:+462",
	"item3.ADR;TYPE=work:;;Storgatan 1;Lund;;22222;", "item3.X-ABLabel:Kontor",
	"item4.ADR:;;Lillgatan 2;Malmö;;21111;", "item4.X-ABLabel:Stuga",
}

func TestRemovingTheFirstEntryLeavesTheNextExactlyAsItWas(t *testing.T) {
	card := firstCard(t, vcf("4.0", appleCard...))
	f := card.Fields()
	f.Emails, f.Phones, f.Addresses = f.Emails[1:], f.Phones[1:], f.Addresses[1:]
	reread := firstCard(t, Write(card.Applying(f)))
	kept := firstCard(t, vcf("4.0", "FN:Bo Lind",
		"item2.EMAIL;TYPE=home:b@example.org", "item2.X-ABLabel:Privat",
		"TEL;TYPE=home,voice:+462",
		"item4.ADR:;;Lillgatan 2;Malmö;;21111;", "item4.X-ABLabel:Stuga"))
	if !equalProps(reread.Properties, kept.Properties) {
		t.Errorf("got %+v", reread.Properties)
	}
}

func TestRemovingAnEntryAndRelabellingAnotherTouchesOnlyThose(t *testing.T) {
	card := firstCard(t, vcf("4.0", "EMAIL;TYPE=work;PREF=1:a@example.org", "item2.EMAIL;TYPE=home:b@example.org", "item2.X-ABLabel:Privat"))
	f := card.Fields()
	f.Emails = []LabeledValue{{Label: "other", Value: "b@example.org"}}
	edited := card.Applying(f)
	var groups []string
	for _, p := range edited.Properties {
		groups = append(groups, p.Group)
	}
	if !slices.Equal(groups, []string{"item2", "item2"}) {
		t.Errorf("groups %v", groups)
	}
	if !slices.EqualFunc(edited.Fields().Emails, []LabeledValue{{Label: "other", Value: "b@example.org"}}, LabeledValue.Equal) {
		t.Errorf("emails %+v", edited.Fields().Emails)
	}
}

func TestRemovingOneEntryAndEditingAnotherKeepsEachItsOwnProperty(t *testing.T) {
	card := firstCard(t, vcf("4.0", appleCard...))
	f := card.Fields()
	f.Emails = f.Emails[1:]
	f.Emails[0].Value = "b2@example.org"
	f.Phones = f.Phones[1:]
	f.Phones[0].Value = "+4629"
	f.Addresses = f.Addresses[1:]
	f.Addresses[0].Street = "Lillgatan 3"
	reread := firstCard(t, Write(card.Applying(f)))
	kept := firstCard(t, vcf("4.0", "FN:Bo Lind",
		"item2.EMAIL;TYPE=home:b2@example.org", "item2.X-ABLabel:Privat",
		"TEL;TYPE=home,voice:+4629",
		"item4.ADR:;;Lillgatan 3;Malmö;;21111;", "item4.X-ABLabel:Stuga"))
	if !equalProps(reread.Properties, kept.Properties) {
		t.Errorf("got %+v", reread.Properties)
	}
}

func TestAChangedLabelReplacesOnlyTheLabelType(t *testing.T) {
	card := firstCard(t, vcf("4.0", "TEL;TYPE=cell,voice;PREF=1:+4670"))
	f := card.Fields()
	f.Phones[0].Label = "work"
	want := []ical.Parameter{{Name: "TYPE", Values: []string{"work", "voice"}}, {Name: "PREF", Values: []string{"1"}}}
	if got := card.Applying(f).Properties[0].Params; !equalParams(got, want) {
		t.Errorf("relabelled %+v", got)
	}
	f.Phones[0].Label = ""
	want = []ical.Parameter{{Name: "TYPE", Values: []string{"voice"}}, {Name: "PREF", Values: []string{"1"}}}
	if got := card.Applying(f).Properties[0].Params; !equalParams(got, want) {
		t.Errorf("cleared %+v", got)
	}
}

// pngHeader is the start of a PNG claiming width × height pixels: the signature and the IHDR
// chunk, all a header reader looks at.
func pngHeader(width, height uint32) []byte {
	ihdr := binary.BigEndian.AppendUint32([]byte("IHDR"), width)
	ihdr = binary.BigEndian.AppendUint32(ihdr, height)
	ihdr = append(ihdr, 8, 0, 0, 0, 0)
	out := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1A, '\n'}
	out = binary.BigEndian.AppendUint32(out, 13)
	out = append(out, ihdr...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(ihdr))
}

// TestAPhotoBombIsRefused: a small PNG claiming 50,000 × 50,000 pixels is refused from its
// header, before anything is decoded.
func TestAPhotoBombIsRefused(t *testing.T) {
	bomb := pngHeader(50_000, 50_000)
	if len(bomb) > 64 {
		t.Fatalf("%d bytes", len(bomb))
	}
	if SafePhoto(bomb) {
		t.Error("the bomb was taken")
	}
}

func TestAPhotoWithASidePastTheCapIsRefused(t *testing.T) {
	if SafePhoto(pngHeader(MaxPhotoSide+1, 1)) || SafePhoto(pngHeader(1, MaxPhotoSide+1)) {
		t.Error("a side past the cap was taken")
	}
}

func TestAnOrdinaryPhotoIsKept(t *testing.T) {
	if !SafePhoto(pngHeader(MaxPhotoSide, 2)) {
		t.Error("an ordinary photo was refused")
	}
}

func TestUnreadableBytesAreNoPhoto(t *testing.T) {
	if SafePhoto(bytes.Repeat([]byte{7}, 64)) || SafePhoto(nil) || SafePhoto(pngHeader(0, 5)) {
		t.Error("unreadable bytes were taken")
	}
}
