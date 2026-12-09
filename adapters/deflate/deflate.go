// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package deflate is a connection compressed both ways with raw DEFLATE (RFC 1951), as IMAP's
// COMPRESS=DEFLATE (RFC 4978) has it: each write is flushed at once (a sync flush), so what is
// written reaches the other side whole and nothing waits for more.
package deflate

import (
	"bytes"
	"compress/flate"
	"io"
	"net"
	"sync"
)

// Conn is nc with everything read inflated and everything written deflated. Its deadlines are
// nc's; a read that fails (a timeout included) leaves the stream broken for good, as the
// decompressor keeps its error, so a failed read ends the connection.
type Conn struct {
	net.Conn
	r   io.Reader
	wmu sync.Mutex
	w   *flate.Writer
}

// Wrap is nc compressed both ways from here on.
func Wrap(nc net.Conn) *Conn { return WrapAfter(nc, nil) }

// WrapAfter is Wrap for a stream whose first compressed bytes were read already (read is what was
// read of it, inflated first).
func WrapAfter(nc net.Conn, read []byte) *Conn {
	// flate.DefaultCompression never fails to make a writer.
	w, err := flate.NewWriter(nc, flate.DefaultCompression)
	if err != nil {
		w, _ = flate.NewWriter(nc, flate.BestSpeed)
	}
	var in io.Reader = nc
	if len(read) > 0 {
		in = io.MultiReader(bytes.NewReader(bytes.Clone(read)), nc)
	}
	return &Conn{Conn: nc, r: flate.NewReader(in), w: w}
}

// Read reads inflated bytes.
func (c *Conn) Read(b []byte) (int, error) { return c.r.Read(b) }

// Write deflates b and flushes it to the connection.
func (c *Conn) Write(b []byte) (int, error) {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.w == nil {
		return 0, net.ErrClosed
	}
	n, err := c.w.Write(b)
	if err != nil {
		return n, err
	}
	return n, c.w.Flush()
}

// Close closes the connection; a read under way fails. The decompressor is left as it is: it is
// read on the reading goroutine only.
func (c *Conn) Close() error { return c.Conn.Close() }
