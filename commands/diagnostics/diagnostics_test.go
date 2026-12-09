// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package diagnostics_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	diagnosticscmd "github.com/outwright/outwright-engine/commands/diagnostics"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/diagnostics"
)

var ctx = context.Background()

// source is a journal of n entries, the newest with the highest id, and an export.
type source struct {
	entries []diagnostics.Entry
	export  []byte
}

func newSource(n int) *source {
	s := &source{export: []byte("Outwright diagnostics\nAccounts: 0\n")}
	for i := 1; i <= n; i++ {
		s.entries = append(s.entries, diagnostics.Entry{ID: int64(i), Time: time.Unix(1_800_000_000+int64(i), 0).UTC(),
			Account: "6f1e2d3c-4b5a-4978-8695-a4b3c2d1e0f9", Area: "mail", Code: "imap.net.timeout", Retryable: true})
	}
	return s
}

func (s *source) Entries(_ context.Context, before int64, limit int) ([]diagnostics.Entry, error) {
	var out []diagnostics.Entry
	for i := len(s.entries) - 1; i >= 0 && len(out) < limit; i-- {
		if before <= 0 || s.entries[i].ID < before {
			out = append(out, s.entries[i])
		}
	}
	return out, nil
}

func (s *source) Export(context.Context) ([]byte, error) { return s.export, nil }

func run(t *testing.T, src diagnosticscmd.Source, name string, params map[string]string, cursor string) (commands.Result, error) {
	t.Helper()
	r := commands.NewRegistry()
	for _, s := range diagnosticscmd.Commands(src) {
		r.Add(s)
	}
	spec, resolved, err := r.Resolve(name, params)
	if err != nil {
		t.Fatal(err)
	}
	return spec.Run(ctx, commands.Request{Params: resolved, Cursor: cursor}, nil)
}

// roundTrip is the payload as a client reads it.
func roundTrip[T any](t *testing.T, payload any) T {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

type entry struct {
	Time      string `json:"time"`
	Account   string `json:"account"`
	Area      string `json:"area"`
	Code      string `json:"code"`
	Retryable bool   `json:"retryable"`
}

// diagnostics.journal answers the newest entries first, a page at a time, and every field it
// answers is one of the command's trusted ones: a code, an id, a flag or a time.
func TestTheJournalCommandPagesTheNewestFirst(t *testing.T) {
	src := newSource(5)
	res, err := run(t, src, "diagnostics.journal", map[string]string{"limit": "2"}, "")
	if err != nil {
		t.Fatal(err)
	}
	first := roundTrip[struct{ Entries []entry }](t, res.Payload)
	if len(first.Entries) != 2 || first.Entries[0].Time != "2027-01-15T08:00:05Z" || res.Next == "" {
		t.Fatalf("first page %+v next %q", first, res.Next)
	}
	e := first.Entries[0]
	if e.Account != "6f1e2d3c-4b5a-4978-8695-a4b3c2d1e0f9" || e.Area != "mail" || e.Code != "imap.net.timeout" || !e.Retryable {
		t.Fatalf("the entry %+v", e)
	}
	var times []string
	for cursor := res.Next; cursor != ""; {
		res, err := run(t, src, "diagnostics.journal", nil, cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range roundTrip[struct{ Entries []entry }](t, res.Payload).Entries {
			times = append(times, e.Time)
		}
		cursor = res.Next
	}
	if !slices.Equal(times, []string{"2027-01-15T08:00:03Z", "2027-01-15T08:00:02Z", "2027-01-15T08:00:01Z"}) {
		t.Fatalf("later pages %v", times)
	}
	var fields map[string][]map[string]any
	b, _ := json.Marshal(res.Payload)
	if err := json.Unmarshal(b, &fields); err != nil {
		t.Fatal(err)
	}
	trusted := trustedOf(t, "diagnostics.journal")
	for k := range fields["entries"][0] {
		if !slices.Contains(trusted, k) {
			t.Errorf("%q is answered and not trusted", k)
		}
	}
}

// A cursor the command did not give is refused.
func TestTheJournalCommandRefusesAForeignCursor(t *testing.T) {
	_, err := run(t, newSource(1), "diagnostics.journal", nil, "v1.not-a-cursor")
	var f *commands.Failure
	if !errors.As(err, &f) || f.Code != protocol.CodeResolveFailed {
		t.Fatalf("err %v", err)
	}
}

// diagnostics.export answers the export as base64, read back as it was made.
func TestTheExportCommandAnswersTheArchive(t *testing.T) {
	src := newSource(0)
	res, err := run(t, src, "diagnostics.export", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	got := roundTrip[struct{ Archive string }](t, res.Payload)
	data, err := base64.StdEncoding.DecodeString(got.Archive)
	if err != nil || string(data) != string(src.export) {
		t.Fatalf("archive %q %v", data, err)
	}
	if !slices.Contains(trustedOf(t, "diagnostics.export"), "archive") {
		t.Error("the archive is not trusted")
	}
}

// Both commands are reads; without a journal they fail and answer nothing.
func TestTheCommandsAreReads(t *testing.T) {
	for _, s := range diagnosticscmd.Commands(nil) {
		if s.Class != protocol.ClassRead || !s.Read {
			t.Errorf("%s is not a read", s.Name)
		}
		if _, err := s.Run(ctx, commands.Request{Params: map[string]string{"limit": "1"}}, nil); err == nil {
			t.Errorf("%s answered without a journal", s.Name)
		}
	}
	if n := len(diagnosticscmd.Commands(nil)); n != 2 {
		t.Errorf("%d commands", n)
	}
}

func trustedOf(t *testing.T, name string) []string {
	t.Helper()
	for _, s := range diagnosticscmd.Commands(nil) {
		if s.Name == name {
			return s.Trusted
		}
	}
	t.Fatalf("no %s", name)
	return nil
}
