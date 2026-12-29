// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package deflate

import (
	"bytes"
	"compress/flate"
	"io"
	"net"
	"testing"
)

// readSeeds are FuzzRead's seeds.
func readSeeds(_ testing.TB, add func(b []byte)) {
	add([]byte{0x00, 0x00, 0xff, 0xff})
	add([]byte("not deflate at all"))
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

// TestDeflate is a compressed connection between two ends of a pipe.
func TestDeflate(t *testing.T) {
	a, b := net.Pipe()
	ca, cb := Wrap(a), Wrap(b)
	t.Cleanup(func() { _ = ca.Close(); _ = cb.Close() })
	if !t.Run("what one side writes the other reads, each write whole at once", func(t *testing.T) {
		line := bytes.Repeat([]byte("the same again "), 20)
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
	}) {
		return
	}
	if !t.Run("what was read before the wrap is inflated first", func(t *testing.T) {
		var stream bytes.Buffer
		w, err := flate.NewWriter(&stream, flate.DefaultCompression)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("early "))
		_ = w.Flush()
		early := bytes.Clone(stream.Bytes())
		stream.Reset()
		_, _ = w.Write([]byte("later"))
		_ = w.Flush()
		later := bytes.Clone(stream.Bytes())
		x, y := net.Pipe()
		c := WrapAfter(x, early)
		t.Cleanup(func() { _ = c.Close(); _ = y.Close() })
		go func() { _, _ = y.Write(later) }()
		got := make([]byte, len("early later"))
		if _, err := io.ReadFull(c, got); err != nil || string(got) != "early later" {
			t.Fatalf("read %q, %v", got, err)
		}
	}) {
		return
	}
	t.Run("bytes that are no deflate fail the read, and a write after close fails", func(t *testing.T) {
		readSeeds(t, func(b []byte) { checkRead(t, b) })
		x, y := net.Pipe()
		c := Wrap(x)
		go func() { _, _ = y.Write([]byte("not deflate at all")); _ = y.Close() }()
		if _, err := io.ReadAll(c); err == nil {
			t.Error("garbage was read as deflate")
		}
		if _, err := c.Write([]byte("x")); err == nil {
			t.Error("a write to a closed pipe")
		}
	})
}
