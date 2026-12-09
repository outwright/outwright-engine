// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"math/rand/v2"
	"testing"
)

// The tests of Tests/OutwrightIMAPTests/BodyOutlineTests.swift.

func outlineOf(t *testing.T, line string) []CalendarPartOutline {
	t.Helper()
	s, ok := fetchItems(mustParse(t, line).values).summary()
	if !ok {
		t.Fatal("no summary")
	}
	return s.CalendarParts
}

func TestAnInvitationsCalendarPartIsSeenWithoutItsBody(t *testing.T) {
	got := outlineOf(t, `* 1 FETCH (UID 9 BODYSTRUCTURE (("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 20 1 NIL NIL NIL)`+
		`("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "QUOTED-PRINTABLE" 90000 900 NIL NIL NIL)`+
		`("text" "calendar" ("charset" "utf-8" "method" "REQUEST") NIL NIL "BASE64" 2400 31 NIL NIL NIL)`+
		` "ALTERNATIVE" ("BOUNDARY" "b1") NIL NIL))`)
	if len(got) != 1 || got[0].Method != "REQUEST" {
		t.Fatalf("got %+v", got)
	}
}

func TestACalendarInAnAttachedMessageIsNotTheMessagesOwn(t *testing.T) {
	got := outlineOf(t, `* 1 FETCH (UID 9 BODYSTRUCTURE (("TEXT" "PLAIN" NIL NIL NIL "7BIT" 20 1)`+
		`("MESSAGE" "RFC822" NIL NIL NIL "7BIT" 900 (NIL "Fwd" NIL NIL NIL NIL NIL NIL NIL NIL)`+
		` ("TEXT" "CALENDAR" ("METHOD" "REQUEST") NIL NIL "7BIT" 400 10) 30)`+
		` "MIXED"))`)
	if len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestAMessageThatIsOnlyACalendarHasOnePartWithoutAMethod(t *testing.T) {
	got := outlineOf(t, `* 1 FETCH (UID 9 BODYSTRUCTURE ("TEXT" "CALENDAR" NIL NIL NIL "7BIT" 300 9))`)
	if len(got) != 1 || got[0].Method != "" {
		t.Fatalf("got %+v", got)
	}
}

func TestNoBodyStructureMeansNoCalendarParts(t *testing.T) {
	if got := outlineOf(t, `* 1 FETCH (UID 9 FLAGS ())`); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestSurvivesArbitraryTrees(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xB0D7, 0))
	words := []string{"TEXT", "CALENDAR", "text", "calendar", "MESSAGE", "RFC822", "METHOD", "REQUEST", "NIL", "12", "-1", "99999999999", "ALTERNATIVE", ""}
	var tree func(depth int) value
	tree = func(depth int) value {
		pick := rng.IntN(10)
		if depth > 0 && pick < 4 {
			var l []value
			for range rng.IntN(12) {
				l = append(l, tree(depth-1))
			}
			return listValue(l)
		}
		w := words[rng.IntN(len(words))]
		if pick < 7 {
			return atomValue(w)
		}
		return stringValue([]byte(w))
	}
	for range 5000 {
		s, _ := fetchItems([]value{listValue([]value{atomValue("UID"), atomValue("1"), atomValue("BODYSTRUCTURE"), tree(8)})}).summary()
		if len(s.CalendarParts) > maxCalendarParts {
			t.Fatalf("%d parts", len(s.CalendarParts))
		}
	}
}

// fileOf is whether a summary's BODYSTRUCTURE shows a file, and whether it had one at all.
func fileOf(t *testing.T, line string) (has, structured bool) {
	t.Helper()
	s, ok := fetchItems(mustParse(t, line).values).summary()
	if !ok {
		t.Fatal("no summary")
	}
	return s.HasFile, s.Structured
}

const (
	plainPart     = `("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 20 1 NIL NIL NIL NIL)`
	signaturePart = `("APPLICATION" "PGP-SIGNATURE" ("NAME" "OpenPGP_signature.asc") NIL "OpenPGP digital signature" "7BIT" 665 NIL` +
		` ("ATTACHMENT" ("FILENAME" "OpenPGP_signature.asc")) NIL NIL)`
	signedTail = ` "SIGNED" ("MICALG" "pgp-sha256" "PROTOCOL" "application/pgp-signature" "BOUNDARY" "s") NIL NIL)`
)

