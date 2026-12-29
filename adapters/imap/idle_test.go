// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// TestIdle is waiting for news from the server: a change ends the wait with true, a timeout, a cancel, a
// context or a close ends it at once, and whatever the server does around DONE, the connection is never left
// mid-IDLE. The timers are fired by hand and the servers that misbehave are scripted.
func TestIdle(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	uid := s.Deliver([]byte("Subject: Hi\r\n\r\nHello\r\n"), "INBOX")
	c := inbox(t, s)
	h := handTime(c)

	if !t.Run("new mail ends the wait with true, a quiet wait ends at its timeout with false", func(t *testing.T) {
		go func() {
			s.WaitUntilIdling(t)
			s.Deliver(message("fresh"), "INBOX")
		}()
		if r := wait.Recv(t, "the IDLE to hear the new mail", idleIn(c, bg, 2*idleTimeout)); r.err != nil || !r.changed {
			t.Fatalf("got %+v", r)
		}
		quiet := idleIn(c, bg, idleTimeout)
		h.next(t, idleTimeout).fire()
		if r := wait.Recv(t, "the quiet IDLE to end at its timeout", quiet); r.err != nil || r.changed {
			t.Fatalf("quiet: %+v", r)
		}
		if st, err := c.Select(bg, "INBOX"); err != nil || st.Exists != 2 {
			t.Fatalf("select %+v, %v", st, err)
		}
	}) {
		return
	}

	if !t.Run("a cancel or a context that ends ends the wait at once, in any state of the connection", func(t *testing.T) {
		ctx, cancel := context.WithCancel(bg)
		idling := idleIn(c, ctx, idleTimeout)
		s.WaitUntilIdling(t)
		h.next(t, idleTimeout)
		cancel()
		if r := wait.Recv(t, "the cancelled IDLE to end", idling); r.err != nil || r.changed {
			t.Fatalf("got %+v", r)
		}
		dctx := newDeadlineContext()
		idling = idleIn(c, dctx, idleTimeout)
		s.WaitUntilIdling(t)
		h.next(t, idleTimeout)
		dctx.end()
		if r := wait.Recv(t, "the IDLE to end with its context", idling); r.err != nil || r.changed {
			t.Fatalf("got %+v", r)
		}
		if n := s.IdlingSessions(); n != 0 {
			t.Fatalf("%d still idling", n)
		}
		if folders, err := c.ListFolders(bg); err != nil || len(folders) == 0 {
			t.Fatalf("list %v, %v", folders, err)
		}

		// An IDLE waiting for its turn behind a held FETCH ends at once when cancelled, without the FETCH finishing.
		s.HoldFetches()
		slow := make(chan error, 1)
		go func() { _, err := c.Body(bg, uid); slow <- err }()
		wait.Until(t, "the FETCH to be held at the server", func() bool { return s.Held() == 1 })
		wctx, wcancel := context.WithCancel(bg)
		idling = idleIn(c, wctx, idleTimeout)
		wait.Until(t, "the IDLE to wait for its turn", func() bool { return c.waitingForTurn() == 1 })
		wcancel()
		if r := wait.Recv(t, "the cancelled IDLE to end", idling); r.err != nil || r.changed {
			t.Fatalf("got %+v", r)
		}
		s.ReleaseFetches()
		if err := wait.Recv(t, "the FETCH to end", slow); err != nil {
			t.Fatal(err)
		}
	}) {
		return
	}

	if !t.Run("close ends a wait at once without the server", func(t *testing.T) {
		x := imapserver.Start(t, imapserver.Options{})
		xc := inbox(t, x)
		handTime(xc)
		idling := idleIn(xc, bg, idleTimeout)
		x.WaitUntilIdling(t)
		x.StopAnswering()
		if err := xc.Close(); err != nil {
			t.Fatal(err)
		}
		if r := wait.Recv(t, "the closed IDLE to end", idling); r.err == nil {
			t.Fatal("the IDLE did not fail")
		}
		if _, err := xc.ListFolders(bg); !isClosed(err) {
			t.Fatalf("after: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a server without IDLE is polled with NOOP, VANISHED ends a wait, the deadline holds as a whole", func(t *testing.T) {
		tm, ph := handTimed(quick())
		polled := scriptedClient(t, scripted(t, []string{ready}, func(tag, line string) []string {
			if strings.HasSuffix(line, " NOOP") {
				return []string{"* 4 EXISTS", tag + " OK noop"}
			}
			return []string{tag + " OK done"}
		}), tm)
		idling := idleIn(polled, bg, idleTimeout)
		ph.next(t, idleTimeout).fire()
		if r := wait.Recv(t, "the poll to end", idling); r.err != nil || !r.changed {
			t.Fatalf("poll %+v", r)
		}
		tm, ph = handTimed(quick())
		quiet := scriptedClient(t, scripted(t, []string{ready}, nil), tm)
		ctx, cancel := context.WithCancel(bg)
		idling = idleIn(quiet, ctx, idleTimeout)
		ph.next(t, idleTimeout)
		cancel()
		if r := wait.Recv(t, "the cancelled poll to end", idling); r.err != nil || r.changed {
			t.Fatalf("cancelled poll %+v", r)
		}

		e := resyncScripted(t, "IDLE ENABLE QRESYNC CONDSTORE", func(tag, line string) []string {
			switch {
			case strings.HasSuffix(line, " IDLE"):
				return []string{"+ idling", "* VANISHED 5"}
			case strings.Contains(line, "ENABLE"):
				return []string{"* ENABLED QRESYNC", tag + " OK enabled"}
			}
			return []string{tag + " OK done"}
		})
		tm, _ = handTimed(quick())
		if r := wait.Recv(t, "the IDLE to hear VANISHED", idleIn(scriptedClient(t, e, tm), bg, idleTimeout)); r.err != nil || !r.changed {
			t.Fatalf("vanished %+v", r)
		}

		l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			if c.WriteLine("* OK [CAPABILITY IMAP4rev1 IDLE] Ready") != nil {
				return
			}
			for {
				line, err := c.ReadLine()
				if err != nil {
					return
				}
				tag, _, _ := strings.Cut(line, " ")
				if !strings.Contains(line, "IDLE") {
					if c.WriteLine(tag+" OK done") != nil {
						return
					}
					continue
				}
				if c.WriteLine("+ idling") != nil {
					return
				}
				for c.WriteLine("* OK still here") == nil {
				}
				return
			}
		})
		dtm := defaultTiming()
		dtm.perRead, dtm.response, dtm.idleGrace = silentRead, silentRead, 0
		dtm, _ = handTimed(dtm)
		dc := scriptedClient(t, lineconn.Endpoint{Host: l.Host(), Port: l.Port(), Security: lineconn.PlainLoopbackOnly}, dtm)
		r := wait.Recv(t, "the IDLE past its deadline to end", idleIn(dc, bg, time.Nanosecond))
		if kindOf(r.err) != KindNet || !errors.Is(r.err, lineconn.ErrTimeout) {
			t.Fatalf("a deadline as a whole: %v", r.err)
		}

		filler := "* OK " + strings.Repeat("x", 400)
		ctm, _ := handTimed(quick())
		ctm.commandTotal = 2000
		capped := scriptedClient(t, scripted(t, []string{"* OK [CAPABILITY IMAP4rev1 IDLE] Ready"}, func(tag, line string) []string {
			switch {
			case strings.Contains(line, "IDLE"):
				return append([]string{"+ idling"}, slices.Repeat([]string{filler}, 12)...)
			case line == "DONE":
				return nil
			}
			return []string{tag + " OK done"}
		}), ctm)
		if r := wait.Recv(t, "the IDLE over the cap to end", idleIn(capped, bg, idleTimeout)); kindOf(r.err) != KindProtocolViolation {
			t.Fatalf("responses over the cap: %v", r.err)
		}
	}) {
		return
	}

	t.Run("a server that is slow or silent around DONE is given up on soon, a slow start keeps the connection", func(t *testing.T) {
		idleSeen, doneSeen := make(chan struct{}, 1), make(chan struct{}, 1)
		e := scripted(t, []string{"* OK [CAPABILITY IMAP4rev1 IDLE] Ready"}, func(tag, line string) []string {
			if strings.Contains(line, "IDLE") {
				signal(idleSeen)
				return nil
			}
			if line == "DONE" {
				return nil
			}
			return []string{tag + " OK done"}
		})
		tm := defaultTiming()
		tm.perRead, tm.response = silentRead, silentRead
		tm, th := handTimed(tm)
		late := scriptedClient(t, e, tm)
		ctx, cancel := context.WithCancel(bg)
		idling := idleIn(late, ctx, idleTimeout)
		wait.Recv(t, "the IDLE to reach the server", idleSeen)
		cancel()
		th.next(t, idleCancelGrace).fire()
		wait.Recv(t, "the cancelled IDLE to end", idling)
		if _, err := late.ListFolders(bg); !isClosed(err) {
			t.Fatalf("after a server that never started: %v", err)
		}

		for name, cancelled := range map[string]bool{"cancelled": true, "timed out": false} {
			tm := defaultTiming()
			tm.perRead = silentRead
			tm, th := handTimed(tm)
			sc := scriptedClient(t, changeThenSilence(t), tm)
			ctx, cancel := context.WithCancel(bg)
			t.Cleanup(cancel)
			idling := idleIn(sc, ctx, idleTimeout)
			if cancelled {
				th.next(t, silentRead)
				cancel()
				th.next(t, idleCancelGrace).fire()
			} else {
				th.next(t, silentRead).fire()
			}
			if r := wait.Recv(t, "the IDLE given up on to end", idling); r.err == nil {
				t.Fatalf("%s: the IDLE given up on did not fail", name)
			}
			if _, err := sc.ListFolders(bg); !isClosed(err) {
				t.Fatalf("%s: after: %v", name, err)
			}
		}

		plus, ended := newOpening(), newOpening()
		l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
			if c.WriteLine("* OK [CAPABILITY IMAP4rev1 IDLE] Ready") != nil {
				return
			}
			idleTag := ""
			for {
				line, err := c.ReadLine()
				if err != nil {
					return
				}
				tag, _, _ := strings.Cut(line, " ")
				answer := tag + " OK done"
				switch {
				case strings.Contains(line, "IDLE"):
					idleTag = tag
					signal(idleSeen)
					wait.Recv(t, "the plus let out", plus.ch)
					answer = "+ idling"
				case line == "DONE":
					signal(doneSeen)
					wait.Recv(t, "the end let out", ended.ch)
					answer = idleTag + " OK idle done"
				}
				if c.WriteLine(answer) != nil {
					return
				}
			}
		})
		t.Cleanup(func() {
			plus.open()
			ended.open()
		})
		stm := defaultTiming()
		stm.perRead = silentRead
		stm, sh := handTimed(stm)
		slow := scriptedClient(t, lineconn.Endpoint{Host: l.Host(), Port: l.Port(), Security: lineconn.PlainLoopbackOnly}, stm)
		sctx, scancel := context.WithCancel(bg)
		idling = idleIn(slow, sctx, idleTimeout)
		wait.Recv(t, "the IDLE to reach the server", idleSeen)
		scancel()
		startGrace := sh.next(t, idleCancelGrace)
		plus.open()
		wait.Recv(t, "DONE to follow the `+`", doneSeen)
		startGrace.fire()
		ended.open()
		if r := wait.Recv(t, "the cancelled IDLE to end", idling); r.err != nil || r.changed {
			t.Fatalf("a slow start: %+v", r)
		}
		if folders, err := slow.ListFolders(bg); err != nil || len(folders) != 0 {
			t.Fatalf("the connection after a slow start: %v, %v", folders, err)
		}
	})
}
