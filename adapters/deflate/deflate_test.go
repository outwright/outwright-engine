// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package deflate

import (
	"bytes"
	"io"
	"net"
	"testing"
)

// What one side writes, the other reads, each write whole at once.
func TestBothWays(t *testing.T) {
	a, b := net.Pipe()
	ca, cb := Wrap(a), Wrap(b)
	defer ca.Close()
	defer cb.Close()
	line := bytes.Repeat([]byte("the same again "), 200)
	go func() { _, _ = ca.Write(line) }()
	got := make([]byte, len(line))
	if _, err := io.ReadFull(cb, got); err != nil || !bytes.Equal(got, line) {
		t.Fatalf("read %d bytes, %v", len(got), err)
	}
	go func() { _, _ = cb.Write([]byte("short")) }()
	back := make([]byte, 5)
	if _, err := io.ReadFull(ca, back); err != nil || string(back) != "short" {
		t.Fatalf("back %q %v", back, err)
	}
}

// readSeeds are FuzzRead's seeds, run as unit cases by TestReadSeeds.
func readSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte{0x00, 0x00, 0xff, 0xff})
	add([]byte("not deflate at all"))
}

func TestReadSeeds(t *testing.T) {
	readSeeds(t, func(b []byte) { checkRead(t, b) })
}

func checkRead(t *testing.T, b []byte) {
	a, c := net.Pipe()
	go func() {
		_, _ = a.Write(b)
		_ = a.Close()
	}()
	r := Wrap(c)
	buf := make([]byte, 1024)
	for range 1000 {
		if _, err := r.Read(buf); err != nil {
			break
		}
	}
	_ = r.Close()
}