func TestASignedMessagesFileIsSeenWithoutItsBody(t *testing.T) {
	csv := `("TEXT" "CSV" ("CHARSET" "utf-8" "NAME" "data.csv") NIL NIL "BASE64" 200 3 NIL ("ATTACHMENT" ("FILENAME" "data.csv")) NIL NIL)`
	has, structured := fileOf(t, `* 1 FETCH (UID 9 BODYSTRUCTURE ((`+plainPart+csv+` "MIXED" ("BOUNDARY" "m") NIL NIL)`+signaturePart+signedTail+`)`)
	if !has || !structured {
		t.Fatalf("has %v, structured %v", has, structured)
	}
}

func TestASignatureIsNoFile(t *testing.T) {
	if has, _ := fileOf(t, `* 1 FETCH (UID 9 BODYSTRUCTURE (`+plainPart+signaturePart+signedTail+`)`); has {
		t.Fatal("a signature counted as a file")
	}
}

func TestInlinePicturesAndTheTextAreNoFile(t *testing.T) {
	for name, structure := range map[string]string{
		"related": `(("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "7BIT" 200 4 NIL NIL NIL NIL)` +
			`("IMAGE" "PNG" ("NAME" "a.png") "<pic1@example.org>" NIL "BASE64" 5000 NIL ("INLINE" ("FILENAME" "a.png")) NIL NIL)` +
			` "RELATED" ("BOUNDARY" "r") NIL NIL)`,
		"inline in mixed": `(` + plainPart + `("IMAGE" "JPEG" NIL NIL NIL "BASE64" 5000 NIL ("INLINE" NIL) NIL NIL) "MIXED")`,
		"alternative":     `(` + plainPart + `("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "7BIT" 200 4) "ALTERNATIVE")`,
		"invitation": `(` + plainPart + `("text" "calendar" ("method" "REQUEST") NIL NIL "BASE64" 2400 31 NIL NIL NIL NIL)` +
			` "ALTERNATIVE")`,
		"one text": plainPart,
	} {
		if has, structured := fileOf(t, `* 1 FETCH (UID 9 BODYSTRUCTURE `+structure+`)`); has || !structured {
			t.Errorf("%s: has %v, structured %v", name, has, structured)
		}
	}
}

func TestFilesAreSeen(t *testing.T) {
	for name, structure := range map[string]string{
		"pdf without a disposition": `(` + plainPart + `("APPLICATION" "PDF" ("NAME" "a.pdf") NIL NIL "BASE64" 9000) "MIXED")`,
		"named text":                `(` + plainPart + `("TEXT" "PLAIN" ("NAME" "notes.txt") NIL NIL "7BIT" 20 1) "MIXED")`,
		"attached message": `(` + plainPart + `("MESSAGE" "RFC822" NIL NIL NIL "7BIT" 900 (NIL "Fwd" NIL NIL NIL NIL NIL NIL NIL NIL)` +
			` ("TEXT" "PLAIN" NIL NIL NIL "7BIT" 400 10) 30) "MIXED")`,
		"a message that is one file": `("APPLICATION" "ZIP" NIL NIL NIL "BASE64" 9000)`,
		// A calendar named only by RFC 2231 is a file the owner was sent, not an invitation's own part.
		"calendar named by name*": `(` + plainPart + `("TEXT" "CALENDAR" ("NAME*" "utf-8''m%C3%B6te.ics") NIL NIL "7BIT" 200 4) "MIXED")`,
		"calendar named by filename*": `(` + plainPart + `("TEXT" "CALENDAR" NIL NIL NIL "7BIT" 200 4 NIL` +
			` ("INLINE" ("FILENAME*0*" "utf-8''m%C3%B6te" "FILENAME*1" ".ics")) NIL NIL) "MIXED")`,
	} {
		if has, _ := fileOf(t, `* 1 FETCH (UID 9 BODYSTRUCTURE `+structure+`)`); !has {
			t.Errorf("%s: no file", name)
		}
	}
}

