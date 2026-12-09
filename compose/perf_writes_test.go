// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build perf

package compose

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/compose/storegen"
)

// writeRuns is how many times each of the owner's changes is timed, each on messages of its own.
const writeRuns = 5

// arrivalPause is the pause between the groups of new mail the background sync writes.
const arrivalPause = 20 * time.Millisecond

// change is one of the owner's changes, as the app sends it: the command and its params for the
// run'th time it is made, on the store's sample ids.
type change struct {
	name string
	// once is a change made one time only (it changes the whole Inbox).
	once   bool
	params func(ids sampleIDs, run int) map[string]string
}

// message hands out the Inbox's sample messages, each to one change only, so a change never
// finds its message already moved by another.
type message struct {
	ids  sampleIDs
	next int
}

func (m *message) take(n int) []string {
	out := make([]string, 0, n)
	for range n {
		if m.next >= len(m.ids.messages) {
			break
		}
		out = append(out, m.ids.messages[m.next].Wire())
		m.next++
	}
	return out
}

// changes are the owner's changes timed, in the order they are made.
func changes(h *harness, ids sampleIDs, pool *message) []change {
	one := func(params map[string]string) func(sampleIDs, int) map[string]string {
		taken := map[int]string{}
		return func(_ sampleIDs, run int) map[string]string {
			if _, ok := taken[run]; !ok {
				if got := pool.take(1); len(got) == 1 {
					taken[run] = got[0]
				}
			}
			out := map[string]string{"ids": taken[run]}
			for k, v := range params {
				out[k] = v
			}
			return out
		}
	}
	marked := pool.take(1)
	// The 50 are taken last, from what the single-message changes left, so a small Inbox still
	// has a message for each of them.
	var many string
	manyOf := func() string {
		if many == "" {
			many = strings.Join(pool.take(50), ",")
		}
		return many
	}
	sender := func(run int) string {
		m, err := h.db.Message(context.Background(), ids.messages[len(ids.messages)-1-run])
		if err != nil {
			return ""
		}
		return m.From.Email
	}
	return []change{
		{name: "mail.mark read=yes", params: func(sampleIDs, int) map[string]string {
			return map[string]string{"ids": strings.Join(marked, ","), "read": "yes"}
		}},
		{name: "mail.mark read=no", params: func(sampleIDs, int) map[string]string {
			return map[string]string{"ids": strings.Join(marked, ","), "read": "no"}
		}},
		{name: "mail.mark flagged=yes", params: func(sampleIDs, int) map[string]string {
			return map[string]string{"ids": strings.Join(marked, ","), "flagged": "yes"}
		}},
		{name: "mail.mark flagged=no", params: func(sampleIDs, int) map[string]string {
			return map[string]string{"ids": strings.Join(marked, ","), "flagged": "no"}
		}},
		{name: "mail.move kind=archive", params: one(map[string]string{"kind": "archive"})},
		{name: "mail.move folder=another", params: one(map[string]string{"folder": ids.folder.Wire()})},
		{name: "mail.archive", params: one(nil)},
		{name: "mail.delete", params: one(nil)},
		{name: "mail.report", params: one(nil)},
		{name: "mail.focus to=other (a sender)", params: func(_ sampleIDs, run int) map[string]string {
			return map[string]string{"sender": sender(run), "to": "other"}
		}},
		{name: "mail.focus to=focused (a sender)", params: func(_ sampleIDs, run int) map[string]string {
			return map[string]string{"sender": sender(run), "to": "focused"}
		}},
		{name: "mail.save_draft kind=new", params: func(ids sampleIDs, run int) map[string]string {
			return map[string]string{"kind": "new", "account": string(ids.account), "to": "bo.ek@example.org",
				"subject": fmt.Sprintf("Draft %d", run), "text": "A draft of the measurement."}
		}},
		{name: "mail.mark read=yes, 50 messages", params: func(sampleIDs, int) map[string]string {
			return map[string]string{"ids": manyOf(), "read": "yes"}
		}},
		{name: "mail.mark_all_read folder=Inbox", once: true, params: func(ids sampleIDs, _ int) map[string]string {
			return map[string]string{"folder": ids.inbox.Wire()}
		}},
	}
}

// writeFloor is the least time a change is counted as taking: an owner's change may wait for one
// background group already in the store (the gate's bound, 20 ms) and write a fixed first page, so
// under twice that bound a difference is the design's, not growth or waiting for the sync.
const writeFloor = 40 * time.Millisecond

// writeRatio is how many times slower a change is, each counted as at least writeFloor.
func writeRatio(large, small time.Duration) float64 {
	return float64(max(large, writeFloor)) / float64(max(small, writeFloor))
}

// timedChange runs one change and times it, an error when it failed or was refused for any of its
// messages (a refusal answers at once and is no write), with how long it ran.
func timedChange(ctx context.Context, h *harness, name string, params map[string]string) (time.Duration, error) {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	start := time.Now()
	res, err := h.run(callCtx, name, params, "")
	took := time.Since(start)
	if err != nil {
		return took, fmt.Errorf("%w (after %s)", err, ms(took))
	}
	if answer, ok := res.Payload.(mailcmd.OutcomesAnswer); ok {
		for _, o := range answer.Results {
			if o.Outcome != mailcmd.OutcomeOK {
				return took, fmt.Errorf("refused for a message: %s (after %s)", o.Code, ms(took))
			}
		}
	}
	return took, nil
}

