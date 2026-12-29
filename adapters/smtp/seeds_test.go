// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
)

// The seeds and checks of the fuzz tests of this package: replies with a code that is no number,
// answers to an AUTH and an RCPT, and addresses that try to break out of their path.
var (
	trickyReplies = []string{"250-a\r\n250-b\r\n250 c\r\n", "2x0 x\r\n",
		// A send in more than one transaction: recipients past the server's limit answered 452 (or
		// the older 552), the message taken, RSET, and the rest.
		"250 ok\r\n250 ok\r\n452 4.5.3 Too many recipients\r\n354 go\r\n250 queued\r\n250 ok\r\n250 ok\r\n250 ok\r\n354 go\r\n250 queued\r\n",
		"250 ok\r\n250 ok\r\n552-5.5.3 Too many\r\n552 recipients\r\n354 go\r\n250 queued\r\n250 reset\r\n451 4.3.0 later\r\n",
		"250 ok\r\n452 4.5.3 Too many recipients\r\n221 bye\r\n"}
	trickyPathAddresses = []string{`"a b"@example.org`, "\"a\r\n<b>\\\"\"@example.org", ` "c\"d" @ <example.org>`}

	trickyAuthReplies = []string{
		"535 5.7.8 nope\r\n", "534 5.7.9 weak\r\n", "538 5.7.11 encrypt\r\n", "454 4.7.0 later\r\n",
		"421 bye\r\n", "504 5.5.4 what\r\n", "999 x\r\n", "235-2.7.0 ok\r\n235 ok\r\n", "4\r\n",
	}

	trickyRecipientReplies = []string{
		"452 4.5.3 Too many recipients\r\n", "552 5.5.3 Too many\r\n", "552 5.2.2 Mailbox full\r\n", "452 4.2.2 Full\r\n",
		"452 Too many\r\n", "552-5.5.3 Too many\r\n552 recipients\r\n", "552 5.5.30 x\r\n", "452 4.5.3.1 x\r\n", "250 ok\r\n",
		"552 5.5.3\r\n", "552 .5.3 x\r\n",
	}
)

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

// checkAuthReply reads an AUTH's reply from b: the failure keeps none of the server's words, only
// 535 and 534 (or any reply refusing a token's error challenge) refuse the credential, a 4xx is
// never a refusal, and any other reply is the account's setup, never the message's rejection.
func checkAuthReply(t *testing.T, b []byte) {
	rep, err := readReply(&bufReader{bytes.NewReader(b)})
	if err != nil {
		return
	}
	for _, refused := range []bool{false, true} {
		var e *Error
		if !errors.As(authAnswer(rep, refused), &e) || e.Text != "" || e.Code != rep.code {
			t.Fatalf("%q: %v", b, e)
		}
		credential := rep.code == 535 || rep.code == 534 || refused && rep.code != 538 && (rep.code < 400 || rep.code > 499)
		if (e.Kind == KindAuthenticationFailed) != credential || e.Kind == KindRejected {
			t.Fatalf("%q (token %v): kind %d", b, refused, e.Kind)
		}
	}
}

// checkRecipientReply reads an RCPT's reply from b: it says too many recipients only for a 452 or
// 552 with no enhanced status or one whose subject and detail are 5.3.
func checkRecipientReply(t *testing.T, b []byte) {
	rep, err := readReply(&bufReader{bytes.NewReader(b)})
	if err != nil {
		return
	}
	status := enhancedStatus(rep)
	want := (rep.code == 452 || rep.code == 552) && (status == "" || strings.HasSuffix(status, ".5.3") && strings.Count(status, ".") == 2)
	if got := tooManyRecipients(rep); got != want {
		t.Fatalf("%q (status %q): too many %v", b, status, got)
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
