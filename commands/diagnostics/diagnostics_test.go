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
	"github.com/outwright/outwright-engine/model"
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
			Account: "6f1e2d3c-4b5a-4978-8695-a4b3c2d1e0f9", Area: "mail", Code: "imap.net.timeout", Class: model.FailurePassing})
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
	for _, s := range diagnosticscmd.CommandsWith(src, diagnosticscmd.Limits{Default: 2, Max: 4}) {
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
	Class     string `json:"class"`
	Retryable bool   `json:"retryable"`
}

// The diagnostics commands over a journal of five entries, pages of 2 and never more than 4.
func TestTheDiagnosticsCommands(t *testing.T) {
	src := newSource(5)
	journalTimes := func(res commands.Result) []string {
		var times []string
		for _, e := range roundTrip[struct{ Entries []entry }](t, res.Payload).Entries {
			times = append(times, e.Time)
		}
		return times
	}
	if !t.Run("the journal pages the newest first with no gap and no repeat, in the command's own fields", func(t *testing.T) {
		res, err := run(t, src, "diagnostics.journal", nil, "")
		if err != nil {
			t.Fatal(err)
		}
		first := roundTrip[struct{ Entries []entry }](t, res.Payload)
		if len(first.Entries) != 2 || first.Entries[0].Time != "2027-01-15T08:00:05Z" || res.Next == "" {
			t.Fatalf("first page %+v next %q", first, res.Next)
		}
		e := first.Entries[0]
		if e.Account != "6f1e2d3c-4b5a-4978-8695-a4b3c2d1e0f9" || e.Area != "mail" || e.Code != "imap.net.timeout" || e.Class != "passing" || !e.Retryable {
			t.Fatalf("the entry %+v", e)
		}
		var times []string
		last := res
		for cursor := res.Next; cursor != ""; {
			last, err = run(t, src, "diagnostics.journal", nil, cursor)
			if err != nil {
				t.Fatal(err)
			}
			times = append(times, journalTimes(last)...)
			cursor = last.Next
		}
		if !slices.Equal(times, []string{"2027-01-15T08:00:03Z", "2027-01-15T08:00:02Z", "2027-01-15T08:00:01Z"}) {
			t.Fatalf("later pages %v", times)
		}
		var fields map[string][]map[string]any
		b, _ := json.Marshal(last.Payload)
		if err := json.Unmarshal(b, &fields); err != nil {
			t.Fatal(err)
		}
		trusted := trustedOf(t, "diagnostics.journal")
		for k := range fields["entries"][0] {
			if !slices.Contains(trusted, k) {
				t.Errorf("%q is answered and not trusted", k)
			}
		}
	}) {
		return
	}
	if !t.Run("a page asked for more than the most shows the most", func(t *testing.T) {
		res, err := run(t, src, "diagnostics.journal", map[string]string{"limit": "9"}, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := journalTimes(res); len(got) != 4 || res.Next == "" {
			t.Fatalf("a page of %v, next %q", got, res.Next)
		}
	}) {
		return
	}
	if !t.Run("a cursor the command did not give is refused", func(t *testing.T) {
		_, err := run(t, newSource(1), "diagnostics.journal", nil, "v1.not-a-cursor")
		var f *commands.Failure
		if !errors.As(err, &f) || f.Code != protocol.CodeResolveFailed {
			t.Fatalf("err %v", err)
		}
	}) {
		return
	}
	if !t.Run("the export answers the archive as it was made", func(t *testing.T) {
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
	}) {
		return
	}
	t.Run("both commands are reads, and without a journal they fail and answer nothing", func(t *testing.T) {
		specs := diagnosticscmd.Commands(nil)
		if len(specs) != 2 {
			t.Errorf("%d commands", len(specs))
		}
		for _, s := range specs {
			if s.Class != protocol.ClassRead || !s.Read {
				t.Errorf("%s is not a read", s.Name)
			}
			if _, err := s.Run(ctx, commands.Request{Params: map[string]string{"limit": "1"}}, nil); err == nil {
				t.Errorf("%s answered without a journal", s.Name)
			}
		}
	})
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
