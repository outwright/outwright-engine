// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"bytes"
	"compress/flate"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// After Compress, lines go deflated both ways, and a line read keeps its limit on the inflated
// bytes.
func TestCompressBothWays(t *testing.T) {
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		_, _ = c.ReadLine()
		_ = c.WriteLine("OK")
		if c.Compress(nil, nil) != nil {
			return
		}
		line, _ := c.ReadLine()
		_ = c.WriteLine("> " + line)
		_ = c.WriteLine(strings.Repeat("x", 5000))
	})
	c := open(t, l, PlainLoopbackOnly, Options{})
	_ = c.Write([]byte("COMPRESS\r\n"))
	if got, _ := c.ReadLine(1<<20, time.Now().Add(wait.Limit)); string(got) != "OK" {
		t.Fatalf("got %q", got)
	}
	if err := c.Compress(); err != nil {
		t.Fatal(err)
	}
	if err := c.Write([]byte("hello\r\n")); err != nil {
		t.Fatal(err)
	}
	if got, err := c.ReadLine(1<<20, time.Now().Add(wait.Limit)); err != nil || string(got) != "> hello" {
		t.Fatalf("got %q %v", got, err)
	}
	if _, err := c.ReadLine(1000, time.Now().Add(wait.Limit)); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("a long inflated line: %v", err)
	}
}

func TestCompressRefusesBytesThatArrivedBeforeIt(t *testing.T) {
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		_, _ = c.ReadLine()
		_ = c.Write([]byte("OK\r\nINJECTED evil\r\n"))
		drain(c)
	})
	c := open(t, l, PlainLoopbackOnly, Options{})
	_ = c.Write([]byte("COMPRESS\r\n"))
	if got, _ := c.ReadLine(1<<20, time.Now().Add(wait.Limit)); string(got) != "OK" {
		t.Fatalf("got %q", got)
	}
	if err := c.Compress(); !errors.Is(err, ErrDataBeforeCompress) {
		t.Fatalf("COMPRESS with bytes from before it unread: %v", err)
	}
	if _, err := c.ReadLine(1<<20, time.Time{}); err == nil {
		t.Fatal("a line read after a refused COMPRESS")
	}
}

// What the server sent after the COMPRESS command's OK, read already with it, is the start of the
// compressed stream (RFC 4978 › 3: the server compresses from right after the OK): it is inflated,
// as what follows it on the same stream.
func TestCompressInflatesWhatCameWithTheOK(t *testing.T) {
	var stream bytes.Buffer
	w, err := flate.NewWriter(&stream, flate.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("* first\r\n"))
	_ = w.Flush()
	first := bytes.Clone(stream.Bytes())
	stream.Reset()
	_, _ = w.Write([]byte("* second\r\n"))
	_ = w.Flush()
	second := bytes.Clone(stream.Bytes())
	compressed := newGate()
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		_, _ = c.ReadLine()
		_ = c.Write(append([]byte("OK\r\n"), first...)) // one write: the stream's start rides with the OK
		compressed.wait()
		_ = c.Write(second)
		drain(c)
	})
	t.Cleanup(compressed.open)
	c := open(t, l, PlainLoopbackOnly, Options{})
	_ = c.Write([]byte("COMPRESS\r\n"))
	if got, _ := c.ReadLine(1<<20, time.Now().Add(wait.Limit)); string(got) != "OK" {
		t.Fatalf("got %q", got)
	}
	if err := c.Compress(); err != nil {
		t.Fatalf("COMPRESS with the compressed stream begun: %v", err)
	}
	compressed.open()
	for _, want := range []string{"* first", "* second"} {
		if got, err := c.ReadLine(1<<20, time.Now().Add(wait.Limit)); err != nil || string(got) != want {
			t.Fatalf("got %q %v, want %q", got, err, want)
		}
	}
}
