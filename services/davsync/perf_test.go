// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build perf

package davsync

import (
	"database/sql"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/model"
)

// make test-perf's rule (engine/compose/perf_test.go): the large case at most mostRatio times the
// small one, each counted as at least floor.
const (
	mostRatio = 3
	floor     = 5 * time.Millisecond
	warmRuns  = 5
)

// TestSavingAnEventDoesNotGrowWithTheCalendar times one save of an event by the owner, told to the
// clients, in an account of 200 events and in one of 20,000: cold (the first save) and warm (the
// median of five).
func TestSavingAnEventDoesNotGrowWithTheCalendar(t *testing.T) {
	smallCold, smallWarm := timeEventSaves(t, 200)
	largeCold, largeWarm := timeEventSaves(t, 20_000)
	t.Logf("event save: cold %v -> %v, warm %v -> %v", smallCold, largeCold, smallWarm, largeWarm)
	for _, c := range []struct {
		name         string
		small, large time.Duration
	}{{"cold", smallCold, largeCold}, {"warm", smallWarm, largeWarm}} {
		if max(c.large, floor) > mostRatio*max(c.small, floor) {
			t.Errorf("a %s event save takes %v with 20,000 events against %v with 200", c.name, c.large, c.small)
		}
	}
}

func timeEventSaves(t *testing.T, events int) (cold, warm time.Duration) {
	t.Helper()
	h := newHarness(t)
	work := h.caldav.AddCalendar("Work", davserver.Calendar{})
	note := "DESCRIPTION:" + strings.Repeat("An agenda line for the meeting. ", 30)
	h.caldav.PutEvent(eventText("a", "Planning", 24, "FREQ=WEEKLY;COUNT=10", note), "a", work)
	s := h.service()
	h.coordinator(s).RefreshAll(h.ctx)
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: h.path}).EscapedPath()+"?_pragma=busy_timeout(10000)")
	h.must(err)
	_, err = db.Exec(fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
		INSERT INTO event (account, calendar, href, etag, ics, uid, series_json, detailed, organizer, origin)
		SELECT e.account, e.calendar, e.href || '-' || n.i, e.etag, e.ics, e.uid || '-' || n.i, e.series_json, e.detailed, e.organizer, e.origin
		FROM event e, n`, events-1))
	h.must(err)
	h.must(db.Close())
	id := h.all()[0].ID
	series, err := s.Series(h.ctx, id)
	h.must(err)
	if series.Base == nil {
		t.Fatal("no base")
	}
	d := *series.Base
	titles := []string{"Planning", "Planning, moved"}
	runs := make([]time.Duration, 0, warmRuns+1)
	for i := range warmRuns + 1 {
		d.Title = titles[i%2]
		started := time.Now()
		h.must(s.UpdateEvent(h.ctx, id, d, series.Rule, model.EditScope{}))
		runs = append(runs, time.Since(started))
	}
	warmTimes := slices.Clone(runs[1:])
	slices.Sort(warmTimes)
	return runs[0], warmTimes[len(warmTimes)/2]
}
