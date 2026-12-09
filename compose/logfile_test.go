// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The log is turned over at its size cap: the newest lines in the log, the older ones in at most
// keep older files, every one readable by the owner alone.
func TestTheLogIsRotatedAtItsCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.log")
	const limit, keep = 1000, 3
	w, err := openLog(path, limit, keep)
	if err != nil {
		t.Fatal(err)
	}
	line := append(bytes.Repeat([]byte("x"), 99), '\n')
	for range 100 {
		if _, err := w.Write(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(path + "*")
	if len(matches) != keep+1 {
		t.Errorf("files %v", matches)
	}
	for _, m := range matches {
		info, err := os.Stat(m)
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() > limit {
			t.Errorf("%s is %d octets", m, info.Size())
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s is %v", m, info.Mode().Perm())
		}
	}
	// Opened again, a log already at its cap is turned over before the next line.
	w, err = openLog(path, limit, keep)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Write(line); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() > limit {
		t.Errorf("%v %v", info, err)
	}
}

// A turn-over whose new file cannot be opened (a full disk, a moment's permission) never silences
// the log: the lines go on into the file still open, and once a new file opens they reach it.
func TestLogKeepsWritingAfterFailedRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.log")
	const limit, keep = 100, 2
	w, err := openLog(path, limit, keep)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	line := append(bytes.Repeat([]byte("x"), 59), '\n')
	if _, err := w.Write(line); err != nil {
		t.Fatal(err)
	}
	fails := 1
	w.openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
		if fails > 0 {
			fails--
			return nil, os.ErrPermission
		}
		return os.OpenFile(name, flag, perm)
	}
	// The turn-over fails here: the line is not lost.
	_, _ = w.Write(line)
	last := append(bytes.Repeat([]byte("y"), 59), '\n')
	if _, err := w.Write(last); err != nil {
		t.Fatalf("a write after a failed turn-over: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, last) {
		t.Errorf("the new log holds %q, want only the last line", got)
	}
	if old, err := os.ReadFile(path + ".1"); err != nil || !bytes.Contains(old, line) {
		t.Errorf("the older log: %q %v", old, err)
	}
}
