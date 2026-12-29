// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package diagnostics

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/outwright/outwright-engine/model"
)

const (
	// workKey is the store's setting the work sums are kept under.
	workKey = "diagnostics.work"
	// maxWorkSums is the most sums kept: the newest days'. A week of seven accounts' eight kinds is
	// about 400, which keeps the report short to read beside its journal.
	maxWorkSums = 500
	// workDelay is how long after a piece of work ends the sums are written, so a run of work is
	// one write, outside the work's own path.
	workDelay = 5 * time.Second
	// watchKind is the kind of a watch's piece: waiting for the server, not work, and not summed.
	watchKind = "watch"
)

// WorkSum is the engine's work of one kind for an account on one day (UTC): how many pieces ran,
// how many ended other than done, the items and bytes they brought, their time and the slowest.
// Only codes, counts and times.
type WorkSum struct {
	Day       string          `json:"day"`
	Account   model.AccountID `json:"account"`
	Kind      string          `json:"kind"`
	Runs      int             `json:"runs"`
	NotDone   int             `json:"not_done,omitempty"`
	Count     int             `json:"count,omitempty"`
	Bytes     int64           `json:"bytes,omitempty"`
	MS        int64           `json:"ms,omitempty"`
	SlowestMS int64           `json:"slowest_ms,omitempty"`
}

type workKey3 struct {
	day     string
	account model.AccountID
	kind    string
}

