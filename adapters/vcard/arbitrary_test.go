// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"bytes"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// The tests of Tests/OutwrightDAVTests/VCardFuzzTests.swift, and the fuzz target FuzzRead, which
// they seed.

// checkCards holds what read cards always are, and that writing them reads back the same.
func checkCards(t *testing.T, data []byte) {
	cards, err := Read(data)
	if err != nil {
		return
	}
	if len(cards) > MaxCards {
		t.Errorf("%d cards", len(cards))
	}
	for _, card := range cards {
		if len(card.Properties) > MaxProperties || len(card.Fields().Photo) > MaxPhotoBytes {
			t.Errorf("past the caps: %d properties", len(card.Properties))
		}
		written := Write(card)
		again, err := Read(written)
		if err != nil || len(again) != 1 {
			t.Errorf("%q wrote %q, which reads as %d cards: %v", data, written, len(again), err)
			continue
		}
		if !bytes.Equal(Write(again[0]), written) {
			t.Errorf("%q wrote differently the second time", data)
		}
	}
}

func vcardFixtures() [][]byte {
	return [][]byte{
		vcf("4.0", "FN:Bo", "N:Lind;Bo;;;", "EMAIL;TYPE=work:bo@example.org", "TEL;TYPE=cell:+4670", "ADR:;;S;L;R;P;C", "NOTE:a\\nb", "PHOTO:data:image/png;base64,AAAA"),
		vcf("3.0", "NOTE;ENCODING=QUOTED-PRINTABLE;CHARSET=ISO-8859-1:=E5=E4=", "PHOTO;ENCODING=b:AAAA", "X;A=\"b^n:c"),
	}
}

func TestTheReaderNeverFailsOverArbitraryBytes(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 0))
	// Random bytes stop at the first line, so a few thousand cover what they can reach.
	for range 2_000 {
		b := make([]byte, rng.IntN(8193))
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		checkCards(t, b)
	}
	for _, fixture := range vcardFixtures() {
		for cut := 0; cut < len(fixture); cut += 3 {
			checkCards(t, fixture[:cut])
		}
		for range 2_000 {
			b := bytes.Clone(fixture)
			for range 1 + rng.IntN(6) {
				b[rng.IntN(len(b))] = byte(rng.IntN(256))
			}
			checkCards(t, b)
		}
	}
	checkCards(t, vcf("4.0", slices.Repeat([]string{"EMAIL:a@example.org"}, 3_000)...))
	checkCards(t, vcf("4.0", strings.Repeat("A", 300_000)))
	checkCards(t, bytes.Repeat([]byte{'='}, 100_000))
	// What FuzzRead once found (testdata/fuzz/FuzzRead): an empty charset, a NUL in an encoding.
	checkCards(t, []byte("BEGIN:VCARD\n0; CHARSET=:\nEND:VCARD"))
	checkCards(t, []byte("BEGIN:VCARD\n0;ENCODING=QUOTED-PRINTABLE\x00:\nEND:VCARD"))
	// Apple's grouped label and a base64 photo in vCard 3.0.
	checkCards(t, vcf("3.0", "item1.TEL;CELL;PREF:+4670", "item1.X-ABLabel:Mobil", "PHOTO;ENCODING=b;TYPE=PNG:iVBORw0KGgo="))
}

func TestWriteThenReadIsStable(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 0))
	alphabet := []rune("abcXYZ åäö漢,;:\\\n\"^ 1\r\t")
	text := func() string {
		var b strings.Builder
		for range rng.IntN(13) {
			b.WriteRune(alphabet[rng.IntN(len(alphabet))])
		}
		return b.String()
	}
	clean := func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n") }
	label := func() string { return []string{"", "work", "home", "cell"}[rng.IntN(4)] }
	for range 500 {
		f := Fields{GivenName: text(), FamilyName: text(), FormattedName: text(), Organization: text(), Title: text(), Note: text()}
		if rng.IntN(2) == 0 {
			f.Photo = make([]byte, 1+rng.IntN(300))
			for i := range f.Photo {
				f.Photo[i] = byte(rng.IntN(256))
			}
		}
		for range rng.IntN(4) {
			f.Emails = append(f.Emails, LabeledValue{Label: label(), Value: text()})
		}
		for range rng.IntN(4) {
			f.Phones = append(f.Phones, LabeledValue{Label: label(), Value: text()})
		}
		for range rng.IntN(3) {
			f.Addresses = append(f.Addresses, Address{Label: label(), Street: text(), Locality: text(), Region: text(), PostalCode: text(), Country: text()})
		}
		version := "4.0"
		if rng.IntN(2) == 0 {
			version = "3.0"
		}
		base := firstCard(t, vcf(version, "UID:x"))
		first := firstCard(t, Write(base.Applying(f)))
		back := first.Fields()
		if back.GivenName != clean(f.GivenName) || back.FamilyName != clean(f.FamilyName) || back.FormattedName != clean(f.FormattedName) ||
			back.Organization != clean(f.Organization) || back.Note != clean(f.Note) || back.Title != clean(f.Title) || !bytes.Equal(back.Photo, f.Photo) {
			t.Errorf("fields %+v from %+v", back, f)
		}
		var wantEmails, gotEmails, wantLabels, gotLabels, wantStreets, gotStreets []string
		for _, e := range f.Emails {
			wantEmails = append(wantEmails, clean(e.Value))
		}
		for _, e := range back.Emails {
			gotEmails = append(gotEmails, e.Value)
		}
		for _, p := range f.Phones {
			wantLabels = append(wantLabels, p.Label)
		}
		for _, p := range back.Phones {
			gotLabels = append(gotLabels, p.Label)
		}
		for _, a := range f.Addresses {
			wantStreets = append(wantStreets, clean(a.Street))
		}
		for _, a := range back.Addresses {
			gotStreets = append(gotStreets, a.Street)
		}
		if !slices.Equal(gotEmails, wantEmails) || !slices.Equal(gotLabels, wantLabels) || !slices.Equal(gotStreets, wantStreets) {
			t.Errorf("lists %v %v %v", gotEmails, gotLabels, gotStreets)
		}
		if again := firstCard(t, Write(first)); !again.Equal(first) {
			t.Error("writing again changed it")
		}
	}
}
