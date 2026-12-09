// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"errors"
	"testing"
)

// A folder's and a message's id go out as opaque prefixed text and come back as the same id.
func TestWireIDsGoOutAndComeBack(t *testing.T) {
	for _, id := range []FolderID{1, 7, 9_007_199_254_740_993} {
		got, err := ParseFolderID(id.Wire())
		if err != nil || got != id {
			t.Errorf("folder %d: %q back as %d, %v", id, id.Wire(), got, err)
		}
	}
	for _, id := range []MessageID{1, 91, 9_007_199_254_740_993} {
		got, err := ParseMessageID(id.Wire())
		if err != nil || got != id {
			t.Errorf("message %d: %q back as %d, %v", id, id.Wire(), got, err)
		}
	}
	if FolderID(7).Wire() == MessageID(7).Wire() {
		t.Error("a folder's and a message's id read the same")
	}
}

// A folder's id is never taken for a message's, and text that is no id is refused.
func TestAWireIDOfTheWrongKindOrNoNumberIsRefused(t *testing.T) {
	for _, text := range []string{"", "m", "m-1", "m+1", "m0x1", "m 1", "m1 ", "m99999999999999999999", "m01", "m0", "M1", "f1", "1"} {
		if id, err := ParseMessageID(text); !errors.Is(err, ErrWireID) {
			t.Errorf("message %q: %d, %v", text, id, err)
		}
	}
	for _, text := range []string{"", "f", "m1", "f1.5", "fx", "F1", "7"} {
		if id, err := ParseFolderID(text); !errors.Is(err, ErrWireID) {
			t.Errorf("folder %q: %d, %v", text, id, err)
		}
	}
}

// A thread's wire id is its first message's number after a t.
func TestAThreadIsNamedByItsFirstMessage(t *testing.T) {
	if got := MessageID(28).ThreadWire(); got != "t28" {
		t.Errorf("thread %q, want t28", got)
	}
}

// parseMessageIDSeeds are FuzzParseMessageID's seeds, run as unit cases by TestParseMessageIDSeeds.
func parseMessageIDSeeds(_ testing.TB, add func(text string)) {
	add("m1")
	add("f1")
}

func TestParseMessageIDSeeds(t *testing.T) {
	parseMessageIDSeeds(t, func(text string) { checkParseMessageID(t, text) })
}

func checkParseMessageID(t *testing.T, text string) {
	id, err := ParseMessageID(text)
	if err == nil && id.Wire() != text {
		t.Errorf("%q parsed as %d, which goes out as %q", text, id, id.Wire())
	}
}
