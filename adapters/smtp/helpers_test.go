// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"bufio"
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
)

var message = []byte("From: jk@example.org\r\nTo: a@example.org\r\nSubject: Hi\r\n\r\nHello\r\n")

const token = "synthetic-access-token-1"

func endpoint(s *smtpserver.Server, sec lineconn.Security) lineconn.Endpoint {
	return lineconn.Endpoint{Host: s.Host(), Port: s.Port(), Security: sec}
}

func password(p string) Credential { return Credential{Password: model.NewSecret(p)} }

func bearer(tok string) Credential { return Credential{AccessToken: model.NewSecret(tok)} }

func bearerCredential(tok string) Credential {
	return Credential{AccessToken: model.NewSecret(tok), Bearer: true}
}

func sendTo(s *smtpserver.Server, data []byte, from string, to []string, cred Credential) error {
	return Send(context.Background(), endpoint(s, lineconn.PlainLoopbackOnly), lineconn.Options{}, "jk@example.org", cred, from, to, data)
}

func kind(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return 0
}

// refusal is what a send to a server that greets with the given lines ends in.
func refusal(t *testing.T, greeting []string) error {
	s := smtpserver.Start(t, smtpserver.Options{})
	s.Greet(greeting)
	return sendTo(s, message, "jk@example.org", []string{"a@example.org"}, password("secret"))
}

// receivedOnce is every recipient the server took the message for, failing when one has it twice.
func receivedOnce(t *testing.T, s *smtpserver.Server) []string {
	t.Helper()
	var all []string
	for _, m := range s.Received() {
		for _, to := range m.To {
			if slices.Contains(all, to) {
				t.Fatalf("%s received twice", to)
			}
			all = append(all, to)
		}
	}
	slices.Sort(all)
	return all
}

// script is what a scripted server does: it holds the greeting until greetHold is closed (when
// set), never answers MAIL when stallMail is set, says on gotConn, gotMail and gotData (when set)
// that it has the connection, MAIL or the whole message, waits for hold (when set) before it
// answers the message, and answers it with answer (250 when nil).
type script struct {
	stallMail bool
	gotConn   chan<- struct{}
	greetHold <-chan struct{}
	gotMail   chan<- struct{}
	gotData   chan<- struct{}
	hold      <-chan struct{}
	answer    func(net.Conn)
}

// scripted is a loopback SMTP server that signs anyone in and goes by s. A hold is let go when the
// test ends.
func scripted(t *testing.T, s script) lineconn.Endpoint {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan struct{})
	t.Cleanup(func() { close(ended); _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() })
			go serveScripted(conn, s, ended)
		}
	}()
	at, _ := l.Addr().(*net.TCPAddr)
	return lineconn.Endpoint{Host: "127.0.0.1", Port: uint16(at.Port), Security: lineconn.PlainLoopbackOnly}
}

func serveScripted(conn net.Conn, s script, ended <-chan struct{}) {
	r := bufio.NewReader(conn)
	say := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
	tell := func(ch chan<- struct{}) {
		if ch != nil {
			ch <- struct{}{}
		}
	}
	tell(s.gotConn)
	if s.greetHold != nil {
		select {
		case <-s.greetHold:
		case <-ended:
			return
		}
	}
	say("220 fake.example.org")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"):
			say("250-fake.example.org")
			say("250 AUTH PLAIN")
		case strings.HasPrefix(cmd, "AUTH"):
			say("235 ok")
		case strings.HasPrefix(cmd, "MAIL"):
			tell(s.gotMail)
			if s.stallMail {
				continue
			}
			say("250 ok")
		case strings.HasPrefix(cmd, "RCPT"):
			say("250 ok")
		case cmd == "DATA":
			say("354 go on")
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
			}
			tell(s.gotData)
			if s.hold != nil {
				select {
				case <-s.hold:
				case <-ended:
					return
				}
			}
			if s.answer != nil {
				s.answer(conn)
			} else {
				say("250 queued")
			}
		case cmd == "QUIT":
			say("221 bye")
			return
		}
	}
}

// sending is a Send to e started in the background, its error on the channel.
func sending(ctx context.Context, e lineconn.Endpoint, o lineconn.Options) <-chan error {
	sent := make(chan error, 1)
	go func() {
		sent <- Send(ctx, e, o, "jk@example.org", password("pw"), "jk@example.org", []string{"a@example.org"}, message)
	}()
	return sent
}

// fakeClock is a clock moved by hand: advance moves it, and once ticking is called every read of
// it moves it on by a step. calls says it has been read.
type fakeClock struct {
	base    time.Time
	moved   atomic.Int64
	calls   atomic.Int32
	ticking atomic.Int64
	ticks   atomic.Int64
}

func newFakeClock() *fakeClock { return &fakeClock{base: time.Now()} }

func (c *fakeClock) Now() time.Time {
	c.calls.Add(1)
	now := c.base.Add(time.Duration(c.moved.Load()))
	if step := c.ticking.Load(); step > 0 {
		now = now.Add(time.Duration(step * c.ticks.Add(1)))
	}
	return now
}

func (c *fakeClock) advance(d time.Duration) { c.moved.Add(int64(d)) }

// tick makes every read of the clock from now on a step later than the one before.
func (c *fakeClock) tick(step time.Duration) { c.ticking.Store(int64(step)) }

// options is a connection's settings with the clock set and the read timeout long enough that
// only the clock ends a wait.
func (c *fakeClock) options() lineconn.Options {
	return lineconn.Options{Clock: c.Now, Timeout: 2 * wait.Limit}
}
