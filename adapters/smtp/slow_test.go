// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtp

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// script is what a scripted server does past signing in: it never answers MAIL when stallMail is
// set, says on gotMail and gotData (when set) that it has MAIL or the whole message, waits for hold
// (when set) before it answers the message, and answers it with answer (250 when nil).
type script struct {
	stallMail bool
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

// A server may take minutes to answer the message's data (RFC 5321 section 4.5.3.2.6 gives it 10):
// the send waits for that answer instead of the read timeout every other reply keeps, so a message
// the server took is never counted as unsure and sent again.
func TestSlowDataReplyIsSent(t *testing.T) {
	gotData, answer := make(chan struct{}, 1), make(chan struct{})
	runOut := make(chan struct{})
	o := lineconn.Options{Timeout: 2 * wait.Limit, RunOut: runOut}
	sent := sending(context.Background(), scripted(t, script{gotData: gotData, hold: answer}), o)
	wait.Recv(t, "the server has the message", gotData)
	close(runOut) // the read timeout runs out while the server checks the message
	answer <- struct{}{}
	if err := wait.Recv(t, "the send ends", sent); err != nil {
		t.Fatalf("send: %v", err)
	}
	// Every other reply keeps the read timeout.
	gotMail := make(chan struct{}, 1)
	stalledOut := make(chan struct{})
	o.RunOut = stalledOut
	sent = sending(context.Background(), scripted(t, script{stallMail: true, gotMail: gotMail}), o)
	wait.Recv(t, "the server has MAIL", gotMail)
	close(stalledOut)
	if err := wait.Recv(t, "a stalled MAIL ends at the read timeout", sent); err == nil {
		t.Fatal("a stalled MAIL succeeded")
	}
}

// A send cancelled while the server holds MAIL ends then, not at the read timeout.
func TestCancelledSendStopsAtMail(t *testing.T) {
	gotMail := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sent := sending(ctx, scripted(t, script{stallMail: true, gotMail: gotMail}), lineconn.Options{Timeout: 2 * wait.Limit})
	wait.Recv(t, "the server holds MAIL", gotMail)
	cancel()
	if err := wait.Recv(t, "the send ends", sent); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}

// The reply to the message's data is waited for dataReplyWait in all: a server that keeps it alive
// by dripping lines of it is given up on then, the send counting as maybe taken. The wait here has
// passed by the time the reply is read.
func TestADrippedDataReplyEndsAtItsDeadline(t *testing.T) {
	was := dataReplyWait
	dataReplyWait = -time.Nanosecond
	t.Cleanup(func() { dataReplyWait = was })
	drip := func(conn net.Conn) {
		for range 50 {
			if _, err := conn.Write([]byte("250-still checking\r\n")); err != nil {
				return
			}
		}
	}
	sent := sending(context.Background(), scripted(t, script{answer: drip}), lineconn.Options{Timeout: 2 * wait.Limit})
	var se *Error
	if err := wait.Recv(t, "the send ends", sent); !errors.As(err, &se) || !se.MayHaveBeenTaken() {
		t.Errorf("err = %v", err)
	}
}

// A send cancelled while it waits for the reply to the message's data ends then, counting as maybe
// taken so it is never sent twice.
func TestCancelledSendStopsWaitingForTheDataReply(t *testing.T) {
	gotData := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sent := sending(ctx, scripted(t, script{gotData: gotData, hold: make(chan struct{})}), lineconn.Options{Timeout: 2 * wait.Limit})
	wait.Recv(t, "the server has the message", gotData)
	cancel()
	var se *Error
	if err := wait.Recv(t, "the send ends", sent); !errors.As(err, &se) || !se.MayHaveBeenTaken() {
		t.Errorf("err = %v", err)
	}
}