// NoteWork adds one piece of the engine's work that ended: its kind ("sync", "fetch_ahead", …)
// and area ("calendar", "" for none), the items and bytes it brought, how long it took and why it
// ended ("done" when it did). A watch is waiting, not work, and is left out. What is noted is added
// to the store's sums a moment later (workDelay) on a goroutine of its own, and by FlushWork.
func (j *Journal) NoteWork(account model.AccountID, kind, area string, count int, bytes int64, took time.Duration, reason string) {
	if j.cfg.Store == nil || kind == watchKind || !isCode(string(account)) || account == "" || !isCode(kind) || kind == "" || !isCode(area) {
		return
	}
	if area != "" {
		kind += "." + area
	}
	s := WorkSum{Day: j.cfg.Now().UTC().Format(time.DateOnly), Account: account, Kind: kind, Runs: 1, Count: max(count, 0),
		Bytes: max(bytes, 0), MS: max(took.Milliseconds(), 0)}
	s.SlowestMS = s.MS
	if reason != "done" {
		s.NotDone = 1
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.work == nil {
		j.work = map[workKey3]WorkSum{}
	}
	addWork(j.work, s)
	if j.workTimer == nil {
		j.workTimer = time.AfterFunc(workDelay, func() {
			ctx, cancel := context.WithTimeout(context.Background(), writeTime)
			defer cancel()
			_ = j.FlushWork(ctx)
		})
	}
}

// FlushWork adds the work noted since the last flush to the sums the store keeps, read and written
// in one transaction, so the sums of another engine on the same store (the notification
// extension's) add up rather than one writing over the other; the days older than Kept and all but
// the newest maxWorkSums are let go. What could not be written is kept for the next flush. The
// store is written outside the journal's lock: noting work never waits on it.
func (j *Journal) FlushWork(ctx context.Context) error {
	if j.cfg.Store == nil {
		return nil
	}
	j.flushMu.Lock()
	defer j.flushMu.Unlock()
	j.mu.Lock()
	if j.workTimer != nil {
		j.workTimer.Stop()
		j.workTimer = nil
	}
	noted := j.work
	j.work = nil
	j.mu.Unlock()
	if len(noted) == 0 {
		return nil
	}
	now := j.cfg.Now()
	err := j.cfg.Store.UpdateSetting(ctx, workKey, func(value string, _ bool) (string, error) {
		all := map[workKey3]WorkSum{}
		for _, s := range readWork(value) {
			addWork(all, s)
		}
		for _, s := range noted {
			addWork(all, s)
		}
		b, err := json.Marshal(keptWork(all, now))
		return string(b), err
	})
	if err != nil {
		// Kept for the next flush (at Suspend, Close, an export, or the next work's).
		j.mu.Lock()
		if j.work == nil {
			j.work = map[workKey3]WorkSum{}
		}
		for _, s := range noted {
			addWork(j.work, s)
		}
		j.mu.Unlock()
	}
	return err
}

// Work is the work sums the store keeps, by day, then account, then kind; a sum that does not read
// as one is passed over.
func (j *Journal) Work(ctx context.Context) ([]WorkSum, error) {
	if j.cfg.Store == nil {
		return nil, nil
	}
	value, ok, err := j.cfg.Store.Setting(ctx, workKey)
	if err != nil || !ok {
		return nil, err
	}
	sums := readWork(value)
	sortWork(sums)
	return sums, nil
}

// addWork adds s to the sum of its day, account and kind in work.
func addWork(work map[workKey3]WorkSum, s WorkSum) {
	k := workKey3{day: s.Day, account: s.Account, kind: s.Kind}
	sum, ok := work[k]
	if !ok {
		work[k] = s
		return
	}
	sum.Runs = addClamped(sum.Runs, s.Runs)
	sum.NotDone = addClamped(sum.NotDone, s.NotDone)
	sum.Count = addClamped(sum.Count, s.Count)
	sum.Bytes = addClamped(sum.Bytes, s.Bytes)
	sum.MS = addClamped(sum.MS, s.MS)
	sum.SlowestMS = max(sum.SlowestMS, s.SlowestMS)
	work[k] = sum
}

// readWork is the sums in value that read as sums: a day, an account and a kind of codes, and no
// negative figure.
func readWork(value string) []WorkSum {
	var raw []json.RawMessage
	if len(value) > 4<<20 || json.Unmarshal([]byte(value), &raw) != nil {
		return nil
	}
	var out []WorkSum
	for _, r := range raw[:min(len(raw), maxWorkSums)] {
		var s WorkSum
		if json.Unmarshal(r, &s) != nil {
			continue
		}
		if _, err := time.Parse(time.DateOnly, s.Day); err != nil || s.Account == "" || !isCode(string(s.Account)) ||
			s.Kind == "" || !isCode(s.Kind) || s.Runs < 0 || s.NotDone < 0 || s.Count < 0 || s.Bytes < 0 || s.MS < 0 || s.SlowestMS < 0 {
			continue
		}
		out = append(out, s)
	}
	return out
}

// keptWork is the sums of the days within Kept of now, the newest maxWorkSums, sorted.
func keptWork(work map[workKey3]WorkSum, now time.Time) []WorkSum {
	oldest := now.UTC().Add(-Kept).Format(time.DateOnly)
	var sums []WorkSum
	for _, s := range work {
		if s.Day >= oldest {
			sums = append(sums, s)
		}
	}
	sortWork(sums)
	return sums[max(0, len(sums)-maxWorkSums):]
}

func sortWork(sums []WorkSum) {
	slices.SortFunc(sums, func(a, b WorkSum) int {
		return cmp.Or(cmp.Compare(a.Day, b.Day), cmp.Compare(a.Account, b.Account), cmp.Compare(a.Kind, b.Kind))
	})
}

// workLines is the export's work: a line per sum, the account by its number (by its fingerprint
// when it is no longer here); "none" for none.
func workLines(sums []WorkSum, numbers map[model.AccountID]int) []string {
	lines := make([]string, 0, len(sums))
	for _, s := range sums {
		who := fingerprint(s.Account)
		if n, ok := numbers[s.Account]; ok {
			who = "account " + itoa(n)
		}
		lines = append(lines, s.Day+" "+who+" "+s.Kind+": "+itoa(s.Runs)+" runs, "+itoa(s.NotDone)+" not done, "+
			itoa(s.Count)+" items, "+i64(s.Bytes)+" bytes, "+i64(s.MS)+" ms, slowest "+i64(s.SlowestMS)+" ms")
	}
	if len(lines) == 0 {
		return []string{"none"}
	}
	return lines
}

func addClamped[N int | int64](a, b N) N {
	if s := a + b; s >= a {
		return s
	}
	return a
}

// runningLines is the export's work not ended: a line per piece, the account by its number (by its
// fingerprint when it is no longer here), its folder by its id or its area, how far it got, its
// rate, how long it has run and what it waits on.
func runningLines(work []RunningWork, numbers map[model.AccountID]int) []string {
	lines := make([]string, 0, len(work))
	for _, w := range work {
		who := fingerprint(w.Account)
		if n, ok := numbers[w.Account]; ok {
			who = "account " + itoa(n)
		}
		where := "folder " + i64(w.Folder)
		if w.Area != "" {
			where = w.Area
		}
		line := who + " " + w.Kind + " " + where + ": " + itoa(w.Done) + " of " + itoa(w.Total) + ", " +
			itoa(w.PerMinute) + " per minute, " + i64(int64(w.For/time.Second)) + " s"
		if w.Waiting != "" {
			line += ", waiting " + w.Waiting
		}
		lines = append(lines, line)
	}
	return lines
}
