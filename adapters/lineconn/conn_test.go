// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package lineconn

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

// TestConnection is a session of the line connection against fake servers on loopback: what an
// endpoint is, TLS and STARTTLS, lines, deadlines, compression and the SASL framing.
func TestConnection(t *testing.T) {
	ca := fakes.NewCA(t)
	read := func(c *Conn) (string, error) {
		b, err := c.ReadLine(1<<10, time.Now().Add(wait.Limit))
		return string(b), err
	}
	if !t.Run("endpoints", func(t *testing.T) {
		e := Endpoint{Host: "imap.example.org", Port: 993, Security: TLS}
		b, err := json.Marshal(e)
		var back Endpoint
		if err != nil || json.Unmarshal(b, &back) != nil || back != e {
			t.Fatalf("%s: %+v %v", b, back, err)
		}
		for host, want := range map[string]bool{"127.0.0.1": true, "::1": true, "[::1]": true, "LocalHost": true, "127.0.0.2": true,
			"LOCALHOST.": true, "127.0.0.1.": false, "127.example.org": false, "example.org": false} {
			if got := (Endpoint{Host: host}).IsLoopback(); got != want {
				t.Errorf("%s loopback: %v", host, got)
			}
		}
		// A plain connection never goes to a remote host, nor to an address with a final dot (a name
		// DNS is asked for); localhost. is dialled as localhost.
		for _, host := range []string{"mail.example.org", "127.0.0.1.", "[::1]."} {
			if _, err := Open(wait.Context(t), Endpoint{Host: host, Port: 143, Security: PlainLoopbackOnly}, Options{}); !errors.Is(err, ErrPlainRefused) {
				t.Errorf("%s: %v", host, err)
			}
		}
		if got := (Endpoint{Host: "LocalHost."}).dialHost(); got != "LocalHost" {
			t.Errorf("dialled %q", got)
		}
	}) {
		return
	}

	if !t.Run("TLS refuses what it cannot trust", func(t *testing.T) {
		c := open(t, fakes.Listen(t, fakes.Options{TLS: ca.ServerConfig(t)}, echo), TLS, Options{RootCAs: ca.Pool()})
		_ = c.Write([]byte("hi\r\n"))
		if got, err := read(c); err != nil || got != "> hi" {
			t.Fatalf("trusted: %q %v", got, err)
		}
		for name, c := range map[string]struct {
			cfg func() *fakes.Listener
			o   Options
		}{
			"untrusted": {func() *fakes.Listener { return fakes.Listen(t, fakes.Options{TLS: ca.ServerConfig(t)}, echo) }, Options{}},
			"another host": {func() *fakes.Listener {
				return fakes.Listen(t, fakes.Options{TLS: ca.ServerConfig(t, "example.org")}, echo)
			}, Options{RootCAs: ca.Pool()}},
			"expired": {func() *fakes.Listener { return fakes.Listen(t, fakes.Options{TLS: ca.ExpiredConfig(t)}, echo) }, Options{RootCAs: ca.Pool()}},
		} {
			l := c.cfg()
			if conn, err := Open(wait.Context(t), Endpoint{Host: l.Host(), Port: l.Port(), Security: TLS}, c.o); err == nil {
				_ = conn.Close()
				t.Errorf("%s: not refused", name)
			}
		}
	}) {
		return
	}

	if !t.Run("STARTTLS", func(t *testing.T) {
		cfg := ca.ServerConfig(t)
		l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			if line, _ := c.ReadLine(); line != "STARTTLS" {
				return
			}
			_ = c.WriteLine("OK")
			if c.StartTLS(cfg) == nil {
				echo(c)
			}
		})
		c := open(t, l, StartTLS, Options{RootCAs: ca.Pool()})
		_ = c.Write([]byte("STARTTLS\r\n"))
		if got, _ := read(c); got != "OK" {
			t.Fatalf("got %q", got)
		}
		if err := c.StartTLS(); err != nil {
			t.Fatal(err)
		}
		_ = c.Write([]byte("hi\r\n"))
		if got, err := read(c); err != nil || got != "> hi" {
			t.Fatalf("after the upgrade: %q %v", got, err)
		}

		// Bytes that arrived with the answer are never read as if they came after the handshake.
		injected := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			_, _ = c.ReadLine()
			_ = c.Write([]byte("OK\r\nINJECTED evil\r\n"))
			drain(c)
		})
		c = open(t, injected, StartTLS, Options{RootCAs: ca.Pool()})
		_ = c.Write([]byte("STARTTLS\r\n"))
		if got, _ := read(c); got != "OK" {
			t.Fatalf("got %q", got)
		}
		if err := c.StartTLS(); !errors.Is(err, ErrDataBeforeTLS) {
			t.Fatalf("with bytes unread: %v", err)
		}
		if _, err := read(c); err == nil {
			t.Fatal("the injected line was read after a refused STARTTLS")
		}

		// A write and a close while the handshake waits for the server are safe.
		handshake := newGate()
		l = fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			handshake.wait()
			if c.StartTLS(cfg) == nil {
				drain(c)
			}
		})
		t.Cleanup(handshake.open)
		c = open(t, l, StartTLS, Options{RootCAs: ca.Pool(), Timeout: wait.Limit})
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = c.StartTLS()
		}()
		wait.Until(t, "STARTTLS holds the writes' turn", func() bool {
			if c.wmu.TryLock() {
				c.wmu.Unlock()
				return false
			}
			return true
		})
		wrote := make(chan struct{})
		go func() {
			defer close(wrote)
			_ = c.Write([]byte("x\r\n"))
		}()
		handshake.open()
		wait.Recv(t, "STARTTLS returns", done)
		wait.Recv(t, "the write returns", wrote)
		_ = c.Close()

		// Open ends with its context in the middle of a handshake that never comes.
		accepted := make(chan struct{}, 1)
		silent := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			accepted <- struct{}{}
			drain(c)
		})
		ctx, cancel := context.WithCancel(wait.Context(t))
		defer cancel()
		opened := make(chan error, 1)
		go func() {
			c, err := Open(ctx, Endpoint{Host: silent.Host(), Port: silent.Port(), Security: TLS}, Options{Timeout: 2 * wait.Limit})
			if err == nil {
				_ = c.Close()
			}
			opened <- err
		}()
		wait.Recv(t, "the connection is accepted", accepted)
		cancel()
		if err := wait.Recv(t, "Open returns once its context ends", opened); err == nil {
			t.Fatal("a handshake that never happened succeeded")
		}
	}) {
		return
	}

	if !t.Run("lines", func(t *testing.T) {
		c := open(t, fakes.Listen(t, fakes.Options{}, echo), PlainLoopbackOnly, Options{})
		if err := c.Write([]byte("hello\r\nworld\r\n")); err != nil {
			t.Fatal(err)
		}
		if got, err := read(c); err != nil || got != "> hello" {
			t.Fatalf("got %q %v", got, err)
		}
		b := make([]byte, 3)
		if err := c.ReadFullWithin(b, wait.Limit, time.Time{}); err != nil || string(b) != "> w" {
			t.Fatalf("exact bytes: %q %v", b, err)
		}
		if got, err := read(c); err != nil || got != "orld" {
			t.Fatalf("got %q %v", got, err)
		}
		// An overlong line is refused, and no more than its limit and one read is held.
		_ = c.Write([]byte(strings.Repeat("x", 500) + "\r\n"))
		if _, err := c.ReadLine(64, time.Time{}); !errors.Is(err, ErrLineTooLong) {
			t.Fatalf("overlong: %v", err)
		}
		if len(c.buf) > 65 {
			t.Fatalf("%d bytes held for a limit of 64", len(c.buf))
		}
		_ = c.Close()
		if err := c.Write([]byte("x")); !errors.Is(err, ErrClosed) {
			t.Fatalf("write after close: %v", err)
		}

		// A bare LF ends a line; a stream with no line end stops at the limit; a closed server is
		// told.
		l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			_ = c.Write([]byte("one\ntwo\r\n" + strings.Repeat("y", 300)))
			drain(c)
		})
		c = open(t, l, PlainLoopbackOnly, Options{})
		for _, want := range []string{"one", "two"} {
			if got, err := c.ReadLine(64, time.Time{}); err != nil || string(got) != want {
				t.Fatalf("got %q %v", got, err)
			}
		}
		if _, err := c.ReadLine(64, time.Time{}); !errors.Is(err, ErrLineTooLong) {
			t.Fatalf("no line end: %v", err)
		}
		c = open(t, fakes.Listen(t, fakes.Options{}, func(*fakes.Conn) {}), PlainLoopbackOnly, Options{})
		if _, err := c.ReadLine(64, time.Time{}); !errors.Is(err, ErrClosed) {
			t.Fatalf("closed: %v", err)
		}

		// Two reads at once each get a whole line, one holding its turn with the line begun.
		more := newGate()
		l = fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			_ = c.Write([]byte("abc"))
			more.wait()
			_ = c.Write([]byte("def\r\nghi\r\njkl\r\n"))
			drain(c)
		})
		t.Cleanup(more.open)
		c = open(t, l, PlainLoopbackOnly, Options{})
		var wg sync.WaitGroup
		lines := make([]string, 2)
		for i := range lines {
			wg.Go(func() {
				b, err := c.ReadLine(64, time.Time{})
				if err != nil {
					t.Error(err)
				}
				lines[i] = string(b)
			})
		}
		wait.Until(t, "both reads under way", func() bool { return c.reading.Load() == 2 })
		more.open()
		wait.Returns(t, "both reads return", wg.Wait)
		ok := map[string]bool{"abcdef": true, "ghi": true, "jkl": true}
		if lines[0] == lines[1] || !ok[lines[0]] || !ok[lines[1]] {
			t.Fatalf("got %q", lines)
		}
		if n := c.reading.Load(); n != 0 {
			t.Fatalf("%d reads counted after both returned", n)
		}
	}) {
		return
	}

	if !t.Run("a write goes in pieces, each with its own timeout", func(t *testing.T) {
		// 40 KiB in pieces of 8 KiB, each piece taking 100 ms where one may take 450.
		s := &socket{now: time.Unix(1_000_000, 0), wstep: 100 * time.Millisecond}
		c := onSocket(s, Options{Timeout: 450 * time.Millisecond, Piece: 8 << 10})
		if err := c.Write(make([]byte, 40<<10)); err != nil {
			t.Fatalf("after %d pieces: %v", s.writes, err)
		}
		if s.writes != 5 || s.writeDeadline != 5 || s.biggest != 8<<10 {
			t.Fatalf("%d pieces (largest %d), %d deadlines", s.writes, s.biggest, s.writeDeadline)
		}
		// A piece that outlasts its timeout fails the write.
		s = &socket{now: time.Unix(1_000_000, 0), wstep: time.Second}
		if err := onSocket(s, Options{Timeout: 450 * time.Millisecond, Piece: 8 << 10}).Write(make([]byte, 40<<10)); !errors.Is(err, ErrTimeout) {
			t.Fatalf("a slow piece: %v", err)
		}
	}) {
		return
	}

	if !t.Run("deadlines", func(t *testing.T) {
		start := time.Unix(1_000_000, 0)
		// A deadline bounds the whole line: a server that drips a byte each 50 ms, never long enough
		// for a read's own wait, is given up at the deadline.
		s := &socket{now: start, step: 50 * time.Millisecond, data: []byte(strings.Repeat("x", 100))}
		if _, err := onSocket(s, Options{}).ReadLine(1<<10, start.Add(300*time.Millisecond)); !errors.Is(err, ErrTimeout) {
			t.Fatalf("a drip: %v", err)
		}
		if took := s.now.Sub(start); took != 300*time.Millisecond {
			t.Fatalf("took %v, want the deadline", took)
		}
		// With a wait per piece and a deadline, whichever comes first ends it.
		s = &socket{now: start, step: 50 * time.Millisecond, data: []byte(strings.Repeat("x", 100))}
		if _, err := onSocket(s, Options{}).ReadLineWithin(1<<10, time.Second, start.Add(200*time.Millisecond)); !errors.Is(err, ErrTimeout) || s.now.Sub(start) != 200*time.Millisecond {
			t.Fatalf("the deadline first: %v after %v", err, s.now.Sub(start))
		}
		s = &socket{now: start, step: time.Second, data: []byte(strings.Repeat("x", 100))}
		if err := onSocket(s, Options{}).ReadFullWithin(make([]byte, 5), 200*time.Millisecond, start.Add(time.Minute)); !errors.Is(err, ErrTimeout) || s.now.Sub(start) != 200*time.Millisecond {
			t.Fatalf("the read's wait first: %v after %v", err, s.now.Sub(start))
		}

		// A read under way is counted from its call; RunOut ends a read's own wait and not a
		// deadline.
		later := newGate()
		l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			later.wait()
			_ = c.WriteLine("one")
			drain(c)
		})
		t.Cleanup(later.open)
		runOut := make(chan struct{})
		c := open(t, l, PlainLoopbackOnly, Options{Timeout: 2 * wait.Limit, RunOut: runOut})
		ended := make(chan error, 1)
		go func() {
			_, err := c.ReadLine(1<<10, time.Time{})
			ended <- err
		}()
		wait.Until(t, "the read is counted", func() bool { return c.reading.Load() == 1 })
		close(runOut)
		if err := wait.Recv(t, "the read runs out", ended); !errors.Is(err, ErrTimeout) {
			t.Fatalf("a read with its own wait: %v", err)
		}
		later.open()
		if got, err := read(c); err != nil || got != "one" {
			t.Fatalf("a read by a deadline: %q %v", got, err)
		}
	}) {
		return
	}

	if !t.Run("compression", func(t *testing.T) {
		l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			_, _ = c.ReadLine()
			_ = c.WriteLine("OK")
			if c.Compress(nil, nil) != nil {
				return
			}
			line, _ := c.ReadLine()
			_ = c.WriteLine("> " + line)
			_ = c.WriteLine(strings.Repeat("x", 300))
		})
		c := open(t, l, PlainLoopbackOnly, Options{})
		_ = c.Write([]byte("COMPRESS\r\n"))
		if got, _ := read(c); got != "OK" {
			t.Fatalf("got %q", got)
		}
		if err := c.Compress(); err != nil {
			t.Fatal(err)
		}
		_ = c.Write([]byte("hello\r\n"))
		if got, err := read(c); err != nil || got != "> hello" {
			t.Fatalf("both ways: %q %v", got, err)
		}
		if _, err := c.ReadLine(64, time.Now().Add(wait.Limit)); !errors.Is(err, ErrLineTooLong) {
			t.Fatalf("the limit counts inflated bytes: %v", err)
		}

		// Bytes that arrived before it are refused.
		injected := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			_, _ = c.ReadLine()
			_ = c.Write([]byte("OK\r\nINJECTED evil\r\n"))
			drain(c)
		})
		c = open(t, injected, PlainLoopbackOnly, Options{})
		_ = c.Write([]byte("COMPRESS\r\n"))
		if got, _ := read(c); got != "OK" {
			t.Fatalf("got %q", got)
		}
		if err := c.Compress(); !errors.Is(err, ErrDataBeforeCompress) {
			t.Fatalf("with bytes unread: %v", err)
		}
		if _, err := c.ReadLine(1<<10, time.Time{}); err == nil {
			t.Fatal("a line read after a refused COMPRESS")
		}

		// What came with the OK is the start of the compressed stream, and is inflated.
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
		l = fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			_, _ = c.ReadLine()
			_ = c.Write(append([]byte("OK\r\n"), first...))
			compressed.wait()
			_ = c.Write(second)
			drain(c)
		})
		t.Cleanup(compressed.open)
		c = open(t, l, PlainLoopbackOnly, Options{})
		_ = c.Write([]byte("COMPRESS\r\n"))
		if got, _ := read(c); got != "OK" {
			t.Fatalf("got %q", got)
		}
		if err := c.Compress(); err != nil {
			t.Fatalf("with the stream begun: %v", err)
		}
		compressed.open()
		for _, want := range []string{"* first", "* second"} {
			if got, err := read(c); err != nil || got != want {
				t.Fatalf("got %q %v, want %q", got, err, want)
			}
		}
	}) {
		return
	}

	t.Run("framing", func(t *testing.T) {
		got, ok := XOAuth2("a@example.org", model.NewSecret("t"))
		want := base64.StdEncoding.EncodeToString([]byte("user=a@example.org\x01auth=Bearer t\x01\x01"))
		if !ok || got.Reveal() != want || fmt.Sprint(got) == want {
			t.Fatalf("XOAUTH2: %q %v", got, ok)
		}
		for _, bad := range []string{"", "t\r", "t\x01x", "t\x7f"} {
			if _, ok := XOAuth2("a@example.org", model.NewSecret(bad)); ok {
				t.Errorf("token %q accepted", bad)
			}
		}
		if got, ok := XOAuth2("a@exa\x01mple.org\r", model.NewSecret("t")); !ok || got.Reveal() != want {
			t.Errorf("controls kept in the user: %q", got)
		}
		bearer := func(user, host, token string) (string, bool) {
			s, ok := OAuthBearer(user, host, 993, model.NewSecret(token))
			raw, _ := base64.StdEncoding.DecodeString(s.Reveal())
			return string(raw), ok
		}
		for user, want := range map[string]string{
			"jo":    "n,a=jo,\x01host=mail.example.org\x01port=993\x01auth=Bearer t\x01\x01",
			"":      "n,,\x01host=mail.example.org\x01port=993\x01auth=Bearer t\x01\x01",
			"a,b=c": "n,a=a=2Cb=3Dc,\x01host=mail.example.org\x01port=993\x01auth=Bearer t\x01\x01",
		} {
			if got, ok := bearer(user, "mail.example.org", "t"); !ok || got != want {
				t.Errorf("OAUTHBEARER for %q: %q", user, got)
			}
		}
		for _, c := range [][3]string{{"jo", "h", ""}, {"jo", "h", "t\r\nA1 LOGOUT"}, {"jo", "h\x01auth=Bearer x", "t"}, {"jo\x00", "h", "t"}} {
			if _, ok := bearer(c[0], c[1], c[2]); ok {
				t.Errorf("%q not refused", c)
			}
		}
		checkOAuthBearer(t, "a,b=c", "h\x01", 0, "t\r\n")
		if got := Clean("a\r\nb\x00c\nd\re"); got != "abcde" {
			t.Errorf("Clean: %q", got)
		}
	})
}
