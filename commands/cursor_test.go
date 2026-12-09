// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package commands

import (
	"strings"
	"testing"
)

type page struct {
	Query string `json:"q"`
	At    int64  `json:"i"`
}

// A cursor comes back as the page it was made from, and only under its own prefix.
func TestCursorRoundTrip(t *testing.T) {
	want := page{Query: "dentist", At: 42}
	text := EncodeCursor("t1.", want)
	var got page
	if !DecodeCursor("t1.", text, &got) || got != want {
		t.Fatalf("%q read as %+v", text, got)
	}
	if DecodeCursor("u1.", text, &got) {
		t.Error("read under another list's prefix")
	}
}

// Text no list gave is not a cursor: no prefix, not base64url, not JSON, or past the cap.
func TestCursorRefusesOtherText(t *testing.T) {
	for _, text := range []string{"", "t1.", "t1.!!", "t1.bm90IGpzb24", "eyJxIjoiYSJ9",
		"t1." + strings.Repeat("A", 4*maxCursor)} {
		var got page
		if DecodeCursor("t1.", text, &got) {
			t.Errorf("%.40q read as %+v", text, got)
		}
	}
}

// decodeCursorSeeds are FuzzDecodeCursor's seeds, run as unit cases by TestDecodeCursorSeeds.
func decodeCursorSeeds(_ testing.TB, add func(text string)) {
	add("t1." + EncodeCursor("", page{At: 1}))
	add("t1.%%%")
}

func TestDecodeCursorSeeds(t *testing.T) {
	decodeCursorSeeds(t, func(text string) { checkDecodeCursor(t, text) })
}

func checkDecodeCursor(t *testing.T, text string) {
	var got page
	_ = DecodeCursor("t1.", text, &got)
}
