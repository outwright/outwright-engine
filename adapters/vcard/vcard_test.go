// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"bytes"
	"encoding/base64"
	"errors"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/ical"
)

// appleCard is a card as Apple writes it: grouped entries with their own labels.
var appleCard = []string{
	"FN:Bo Lind",
	"item1.EMAIL;TYPE=work;PREF=1:a@example.org", "item1.X-ABLabel:Jobb",
	"item2.EMAIL;TYPE=home:b@example.org", "item2.X-ABLabel:Privat",
	"TEL;TYPE=cell;PREF=1:+461", "TEL;TYPE=home,voice:+462",
	"item3.ADR;TYPE=work:;;Storgatan 1;Lund;;22222;", "item3.X-ABLabel:Kontor",
	"item4.ADR:;;Lillgatan 2;Malmö;;21111;", "item4.X-ABLabel:Stuga",
}

func hasProperty(card Card, name string) bool {
	return slices.ContainsFunc(card.Properties, func(p Property) bool { return p.Name == name })
}

func labeled(label, value string) LabeledValue { return LabeledValue{Label: label, Value: value} }

// The vCard reader and writer on a few sample cards, one step per behaviour.
func TestVCardReadWrite(t *testing.T) {
	step := func(name string, body func(t *testing.T)) {
		if !t.Run(name, body) {
			t.FailNow()
		}
	}

	step("a version 4 card is read into its fields", func(t *testing.T) {
		card := firstCard(t, vcf("4.0",
			"UID:u-1", "FN:Bo Lind", "N:Lind;Bo;;;", "ORG:Example AB", "TITLE:Chef\\, kök",
			"EMAIL;TYPE=work:bo@example.org", "EMAIL:b@example.org",
			"TEL;TYPE=cell:+46701234567",
			"ADR;TYPE=home:;;Storgatan 1;Lund;Skåne;22222;Sverige",
			"NOTE:a\\, b\\nc"))
		f := card.Fields()
		if card.Version != "4.0" || card.UID() != "u-1" || f.FamilyName != "Lind" || f.GivenName != "Bo" ||
			f.FormattedName != "Bo Lind" || f.Organization != "Example AB" || f.Note != "a, b\nc" || f.Title != "Chef, kök" {
			t.Errorf("got %+v", f)
		}
		if !slices.EqualFunc(f.Emails, []LabeledValue{labeled("work", "bo@example.org"), labeled("", "b@example.org")}, LabeledValue.Equal) {
			t.Errorf("emails %+v", f.Emails)
		}
		if !slices.EqualFunc(f.Phones, []LabeledValue{labeled("cell", "+46701234567")}, LabeledValue.Equal) {
			t.Errorf("phones %+v", f.Phones)
		}
		want := Address{Label: "home", Street: "Storgatan 1", Locality: "Lund", Region: "Skåne", PostalCode: "22222", Country: "Sverige"}
		if len(f.Addresses) != 1 || !f.Addresses[0].Equal(want) {
			t.Errorf("addresses %+v", f.Addresses)
		}
	})

	step("version 3 reads quoted-printable and a charset, and 2.1's soft break joins", func(t *testing.T) {
		card := firstCard(t, []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nNOTE;ENCODING=QUOTED-PRINTABLE;CHARSET=ISO-8859-1:=E5=E4\r\nEND:VCARD\r\n"))
		if card.Version != "3.0" || card.Fields().Note != "åä" {
			t.Errorf("got %q %q", card.Version, card.Fields().Note)
		}
		soft := firstCard(t, []byte("BEGIN:VCARD\r\nVERSION:2.1\r\nNOTE;ENCODING=QUOTED-PRINTABLE;CHARSET=ISO-8859-1:first =E5=\r\nsecond=\nthird\r\nFN:Bo\r\nEND:VCARD\r\n"))
		if f := soft.Fields(); f.Note != "first åsecondthird" || f.FormattedName != "Bo" {
			t.Errorf("got %+v", f)
		}
	})

	step("continuation lines unfold, with CRLF or a bare LF", func(t *testing.T) {
		card := firstCard(t, []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Anna\r\n  Berg\nNOTE:one\n\ttwo\r\nEND:VCARD\r\n"))
		if f := card.Fields(); f.FormattedName != "Anna Berg" || f.Note != "onetwo" {
			t.Errorf("got %+v", f)
		}
	})

	step("a group card is recognised in both spellings", func(t *testing.T) {
		if !firstCard(t, vcf("4.0", "FN:G", "KIND:group")).IsGroup() || !firstCard(t, vcf("3.0", "FN:G", "X-ADDRESSBOOKSERVER-KIND:group")).IsGroup() {
			t.Error("a group is not one")
		}
		if firstCard(t, vcf("4.0", "FN:G")).IsGroup() {
			t.Error("a card is a group")
		}
	})

	step("an edit changes and removes fields and keeps every other property", func(t *testing.T) {
		card := firstCard(t, vcf("4.0", "FN:Bo Lind", "X-SOCIAL;TYPE=x:@bo", "BDAY:19800101", "CATEGORIES:a,b",
			"N:Lind;Bo;Extra;Dr;", "EMAIL:a@example.org", "EMAIL:b@example.org", "NOTE:old", "TITLE:Chef"))
		f := card.Fields()
		f.GivenName = "Bosse"
		f.Emails = []LabeledValue{labeled("home", "b@example.org")}
		f.Phones = []LabeledValue{labeled("cell", "+4670")}
		f.Note = ""
		f.Title = "Kock"
		reread := firstCard(t, Write(card.Applying(f)))
		got := reread.Fields()
		if got.GivenName != "Bosse" || got.FamilyName != "Lind" || got.Note != "" || got.Title != "Kock" ||
			!slices.EqualFunc(got.Emails, f.Emails, LabeledValue.Equal) || !slices.EqualFunc(got.Phones, f.Phones, LabeledValue.Equal) {
			t.Errorf("got %+v", got)
		}
		if !slices.ContainsFunc(reread.Properties, func(p Property) bool { return p.Name == "N" && p.Value == "Lind;Bosse;Extra;Dr;" }) {
			t.Error("the rest of N was not kept")
		}
		if hasProperty(reread, "NOTE") {
			t.Error("an emptied note is kept")
		}
		unknown := func(c Card) []Property {
			return slices.DeleteFunc(slices.Clone(c.Properties), func(p Property) bool {
				return slices.Contains([]string{"FN", "N", "EMAIL", "TEL", "NOTE", "TITLE"}, p.Name)
			})
		}
		if !equalProps(unknown(reread), unknown(card)) {
			t.Errorf("unknown properties %+v", unknown(reread))
		}
	})

	step("an entry removed, edited or relabelled leaves the others as they were", func(t *testing.T) {
		card := firstCard(t, vcf("4.0", appleCard...))
		f := card.Fields()
		f.Emails, f.Phones, f.Addresses = f.Emails[1:], f.Phones[1:], f.Addresses[1:]
		reread := firstCard(t, Write(card.Applying(f)))
		kept := firstCard(t, vcf("4.0", "FN:Bo Lind",
			"item2.EMAIL;TYPE=home:b@example.org", "item2.X-ABLabel:Privat",
			"TEL;TYPE=home,voice:+462",
			"item4.ADR:;;Lillgatan 2;Malmö;;21111;", "item4.X-ABLabel:Stuga"))
		if !equalProps(reread.Properties, kept.Properties) {
			t.Errorf("removed: %+v", reread.Properties)
		}
		f.Emails[0].Value = "b2@example.org"
		f.Phones[0].Value = "+4629"
		f.Addresses[0].Street = "Lillgatan 3"
		edited := firstCard(t, Write(card.Applying(f)))
		kept = firstCard(t, vcf("4.0", "FN:Bo Lind",
			"item2.EMAIL;TYPE=home:b2@example.org", "item2.X-ABLabel:Privat",
			"TEL;TYPE=home,voice:+4629",
			"item4.ADR:;;Lillgatan 3;Malmö;;21111;", "item4.X-ABLabel:Stuga"))
		if !equalProps(edited.Properties, kept.Properties) {
			t.Errorf("edited: %+v", edited.Properties)
		}
		two := firstCard(t, vcf("4.0", "EMAIL;TYPE=work;PREF=1:a@example.org", "item2.EMAIL;TYPE=home:b@example.org", "item2.X-ABLabel:Privat"))
		g := two.Fields()
		g.Emails = []LabeledValue{labeled("other", "b@example.org")}
		after := two.Applying(g)
		var groups []string
		for _, p := range after.Properties {
			groups = append(groups, p.Group)
		}
		if !slices.Equal(groups, []string{"item2", "item2"}) || !slices.EqualFunc(after.Fields().Emails, g.Emails, LabeledValue.Equal) {
			t.Errorf("relabelled: groups %v, emails %+v", groups, after.Fields().Emails)
		}
	})

	step("a label changes only its own TYPE value, and an unchanged label keeps them all", func(t *testing.T) {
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
		same := card.Fields()
		same.Phones[0].Value = "+4671"
		edited := card.Applying(same)
		if p := edited.Properties[0].Params; len(p) != 2 || !slices.Equal(p[0].Values, []string{"cell", "voice"}) {
			t.Errorf("params %+v", p)
		}
		if !slices.EqualFunc(edited.Fields().Phones, []LabeledValue{labeled("cell", "+4671")}, LabeledValue.Equal) {
			t.Errorf("phones %+v", edited.Fields().Phones)
		}
	})

	step("writing folds at 75 octets on character boundaries, ends lines with CRLF and keeps the version", func(t *testing.T) {
		long := strings.Repeat("åäö漢字x", 20)
		card := firstCard(t, vcf("4.0", "FN:Z", "NOTE:"+long))
		data := Write(card)
		text := string(data)
		lines := strings.Split(text, "\r\n")
		if lines[len(lines)-1] != "" || len(lines) <= 5 {
			t.Fatalf("%d lines, ends %q", len(lines), lines[len(lines)-1])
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
		if three := string(Write(firstCard(t, vcf("3.0", "FN:A")))); !strings.Contains(three, "VERSION:3.0\r\n") {
			t.Errorf("a 3.0 card was written as %q", three)
		}
	})

	step("parameter quoting and caret escapes round trip", func(t *testing.T) {
		card := firstCard(t, vcf("4.0", "ADR;LABEL=\"Line 1^nLine 2: ^'x^'\";TYPE=home:;;S;L;;;"))
		i := slices.IndexFunc(card.Properties[0].Params, func(p ical.Parameter) bool { return p.Name == "LABEL" })
		if i < 0 || !slices.Equal(card.Properties[0].Params[i].Values, []string{"Line 1\nLine 2: \"x\""}) {
			t.Errorf("params %+v", card.Properties[0].Params)
		}
		if reread := firstCard(t, Write(card)); !reread.Equal(card) {
			t.Error("the round trip changed it")
		}
	})

	step("rewriting decoded quoted-printable and Latin-1 keeps the text", func(t *testing.T) {
		raw := append([]byte("BEGIN:VCARD\r\nVERSION:3.0\r\nNOTE;ENCODING=QUOTED-PRINTABLE;CHARSET=ISO-8859-1:=E5=E4 =3DE5\r\nFN;CHARSET=ISO-8859-1:"), 0xE5, 0xE4)
		raw = append(raw, []byte("\r\nEND:VCARD\r\n")...)
		card := firstCard(t, raw)
		again := firstCard(t, Write(card))
		for _, c := range []Card{card, again} {
			if f := c.Fields(); f.Note != "åä =E5" || f.FormattedName != "åä" {
				t.Errorf("got %+v", f)
			}
		}
		if !equalProps(again.Properties, card.Properties) {
			t.Errorf("properties %+v", again.Properties)
		}
	})

	step("a photo is read inline, never from an address, and dropped over the cap", func(t *testing.T) {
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
		f := firstCard(t, vcf("4.0", "FN:A", "PHOTO:https://tracker.example.org/p.jpg")).Fields()
		if f.Photo != nil || f.FormattedName != "A" {
			t.Errorf("an address was read: %+v", f)
		}
		limits := DefaultLimits()
		limits.MaxPhotoBytes = 4 << 10
		big := base64.StdEncoding.EncodeToString(make([]byte, 8<<10))
		cards, err := ReadWith(vcf("3.0", "FN:A", "PHOTO;ENCODING=b:"+big, "NOTE:kept"), limits)
		if err != nil || len(cards) != 1 {
			t.Fatalf("%d cards, %v", len(cards), err)
		}
		if g := cards[0].FieldsWithin(limits); g.Photo != nil || g.FormattedName != "A" || g.Note != "kept" {
			t.Errorf("an oversized photo was kept or took its card: %d photo bytes, %q, %q", len(g.Photo), g.FormattedName, g.Note)
		}
		if g := firstCard(t, vcf("3.0", "FN:A", "PHOTO;ENCODING=b:"+big)).Fields(); len(g.Photo) != 8<<10 {
			t.Errorf("under the default cap the photo is kept: %d bytes", len(g.Photo))
		}
	})

	step("a photo is written in the card's version, replaced, removed, and an address is left alone", func(t *testing.T) {
		photo := append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{7}, 60)...)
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
			if hasProperty(written.Applying(f), "PHOTO") {
				t.Errorf("%s: a removed photo stays", version)
			}
		}
		png := []byte{0x89, 'P', 'N', 'G', 1, 2, 3}
		three := firstCard(t, vcf("3.0", "FN:A"))
		f := three.Fields()
		f.Photo = png
		if text := string(Write(three.Applying(f))); !strings.Contains(text, "PHOTO;ENCODING=b;TYPE=PNG:") || strings.Contains(text, "data:image") {
			t.Errorf("3.0 photo in %q", text)
		}
		four := firstCard(t, vcf("4.0", "FN:A"))
		if text := string(Write(four.Applying(f))); !strings.Contains(text, "PHOTO:data:image/png;base64,") {
			t.Errorf("4.0 photo in %q", text)
		}
		linked := firstCard(t, vcf("4.0", "FN:Bo", "PHOTO:https://example.org/p.jpg"))
		g := linked.Fields()
		g.Note = "changed"
		if !slices.ContainsFunc(linked.Applying(g).Properties, func(p Property) bool { return p.Name == "PHOTO" && p.Value == "https://example.org/p.jpg" }) {
			t.Error("the photo at an address went")
		}
	})

	step("too many cards, properties, bytes and malformed input are refused", func(t *testing.T) {
		limits := DefaultLimits()
		limits.MaxCards, limits.MaxBytes, limits.MaxProperties = 3, 2<<10, 4
		one := string(vcf("4.0", "FN:A"))
		if _, err := ReadWith([]byte(strings.Repeat(one, 4)), limits); !errors.Is(err, ErrTooLarge) {
			t.Errorf("4 cards: %v", err)
		}
		if cards, err := ReadWith([]byte(strings.Repeat(one, 3)), limits); err != nil || len(cards) != 3 {
			t.Errorf("3 cards: %d %v", len(cards), err)
		}
		if _, err := ReadWith(vcf("4.0", "FN:A", "NOTE:"+strings.Repeat("x", 3<<10)), limits); !errors.Is(err, ErrTooLarge) {
			t.Errorf("3 KiB: %v", err)
		}
		if _, err := ReadWith(vcf("4.0", slices.Repeat([]string{"EMAIL:a@example.org"}, 5)...), limits); !errors.Is(err, ErrTooLarge) {
			t.Errorf("5 properties: %v", err)
		}
		limits.MaxLineBytes = 200
		if _, err := ReadWith(vcf("4.0", "NOTE:"+strings.Repeat("x", 300)), limits); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a long line: %v", err)
		}
		if _, err := Read([]byte("hello")); !errors.Is(err, ErrMalformed) {
			t.Errorf("hello: %v", err)
		}
	})

	step("empty parameter values write in proportion to the bytes, not their square", func(t *testing.T) {
		card := Card{Version: "4.0", Properties: []Property{
			{Name: "X-A", Params: []ical.Parameter{{Name: "A", Values: make([]string, 3_000)}}, Value: strings.Repeat(",", 500)},
		}}
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		out := Write(card)
		runtime.ReadMemStats(&after)
		if allocated := after.TotalAlloc - before.TotalAlloc; allocated > uint64(len(out))*64+(1<<20) {
			t.Errorf("%d bytes allocated for %d written", allocated, len(out))
		}
	})
}
