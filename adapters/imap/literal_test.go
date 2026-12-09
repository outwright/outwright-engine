// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"bytes"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// wireReader is a server's response as a connection gives it: its lines, then its literal's bytes
// copied out of what was received, as lineconn's reads do.
type wireReader struct {
	lines   [][]byte
	literal []byte
}

func (r *wireReader) ReadLineWithin(int, time.Duration, time.Time) ([]byte, error) {
	line := r.lines[0]
	r.lines = r.lines[1:]
	return line, nil
}

func (r *wireReader) ReadFullWithin(dst []byte, _ time.Duration, _ time.Time) error {
	copy(dst, r.literal)
	return nil
}

// A large literal (a message's body) is read into the response once: the response holds it in one
// allocation of its size, not a copy grown piece by piece and copied again.
func TestLiteralReadOnce(t *testing.T) {
	const n = 64 << 20
	literal := bytes.Repeat([]byte("x"), n)
	r := &wireReader{lines: [][]byte{[]byte("* 1 FETCH (UID 7 BODY[] {" + strconv.Itoa(n) + "}"), []byte(")")}, literal: literal}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	resp, _, err := readResponse(r, time.Second, time.Second, 1<<20)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if resp.kind != respData {
		t.Fatalf("response %+v", resp.kind)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > n+n/4 {
		t.Errorf("a literal of %d MiB allocated %d MiB", n>>20, allocated>>20)
	}
}
