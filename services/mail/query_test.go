// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
)

func yes() *bool { v := true; return &v }
func no() *bool  { v := false; return &v }

func day(y int, m time.Month, d int) *time.Time {
	t := time.Date(y, m, d, 0, 0, 0, 0, time.Local)
	return &t
}

func TestParseQueryReadsEachKey(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want Query
	}{
		{"", Query{}},
		{"budget meeting", Query{Text: "budget meeting"}},
		{"from:bo@example.org", Query{From: []string{"bo@example.org"}}},
		{"to:anna", Query{To: []string{"anna"}}},
		{"subject:plan", Query{Subject: []string{"plan"}}},
		{"after:2026-11-19", Query{After: day(2026, 11, 19)}},
		{"before:2026-01-02", Query{Before: day(2026, 1, 2)}},
		{"folder:inbox", Query{Folder: "inbox"}},
		{"account:work", Query{Account: "work"}},
		{"is:unread", Query{Unread: yes()}},
		{"is:read", Query{Unread: no()}},
		{"is:flagged", Query{Flagged: yes()}},
		{"is:focused", Query{Class: model.InboxFocused}},
		{"is:other", Query{Class: model.InboxOther}},
		{"has:attachment", Query{HasAttachment: yes()}},
		{"FROM:Bo IS:Unread", Query{From: []string{"Bo"}, Unread: yes()}},
	}
	for _, c := range cases {
		got, err := ParseQuery(c.in)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("ParseQuery(%q) = %+v, %v; want %+v", c.in, got, err, c.want)
		}
	}
}

func TestQuotedValuesGroupWords(t *testing.T) {
	t.Parallel()
	got, err := ParseQuery(`from:"Bo Ek" subject:"sommar plan" "exakt fras" folder:"Old Projects" ord`)
	want := Query{From: []string{"Bo Ek"}, Subject: []string{"sommar plan"}, Folder: "Old Projects", Text: "exakt fras ord"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
	// A quote left open runs to the end.
	if got, err := ParseQuery(`subject:"open ended`); err != nil || !reflect.DeepEqual(got.Subject, []string{"open ended"}) {
		t.Errorf("got %+v, %v", got, err)
	}
	// Text holding a colon is quoted, and is text.
	if got, err := ParseQuery(`"http://example.org" 10:30`); err != nil || got.Text != "http://example.org 10:30" {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestTheKeysCombine(t *testing.T) {
	t.Parallel()
	got, err := ParseQuery("from:bo from:cy to:anna is:unread is:flagged has:attachment after:2026-01-01 before:2026-02-01 account:me folder:archive rapport")
	want := Query{Text: "rapport", From: []string{"bo", "cy"}, To: []string{"anna"}, After: day(2026, 1, 1), Before: day(2026, 2, 1),
		Folder: "archive", Unread: yes(), Flagged: yes(), HasAttachment: yes(), Account: "me"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestAnUnknownKeyIsAnErrorNamingIt(t *testing.T) {
	t.Parallel()
	for _, in := range []string{"size:>5", "budget Label:x", "cc:bo"} {
		_, err := ParseQuery(in)
		var unknown *UnknownKeyError
		if !errors.Is(err, ErrUnknownKey) || !errors.As(err, &unknown) || !strings.Contains(in, unknown.Key+":") || !strings.Contains(err.Error(), unknown.Key) {
			t.Errorf("%q: %v", in, err)
		}
	}
}

// The language has no "not": a leading minus is refused, never searched for as a word.
func TestAMinusForNotIsAnError(t *testing.T) {
	t.Parallel()
	for _, in := range []string{`"MCP eval" -folder:trash`, `"MCP eval" -nonsense`, `budget -"a phrase"`, "-is:unread", "-Från"} {
		if _, err := ParseQuery(in); !errors.Is(err, ErrNegation) {
			t.Errorf("%q: %v", in, err)
		}
	}
	for _, in := range []string{"-5", "a-b", "- budget", `"-x"`, "from:-bo", "budget -"} {
		if _, err := ParseQuery(in); err != nil {
			t.Errorf("%q: %v", in, err)
		}
	}
}

func TestAValueAKeyCannotTakeIsAnError(t *testing.T) {
	t.Parallel()
	for _, in := range []string{"after:yesterday", "before:2026-13-01", "after:2026-02-30", "before:19-11-2026", "is:big", "has:pictures", "from:", `to:""`} {
		if _, err := ParseQuery(in); !errors.Is(err, ErrBadValue) {
			t.Errorf("%q: %v", in, err)
		}
	}
}

func TestAQueryIsBounded(t *testing.T) {
	t.Parallel()
	if _, err := ParseQuery(strings.Repeat("ord ", maxQueryTerms+1)); !errors.Is(err, ErrQueryTooLong) {
		t.Errorf("too many terms: %v", err)
	}
	if _, err := ParseQuery(strings.Repeat("x", maxQueryBytes+1)); !errors.Is(err, ErrQueryTooLong) {
		t.Errorf("too long: %v", err)
	}
}

// parseQuerySeeds are FuzzParseQuery's seeds, run as unit cases by TestParseQuerySeeds.
func parseQuerySeeds(_ testing.TB, add func(s string)) {
	for _, seed := range []string{"from:bo is:unread", `subject:"a b`, "size:>5", "after:2026-11-19", `"`, "::", "is:", "ä:ö"} {
		add(seed)
	}
}

func TestParseQuerySeeds(t *testing.T) {
	t.Parallel()
	parseQuerySeeds(t, func(s string) { checkParseQuery(t, s) })
}

func checkParseQuery(t *testing.T, s string) {
	q, err := ParseQuery(s)
	if err != nil {
		return
	}
	for _, list := range [][]string{q.From, q.To, q.Subject} {
		for _, v := range list {
			if v == "" {
				t.Errorf("%q: an empty value", s)
			}
		}
	}
	if len(q.Text) > len(s) {
		t.Errorf("%q: the text grew", s)
	}
}
