// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build perf

package compose

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/compose/storegen"
	"github.com/outwright/outwright-engine/store"
)

// smallStore is the generated mailbox of the timed suite of the user's actions (SmallPerfStore). The
// tests of growth use the ready-made ones (readyStore), one mailbox at two sizes.
var smallStore = storegen.Options{Seed: 7, Messages: 2_500, Accounts: 3, BodiesShare: 0.3}

const (
	// mostRatio is how many times slower a read may be on the large store than on the small one.
	mostRatio = 3
	// mostSearch is how long a search of the mail (mail.search) may take on the large store: its
	// figures on the small one are below a millisecond, so a ratio says little of what the owner
	// sees, and a ceiling still catches it growing.
	mostSearch = 60 * time.Millisecond
	// floor is the least time a read is counted as taking, so the noise of a read that takes
	// almost nothing on both stores is not taken for growth.
	floor = 5 * time.Millisecond
	// warmRuns is how many warm runs a read's median is taken of.
	warmRuns = 5
)

// timing is one read's times on one store.
type timing struct {
	cold, warm time.Duration
	err        error
}

// TestReadsDoNotGrowWithTheMailbox times every read command, cold (a fresh engine) and warm (the
// median of five), on the ready-made mailbox at 2,500 messages and at 250,000
// (readyStore), and fails a read that is more than three times slower on the large,
// or a search of the mail that takes over mostSearch there.
// make test-perf runs it; it is not in make test.
func TestReadsDoNotGrowWithTheMailbox(t *testing.T) {
	small := cachedCopy(t, readyStore(t, readySmall))
	large := cachedCopy(t, readyStore(t, readyLarge))
	smallTimes := timeReads(t, small)
	largeTimes := timeReads(t, large)

	keys := make([]string, 0, len(largeTimes))
	for k := range largeTimes {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var report strings.Builder
	fmt.Fprintf(&report, "\n%-60s %10s %10s %10s %10s %7s %7s", "read", "small cold", "small warm", "large cold", "large warm", "cold ×", "warm ×")
	var grown []string
	for _, k := range keys {
		s, l := smallTimes[k], largeTimes[k]
		if s.err != nil || l.err != nil {
			fmt.Fprintf(&report, "\n%-60s not timed: %v %v", k, s.err, l.err)
			continue
		}
		cold, warm := ratio(l.cold, s.cold), ratio(l.warm, s.warm)
		fmt.Fprintf(&report, "\n%-60s %10s %10s %10s %10s %7.1f %7.1f", k, ms(s.cold), ms(s.warm), ms(l.cold), ms(l.warm), cold, warm)
		if strings.HasPrefix(k, "mail.search ") || k == "mail.search" {
			if l.cold > mostSearch || l.warm > mostSearch {
				grown = append(grown, k)
			}
		} else if cold > mostRatio || warm > mostRatio {
			grown = append(grown, k)
		}
	}
	t.Log(report.String())
	for _, k := range grown {
		t.Errorf("%s grows with the mailbox: %s cold and %s warm on 250,000 messages, %s and %s on 2,500",
			k, ms(largeTimes[k].cold), ms(largeTimes[k].warm), ms(smallTimes[k].cold), ms(smallTimes[k].warm))
	}
}

// TestReadsOnAStore times every read command, cold and warm, on a copy of the store PERF_STORE
// names (make test-perf PERF_STORE=<path>): the figures of a real mailbox, nothing judged.
func TestReadsOnAStore(t *testing.T) {
	path := os.Getenv("PERF_STORE")
	if path == "" {
		t.Skip("PERF_STORE names no store")
	}
	kept := upkept(t, cachedCopy(t, path))
	times := timeReads(t, kept)
	keys := make([]string, 0, len(times))
	for k := range times {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var report strings.Builder
	fmt.Fprintf(&report, "\n%-60s %10s %10s", "read", "cold", "warm")
	for _, k := range keys {
		if times[k].err != nil {
			fmt.Fprintf(&report, "\n%-60s not timed: %v", k, times[k].err)
			continue
		}
		fmt.Fprintf(&report, "\n%-60s %10s %10s", k, ms(times[k].cold), ms(times[k].warm))
	}
	t.Log(report.String())
	t.Log(writesOnAStore(t, kept))
}

// upkept runs the store's upkeep at path to its end, as the owner's device does after an update,
// so what is timed is the store as it stands once the upkeep is done; it notes how long that took.
func upkept(t *testing.T, path string) string {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := db.RunUpkeep(context.Background(), upkeepOptions()); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	t.Logf("upkeep of %s took %s", filepath.Base(path), time.Since(started).Round(time.Millisecond))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// cachedCopy is copyStore's copy of the store at path, written out and read through once, so the
// system holds it in its file cache as it holds a store in use: what is timed after is the engine,
// not the disk catching up with a copy of gigabytes just written (the first read of a page of it
// from the disk, or a commit waiting behind the copy's own writes).
func cachedCopy(t *testing.T, path string) string {
	t.Helper()
	copied := copyStore(t, path)
	for _, suffix := range []string{"", "-wal"} {
		f, err := os.OpenFile(copied+suffix, os.O_RDWR, 0)
		if errors.Is(err, os.ErrNotExist) && suffix != "" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		err = f.Sync()
		if err == nil {
			_, err = io.Copy(io.Discard, f)
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return copied
}

func ratio(large, small time.Duration) float64 {
	return float64(max(large, floor)) / float64(max(small, floor))
}

func ms(d time.Duration) string { return fmt.Sprintf("%.1f ms", float64(d)/float64(time.Millisecond)) }

// timeReads times each read command's calls on the store at path, by the call's description.
func timeReads(t *testing.T, path string) map[string]timing {
	t.Helper()
	ctx := context.Background()
	h := openHarness(t, path, "sqlite")
	ids := h.ids(t)
	h.withAttachedMessage(t, &ids)
	names := h.readCommands()
	h.close()

	out := map[string]timing{}
	for _, name := range names {
		probe := openHarness(t, path, "sqlite")
		calls, why := probe.calls(name, ids)
		probe.close()
		if why != "" {
			continue
		}
		for _, params := range oneAtATime(calls) {
			key := describe(name, params)
			// Cold: a fresh engine, its connections new.
			cold := openHarness(t, path, "sqlite")
			took, err := timed(ctx, cold, name, params)
			if err != nil {
				cold.close()
				out[key] = timing{err: err}
				continue
			}
			runs := make([]time.Duration, 0, warmRuns)
			for range warmRuns {
				d, err := timed(ctx, cold, name, params)
				if err != nil {
					break
				}
				runs = append(runs, d)
			}
			cold.close()
			slices.Sort(runs)
			warm := took
			if len(runs) > 0 {
				warm = runs[len(runs)/2]
			}
			out[key] = timing{cold: took, warm: warm}
		}
	}
	return out
}

func timed(ctx context.Context, h *harness, name string, params map[string]string) (time.Duration, error) {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	start := time.Now()
	_, err := h.run(callCtx, name, params, "")
	return time.Since(start), err
}

// oneAtATime are the calls that differ from the first in one param at most: each choice tried
// once, rather than every combination.
func oneAtATime(calls []map[string]string) []map[string]string {
	if len(calls) == 0 {
		return nil
	}
	base := calls[0]
	out := []map[string]string{base}
	for _, c := range calls[1:] {
		differ := 0
		for k, v := range c {
			if base[k] != v {
				differ++
			}
		}
		for k := range base {
			if _, set := c[k]; !set {
				differ++
			}
		}
		if differ == 1 {
			out = append(out, c)
		}
	}
	return out
}

// describe names a call the same on both stores: its params' choices and words, an id only as
// given.
func describe(name string, params map[string]string) string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := []string{name}
	for _, k := range keys {
		v := params[k]
		if strings.ContainsAny(v, "0123456789,") {
			v = "…"
		}
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, " ")
}

// cachedStore is the store o makes, kept in .build/perf/ under its size, a key made of o and the
// generator's source, and the store's schema. A store of an older schema is migrated, as an
// owner's is, so only a change to o or to the generator makes it again. The stores of its own size
// it replaces are removed once it is in place; one of another size is never touched.
func cachedStore(t *testing.T, o storegen.Options) string {
	t.Helper()
	_, here, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("no source path")
	}
	dir := perfDir(t)
	source, err := os.ReadFile(filepath.Join(filepath.Dir(here), "storegen", "generate.go"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.New()
	fmt.Fprintf(sum, "%+v\n", o)
	sum.Write(source)
	size := fmt.Sprintf("%d-", o.Messages)
	key := size + hex.EncodeToString(sum.Sum(nil))[:16] + "-"
	schema := schemaVersion(t)
	path := filepath.Join(dir, fmt.Sprintf("%s%d.db", key, schema))
	if _, err := os.Stat(path); err == nil {
		t.Logf("the generated store of %d messages from %s", o.Messages, path)
		return path
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	how, made := "copied", olderStore(t, mainPerfDir(t), key, schema)
	if own := olderStore(t, dir, key, schema); own != "" {
		how, made = "migrated", own
	}
	if made == "" {
		how, made = "generated", generatedStore(t, o)
	}
	// Upkeep runs to its end before the store is kept, as it would on the owner's device.
	upkept(t, made)
	old, _ := filepath.Glob(filepath.Join(dir, size+"*"))
	// The store itself last, under its name only once it is whole: a run stopped midway leaves
	// none that looks kept.
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := copyFile(made+suffix, path+suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	if err := copyFile(made, path+".part"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".part", path); err != nil {
		t.Fatal(err)
	}
	for _, f := range old {
		if !strings.HasPrefix(f, path) {
			_ = os.Remove(f)
		}
	}
	t.Logf("%s %d messages in %s into %s", how, o.Messages, time.Since(started).Round(time.Second), path)
	return path
}

// olderStore is a copy of the newest store kept under key with schema or an older one, for the
// engine to migrate; empty when there is none.
func olderStore(t *testing.T, dir, key string, schema int) string {
	t.Helper()
	kept, _ := filepath.Glob(filepath.Join(dir, key+"*.db"))
	newest, from := -1, ""
	for _, f := range kept {
		v, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), key), ".db"))
		if err == nil && v <= schema && v > newest {
			newest, from = v, f
		}
	}
	if from == "" {
		return ""
	}
	return copyStore(t, from)
}
