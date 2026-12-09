// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package diagnostics

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/store"
)

func flushed(t *testing.T, j *Journal) {
	t.Helper()
	if err := j.FlushWork(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func workOf(t *testing.T, st *store.Store) []WorkSum {
	t.Helper()
	sums, err := New(Config{Store: st}).Work(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return sums
}

// The engine's work is summed per day, account and kind: runs, those that ended other than done,
// the items and bytes they brought, their time and the slowest; another journal on the store (the
// export's) reads the sums.
func TestWorkIsSummedPerDayAccountAndKind(t *testing.T) {
	st := openStore(t)
	a := anna(t, st)
	c := &clock{now: start}
	j := New(Config{Store: st, Now: c.Now})
	j.NoteWork(a.ID, "fetch_ahead", "", 20, 3_000_000, 7*time.Second, "done")
	j.NoteWork(a.ID, "fetch_ahead", "", 20, 2_000_000, 9*time.Second, "imap.net.timeout")
	j.NoteWork(a.ID, "sync", "calendar", 0, 0, time.Second, "done")
	c.move(24 * time.Hour)
	j.NoteWork(a.ID, "fetch_ahead", "", 5, 500_000, 2*time.Second, "done")
	flushed(t, j)

	got := workOf(t, st)
	day := start.Format(time.DateOnly)
	next := start.Add(24 * time.Hour).Format(time.DateOnly)
	want := []WorkSum{
		{Day: day, Account: a.ID, Kind: "fetch_ahead", Runs: 2, NotDone: 1, Count: 40, Bytes: 5_000_000, MS: 16_000, SlowestMS: 9_000},
		{Day: day, Account: a.ID, Kind: "sync.calendar", Runs: 1, MS: 1_000, SlowestMS: 1_000},
		{Day: next, Account: a.ID, Kind: "fetch_ahead", Runs: 1, Count: 5, Bytes: 500_000, MS: 2_000, SlowestMS: 2_000},
	}
	if len(got) != len(want) {
		t.Fatalf("sums %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("sum %d is %+v, want %+v", i, got[i], want[i])
		}
	}
}

// A watch waits for the server for hours: waiting is not work, and is not summed.
func TestAWatchIsNotSummed(t *testing.T) {
	st := openStore(t)
	a := anna(t, st)
	j := New(Config{Store: st})
	j.NoteWork(a.ID, "watch", "", 0, 0, 5*time.Hour, "stopped")
	flushed(t, j)
	if got := workOf(t, st); len(got) != 0 {
		t.Fatalf("sums %+v", got)
	}
}

// The sums outlive a restart: an engine started again adds to what the last one kept.
func TestWorkSumsOutliveARestart(t *testing.T) {
	st := openStore(t)
	a := anna(t, st)
	c := &clock{now: start}
	first := New(Config{Store: st, Now: c.Now})
	first.NoteWork(a.ID, "sync", "", 3, 100, time.Second, "done")
	flushed(t, first)
	again := New(Config{Store: st, Now: c.Now})
	again.NoteWork(a.ID, "sync", "", 2, 50, 3*time.Second, "done")
	flushed(t, again)

	got := workOf(t, st)
	if len(got) != 1 || got[0].Runs != 2 || got[0].Count != 5 || got[0].MS != 4_000 || got[0].SlowestMS != 3_000 {
		t.Fatalf("sums %+v", got)
	}
}

// Days older than the journal keeps are let go.
func TestOldWorkIsLetGo(t *testing.T) {
	st := openStore(t)
	a := anna(t, st)
	c := &clock{now: start}
	j := New(Config{Store: st, Now: c.Now})
	j.NoteWork(a.ID, "sync", "", 1, 1, time.Second, "done")
	c.move(Kept + 48*time.Hour)
	j.NoteWork(a.ID, "sync", "", 1, 1, time.Second, "done")
	flushed(t, j)

	got := workOf(t, st)
	if len(got) != 1 || got[0].Day != c.Now().Format(time.DateOnly) {
		t.Fatalf("sums %+v", got)
	}
}

// Sums kept in a shape the reader does not take (saved data is hostile) are passed over, and the
// rest read.
func TestWorkSumsThatDoNotReadArePassedOver(t *testing.T) {
	st := openStore(t)
	a := anna(t, st)
	kept := `[{"day":"x","account":"Anna Andersson","kind":"sync","runs":1},` +
		`{"day":"2027-01-15","account":"` + string(a.ID) + `","kind":"sync","runs":2,"ms":5}, 7]`
	if err := st.SetSetting(context.Background(), workKey, kept); err != nil {
		t.Fatal(err)
	}
	got := workOf(t, st)
	if len(got) != 1 || got[0].Runs != 2 {
		t.Fatalf("sums %+v", got)
	}
	if err := st.SetSetting(context.Background(), workKey, "not JSON"); err != nil {
		t.Fatal(err)
	}
	if got := workOf(t, st); len(got) != 0 {
		t.Fatalf("sums %+v", got)
	}
}

// The export carries the sums, each account by its number, never its id.
func TestTheExportCarriesTheWork(t *testing.T) {
	st := openStore(t)
	a := anna(t, st)
	c := &clock{now: start}
	j := New(Config{Store: st, Now: c.Now})
	j.NoteWork(a.ID, "fetch_ahead", "", 20, 3_000_000, 7*time.Second, "done")
	flushed(t, j)

	text := export(t, New(Config{Store: st}))
	work := strings.Index(text, "Work:")
	if work < 0 || work < strings.Index(text, "Summary:") || work > strings.Index(text, "Journal:") {
		t.Fatalf("no work between the summary and the journal:\n%s", text)
	}
	if strings.Contains(text, string(a.ID)) {
		t.Fatalf("the account's id is in the export:\n%s", text)
	}
	if strings.Count(text[work:strings.Index(text, "Journal:")], "account 1 fetch_ahead") != 1 {
		t.Fatalf("no line for the account's work:\n%s", text)
	}
}

// Two engines on one store (the app's and the notification extension's) each add their work: one
// that wrote while the other ran loses nothing to the other's next write.
func TestTwoEnginesOnOneStoreAddUp(t *testing.T) {
	st := openStore(t)
	a := anna(t, st)
	c := &clock{now: start}
	app := New(Config{Store: st, Now: c.Now})
	extension := New(Config{Store: st, Now: c.Now})
	app.NoteWork(a.ID, "sync", "", 1, 10, time.Second, "done")
	flushed(t, app)
	extension.NoteWork(a.ID, "sync", "", 2, 20, 2*time.Second, "done")
	app.NoteWork(a.ID, "sync", "", 4, 40, 4*time.Second, "done")
	flushed(t, extension)
	flushed(t, app)

	got := workOf(t, st)
	if len(got) != 1 || got[0].Runs != 3 || got[0].Count != 7 || got[0].Bytes != 70 || got[0].MS != 7_000 || got[0].SlowestMS != 4_000 {
		t.Fatalf("sums %+v", got)
	}
}
