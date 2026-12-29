// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package managesieve

import (
	"bufio"
	"bytes"
	"io"
	"testing"
	"time"
)

// bytesReader is the lines and counts readResponse reads, over fixed bytes.
type bytesReader struct{ r *bufio.Reader }

func (b *bytesReader) ReadLine(maxBytes int, _ time.Time) ([]byte, error) {
	var line []byte
	for {
		c, err := b.r.ReadByte()
		if err != nil {
			return nil, err
		}
		if c == '\n' {
			return bytes.TrimSuffix(line, []byte("\r")), nil
		}
		if len(line) >= maxBytes {
			return nil, io.ErrShortBuffer
		}
		line = append(line, c)
	}
}

func (b *bytesReader) ReadFullWithin(dst []byte, _ time.Duration, _ time.Time) error {
	_, err := io.ReadFull(b.r, dst)
	return err
}

func FuzzResponse(f *testing.F) {
	f.Add([]byte("\"IMPLEMENTATION\" \"x\"\r\n\"SIEVE\" \"fileinto\"\r\n\"STARTTLS\"\r\nOK\r\n"))
	f.Add([]byte("{5}\r\nhello\r\nOK \"got\"\r\n"))
	f.Add([]byte("{999999999999}\r\n"))
	f.Add([]byte("{2000000}\r\n"))
	f.Add([]byte("NO (QUOTA/MAXSIZE) {3}\r\nabc\r\n"))
	f.Add([]byte("\"a\\\"b\" ACTIVE\r\n\"c\"\r\nBYE \"x\"\r\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		r := &bytesReader{bufio.NewReader(bytes.NewReader(b))}
		for range 20 {
			resp, err := readResponse(r)
			if err != nil {
				return
			}
			if len(resp.data) > maxDataLines || len(resp.text) > maxText {
				t.Fatalf("an unbounded response: %d lines, %d bytes of text", len(resp.data), len(resp.text))
			}
			for _, d := range resp.data {
				for _, tok := range d {
					if len(tok.s) > maxLiteral {
						t.Fatalf("a token of %d bytes", len(tok.s))
					}
				}
			}
		}
	})
}