// What is encrypted cannot be seen into before it is opened: its parts are no files.
func TestAnEncryptedMessageShowsNoFile(t *testing.T) {
	for name, structure := range map[string]string{
		"openpgp": `(("APPLICATION" "PGP-ENCRYPTED" NIL NIL "PGP/MIME version identification" "7BIT" 11 NIL NIL NIL NIL)` +
			`("APPLICATION" "OCTET-STREAM" ("NAME" "encrypted.asc") NIL "OpenPGP encrypted message" "7BIT" 5000 NIL` +
			` ("INLINE" ("FILENAME" "encrypted.asc")) NIL NIL) "ENCRYPTED" ("PROTOCOL" "application/pgp-encrypted" "BOUNDARY" "e") NIL NIL)`,
		"s/mime": `("APPLICATION" "PKCS7-MIME" ("SMIME-TYPE" "enveloped-data" "NAME" "smime.p7m") NIL NIL "BASE64" 9000 NIL` +
			` ("ATTACHMENT" ("FILENAME" "smime.p7m")) NIL NIL)`,
	} {
		if has, _ := fileOf(t, `* 1 FETCH (UID 9 BODYSTRUCTURE `+structure+`)`); has {
			t.Errorf("%s: a file", name)
		}
	}
}

func TestNoBodyStructureIsNotStructured(t *testing.T) {
	if has, structured := fileOf(t, `* 1 FETCH (UID 9 FLAGS ())`); has || structured {
		t.Fatalf("has %v, structured %v", has, structured)
	}
}

func TestTheReadersRulesHoldInTheOutline(t *testing.T) {
	for name, tc := range map[string]struct {
		structure string
		file      bool
	}{
		"an attached message marked inline": {`(` + plainPart + `("MESSAGE" "RFC822" NIL NIL NIL "7BIT" 900 (NIL "Fwd" NIL NIL NIL NIL NIL NIL NIL NIL)` +
			` ("TEXT" "PLAIN" NIL NIL NIL "7BIT" 400 10) 30 NIL ("INLINE" NIL) NIL NIL) "MIXED")`, true},
		"a picture by its id alone": {`(` + plainPart + `("IMAGE" "PNG" NIL "<p1@example.org>" NIL "BASE64" 5000) "RELATED")`, false},
		"a pdf by its id alone":     {`(` + plainPart + `("APPLICATION" "PDF" NIL "<d1@example.org>" NIL "BASE64" 5000) "RELATED")`, false},
		"a named pdf sent inline": {`(` + plainPart + `("APPLICATION" "PDF" ("NAME" "a.pdf") NIL NIL "BASE64" 9000 NIL` +
			` ("INLINE" ("FILENAME" "a.pdf")) NIL NIL) "MIXED")`, true},
		"a signature file in a mixed": {`(` + plainPart + signaturePart + ` "MIXED")`, true},
		"a second text":               {`(` + plainPart + plainPart + ` "MIXED")`, true},
		"a second text inline":        {`(` + plainPart + `("TEXT" "PLAIN" NIL NIL NIL "7BIT" 20 1 NIL ("INLINE" NIL) NIL NIL) "MIXED")`, false},
		"a named calendar":            {`(` + plainPart + `("TEXT" "CALENDAR" ("NAME" "trip.ics") NIL NIL "7BIT" 300 9) "MIXED")`, true},
	} {
		if has, _ := fileOf(t, `* 1 FETCH (UID 9 BODYSTRUCTURE `+tc.structure+`)`); has != tc.file {
			t.Errorf("%s: file %v", name, has)
		}
	}
}

// A BODYSTRUCTURE that is no structure leaves the message to its headers.
func TestANilBodyStructureIsNotStructured(t *testing.T) {
	for _, line := range []string{`* 1 FETCH (UID 9 BODYSTRUCTURE NIL)`, `* 1 FETCH (UID 9 BODYSTRUCTURE ())`} {
		if _, structured := fileOf(t, line); structured {
			t.Errorf("%s: structured", line)
		}
	}
}
