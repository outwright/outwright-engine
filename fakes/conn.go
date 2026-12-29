// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fakes

import (
	"bufio"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/outwright/outwright-engine/adapters/deflate"
)

// Conn is the server side of one fake connection, read by lines.
type Conn struct {
	nc net.Conn
	r  *bufio.Reader
	// compressed is a connection under COMPRESS: Gone cannot look at it without breaking it.
	compressed bool
}

func newConn(nc net.Conn) *Conn { return &Conn{nc: nc, r: bufio.NewReader(nc)} }

// ReadLine reads one line without its CR LF.
func (c *Conn) ReadLine() (string, error) {
	line, err := c.r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// WriteLine writes s and CR LF.
func (c *Conn) WriteLine(s string) error { return c.Write([]byte(s + "\r\n")) }

// Write writes raw bytes, for tests that send what a hostile server would.
func (c *Conn) Write(b []byte) error {
	_, err := c.nc.Write(b)
	return err
}

// StartTLS is the server side of a STARTTLS handshake. It refuses when the client sent bytes
// after its STARTTLS line that were not read, as a careful server does.
func (c *Conn) StartTLS(cfg *tls.Config) error {
	if c.r.Buffered() > 0 {
		return errors.New("fakes: data arrived before the handshake")
	}
	tc := tls.Server(c.nc, cfg)
	if err := tc.Handshake(); err != nil {
		return err
	}
	c.nc, c.r = tc, bufio.NewReader(tc)
	return nil
}

// Compress is the server side of COMPRESS=DEFLATE (RFC 4978): everything after is deflated both
// ways. It refuses when the client sent bytes after its COMPRESS line that were not read. in and
// out, when not nil, count the compressed bytes read and written.
func (c *Conn) Compress(in, out *atomic.Int64) error {
	if c.r.Buffered() > 0 {
		return errors.New("fakes: data arrived before compression")
	}
	dc := deflate.Wrap(&counted{Conn: c.nc, in: in, out: out})
	c.nc, c.r, c.compressed = dc, bufio.NewReader(dc), true
	return nil
}

// Gone is whether the client has closed its end: a look at what it sent that takes nothing (what
// it sent stays to be read), for a hold to stop waiting on a client that left. Only while nothing
// else reads the connection; a compressed one is never gone (a look would break its stream).
func (c *Conn) Gone() bool {
	if c.compressed || c.r.Buffered() > 0 {
		return false
	}
	if err := c.nc.SetReadDeadline(time.Now()); err != nil {
		return false
	}
	_, err := c.r.Peek(1)
	_ = c.nc.SetReadDeadline(time.Time{})
	return err != nil && !errors.Is(err, os.ErrDeadlineExceeded)
}

// counted is a connection counting the bytes it carries.
type counted struct {
	net.Conn
	in, out *atomic.Int64
}

func (c *counted) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if c.in != nil {
		c.in.Add(int64(n))
	}
	return n, err
}

func (c *counted) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if c.out != nil {
		c.out.Add(int64(n))
	}
	return n, err
}

// Close closes the connection.
func (c *Conn) Close() error { return c.nc.Close() }

// ReadFull reads exactly n bytes.
func (c *Conn) ReadFull(n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := io.ReadFull(c.r, b)
	return b, err
}
