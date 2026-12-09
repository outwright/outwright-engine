// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build perf

package compose

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/compose/storegen"
	"github.com/outwright/outwright-engine/store"
)

// The stores timed: a small one and one a hundred times its size, the same in every other way.
var (
	smallStore = storegen.Options{Seed: 7, Messages: 2_500, Accounts: 3, BodiesShare: 0.3}
	largeStore = storegen.Options{Seed: 7, Messages: 250_000, Accounts: 3, BodiesShare: 0.3}
)

const (
	// mostRatio is how many times slower a read may be on the large store than on the small one.
	mostRatio = 3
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
// median of five), on a generated store of 2,500 messages and on one of 250,000 (kept in
// .build/perf/ between runs), and fails a read that is more than three times slower on the large.
// make test-perf runs it; it is not in make test.
func TestReadsDoNotGrowWithTheMailbox(t *testing.T) {
	small := cachedCopy(t, upkept(t, generatedStore(t, smallStore)))
	large := cachedCopy(t, cachedStore(t, largeStore))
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
		if cold > mostRatio || warm > mostRatio {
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
	if err := db.RunUpkeep(context.Background(), store.UpkeepOptions{}); err != nil {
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

// cachedStore is the store o makes, kept in .build/perf/ under a name made of o, the
// generator's source and the store's schema, so it is made again only when one of them changed.
// Stores of an older name are removed.
func cachedStore(t *testing.T, o storegen.Options) string {
	t.Helper()
	_, here, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("no source path")
	}
	dir := filepath.Join(filepath.Dir(here), "..", "..", ".build", "perf")
	source, err := os.ReadFile(filepath.Join(filepath.Dir(here), "storegen", "generate.go"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.New()
	fmt.Fprintf(sum, "%+v\n%d\n", o, schemaVersion(t))
	sum.Write(source)
	name := hex.EncodeToString(sum.Sum(nil))[:16] + ".db"
	path := filepath.Join(dir, name)
	if _, err := os.Stat(path); err == nil {
		t.Logf("the generated store of %d messages from %s", o.Messages, path)
		return path
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old, _ := filepath.Glob(filepath.Join(dir, "*.db*"))
	for _, f := range old {
		_ = os.Remove(f)
	}
	started := time.Now()
	made := generatedStore(t, o)
	// Upkeep runs to its end here before the store is kept, as it would on the owner's device.
	db, err := store.Open(made)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.RunUpkeep(context.Background(), store.UpkeepOptions{}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := copyFile(made+suffix, path+suffix); err != nil && suffix == "" {
			t.Fatal(err)
		}
	}
	t.Logf("generated %d messages in %s into %s", o.Messages, time.Since(started).Round(time.Second), path)
	return path
}

// schemaVersion is how many migrations a new store has had.
func schemaVersion(t *testing.T) int {
	t.Helper()
	path := filepath.Join(t.TempDir(), "schema.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var v int
	if err := raw.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}