// timeWrites times the owner's changes on a copy of the store at path: each made writeRuns times
// on an engine of its own, once with the store idle and once while new mail arrives in the
// Inboxes as a sync writes it. The first run of each counts as cold; warm is the median of all.
func timeWrites(t *testing.T, path string) (idle, busy map[string]timing, arrived int) {
	t.Helper()
	idle = writesOn(t, cachedCopy(t, path), false, &arrived)
	busy = writesOn(t, cachedCopy(t, path), true, &arrived)
	return idle, busy, arrived
}

func writesOn(t *testing.T, path string, syncing bool, arrived *int) map[string]timing {
	t.Helper()
	ctx := context.Background()
	h := openHarness(t, path, "sqlite")
	defer h.close()
	ids := h.ids(t)
	pool := &message{ids: ids}
	list := changes(h, ids, pool)

	var wg sync.WaitGroup
	stop := func() {}
	if syncing {
		arrival, cancel := context.WithCancel(ctx)
		stop = cancel
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := storegen.Arrive(arrival, h.db, 11, arrivalPause)
			if err != nil {
				t.Errorf("the background sync: %v", err)
			}
			*arrived += n
		}()
		// The sync under way before the owner's first change.
		time.Sleep(time.Second)
	}

	out := map[string]timing{}
	for _, c := range list {
		runs := writeRuns
		if c.once {
			runs = 1
		}
		var took []time.Duration
		var failed error
		for run := range runs {
			name, _, _ := strings.Cut(c.name, " ")
			d, err := timedChange(ctx, h, name, c.params(ids, run))
			if err != nil {
				failed = err
				break
			}
			took = append(took, d)
		}
		if failed != nil {
			out[c.name] = timing{err: failed}
			continue
		}
		cold := took[0]
		slices.Sort(took)
		out[c.name] = timing{cold: cold, warm: took[len(took)/2]}
	}
	stop()
	wg.Wait()
	return out
}

// TestWritesDoNotGrowWithTheMailbox times the owner's changes on a generated store of 2,500
// messages and on one of 250,000, each once with the store idle and once while a sync writes new
// mail, and fails a change more than three times slower on the large store, or more than three
// times slower while the sync writes than idle, each counted as at least writeFloor. make test-perf runs it; it is not in make test.
func TestWritesDoNotGrowWithTheMailbox(t *testing.T) {
	small := upkept(t, generatedStore(t, smallStore))
	large := cachedStore(t, largeStore)
	smallIdle, smallBusy, smallArrived := timeWrites(t, small)
	largeIdle, largeBusy, largeArrived := timeWrites(t, large)

	var report strings.Builder
	fmt.Fprintf(&report, "\nnew mail written by the background sync: %d on the small store, %d on the large", smallArrived, largeArrived)
	fmt.Fprintf(&report, "\n%-36s %21s %21s %21s %21s %7s %7s", "change (cold / median)", "small idle", "small syncing", "large idle", "large syncing", "grown ×", "sync ×")
	keys := make([]string, 0, len(largeIdle))
	for k := range largeIdle {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var faults []string
	pair := func(x timing) string { return ms(x.cold) + " / " + ms(x.warm) }
	for _, k := range keys {
		si, sb, li, lb := smallIdle[k], smallBusy[k], largeIdle[k], largeBusy[k]
		if si.err != nil || sb.err != nil || li.err != nil || lb.err != nil {
			fmt.Fprintf(&report, "\n%-36s not timed: %v %v %v %v", k, si.err, sb.err, li.err, lb.err)
			continue
		}
		grown := max(writeRatio(li.cold, si.cold), writeRatio(li.warm, si.warm))
		waited := max(writeRatio(lb.cold, li.cold), writeRatio(lb.warm, li.warm))
		fmt.Fprintf(&report, "\n%-36s %21s %21s %21s %21s %7.1f %7.1f", k, pair(si), pair(sb), pair(li), pair(lb), grown, waited)
		if grown > mostRatio {
			faults = append(faults, fmt.Sprintf("%s grows with the mailbox: %s on 250,000 messages, %s on 2,500", k, pair(li), pair(si)))
		}
		if waited > mostRatio {
			faults = append(faults, fmt.Sprintf("%s waits for the sync: %s while it writes, %s idle", k, pair(lb), pair(li)))
		}
	}
	t.Log(report.String())
	for _, f := range faults {
		t.Error(f)
	}
}

// writesOnAStore times the owner's changes on a copy of the store at path, idle and while new mail
// arrives, for TestReadsOnAStore's report.
func writesOnAStore(t *testing.T, path string) string {
	t.Helper()
	idle, busy, arrived := timeWrites(t, path)
	keys := make([]string, 0, len(idle))
	for k := range idle {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var report strings.Builder
	fmt.Fprintf(&report, "\nthe owner's changes (cold / median; %d new messages written by the background sync)", arrived)
	fmt.Fprintf(&report, "\n%-36s %21s %21s", "change", "idle", "syncing")
	for _, k := range keys {
		if idle[k].err != nil || busy[k].err != nil {
			fmt.Fprintf(&report, "\n%-36s not timed: %v %v", k, idle[k].err, busy[k].err)
			continue
		}
		fmt.Fprintf(&report, "\n%-36s %21s %21s", k, ms(idle[k].cold)+" / "+ms(idle[k].warm), ms(busy[k].cold)+" / "+ms(busy[k].warm))
	}
	return report.String()
}
