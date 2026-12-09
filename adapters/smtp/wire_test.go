// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"bytes"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
)

// A message with dots at line starts, a bare LF and a lone dot line still ends in one closing dot
// line, and no dot line comes before it.
func TestStuffingLeavesOneClosingDotLine(t *testing.T) {
	for _, b := range [][]byte{[]byte(".a\n..b\r\n.\r\nc"), nil, []byte(".\r\n"), []byte("\r\n.\n.")} {
		out := stuffed(b)
		if !bytes.HasSuffix(out, []byte("\r\n.\r\n")) && !bytes.Equal(out, []byte(".\r\n")) {
			t.Fatalf("%q: no closing dot line", b)
		}
		if bytes.Contains(out[:len(out)-3], []byte("\r\n.\r\n")) {
			t.Fatalf("%q: a dot line inside the message", b)
		}
	}
}

// Replies with a code that is no number, and addresses that try to break out of their path with a
// line break or a quote (FuzzReadReply and FuzzPathAddress fuzz from them).
var (
	trickyReplies       = []string{"250-a\r\n250-b\r\n250 c\r\n", "2x0 x\r\n"}
	trickyPathAddresses = []string{`"a b"@example.org`, "\"a\r\n<b>\\\"\"@example.org", ` "c\"d" @ <example.org>`}
)

func TestTrickyRepliesAndAddressesStayInBounds(t *testing.T) {
	for _, s := range trickyReplies {
		checkReplies(t, []byte(s))
	}
	for _, s := range trickyPathAddresses {
		checkPathAddress(t, s)
	}
}

func checkReplies(t *testing.T, b []byte) {
	r := &bufReader{bytes.NewReader(b)}
	for range 20 {
		rep, err := readReply(r)
		if err != nil {
			return
		}
		if len(rep.lines) > maxReplyLines || rep.code < 0 || rep.code > 999 {
			t.Fatalf("reply %+v", rep)
		}
	}
}

func checkPathAddress(t *testing.T, s string) {
	if p := pathAddress(s); bytes.ContainsAny([]byte(p), "\r\n\x00") {
		t.Fatalf("a line break or NUL in %q", p)
	}
}

// bufReader reads reply lines from a buffer, as a connection does.
type bufReader struct{ r *bytes.Reader }

func (b *bufReader) ReadLine(max int, _ time.Time) ([]byte, error) {
	var line []byte
	for {
		c, err := b.r.ReadByte()
		if err != nil {
			return nil, err
		}
		if c == '\n' {
			return bytes.TrimSuffix(line, []byte("\r")), nil
		}
		if len(line) >= max {
			return nil, lineconn.ErrLineTooLong
		}
		line = append(line, c)
	}
}
