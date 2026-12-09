// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"slices"
	"testing"
)

// #232: a part's name in a BODYSTRUCTURE is read as the MIME reader reads it from the header: RFC
// 2047 encoded words decoded, RFC 2231 parameters (with a charset, in continuations) joined.
func TestAStructuresNamesAreDecoded(t *testing.T) {
	s, ok := fetchItems(mustParse(t, `* 1 FETCH (UID 9 BODYSTRUCTURE (`+
		`("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 20 1 NIL NIL NIL)`+
		`("MESSAGE" "RFC822" ("NAME" "=?UTF-8?Q?=C3=85rets_julkalender.eml?=") NIL NIL "7BIT" 100 NIL NIL NIL NIL ("ATTACHMENT" ("FILENAME" "=?UTF-8?Q?=C3=85rets_julkalender_=C3=A4r_h=C3=A4r!.eml?=")) NIL NIL)`+
		`("APPLICATION" "PDF" NIL NIL NIL "BASE64" 100 NIL ("ATTACHMENT" ("FILENAME*" "utf-8''%C3%A5r.pdf")) NIL NIL)`+
		`("APPLICATION" "PDF" NIL NIL NIL "BASE64" 100 NIL ("ATTACHMENT" ("FILENAME*0*" "utf-8''%C3%A5" "FILENAME*1" "rsbok.pdf")) NIL NIL)`+
		`("APPLICATION" "PDF" ("NAME*" "iso-8859-1''l%E5n.pdf") NIL NIL "BASE64" 100 NIL NIL NIL NIL)`+
		` "MIXED" ("BOUNDARY" "b1") NIL NIL))`).values).summary()
	if !ok {
		t.Fatal("no summary")
	}
	var names []string
	for _, p := range s.Structure {
		if p.Name != "" {
			names = append(names, p.Name)
		}
	}
	want := []string{"Årets julkalender är här!.eml", "år.pdf", "årsbok.pdf", "lån.pdf"}
	if !slices.Equal(names, want) {
		t.Errorf("names %q, want %q", names, want)
	}
}
