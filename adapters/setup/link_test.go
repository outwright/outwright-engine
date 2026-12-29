// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// TestLinkAndTransfer is a move from the first connection to the last record: the loopback link and
// the listener that waits on it, the handshake over any stream, and the records the two devices
// exchange over a pair of in-memory streams whose deadlines the test runs out by hand.
func TestLinkAndTransfer(t *testing.T) {
	if !t.Run("dialling where nothing listens is lost at once, a port of zero is malformed", func(t *testing.T) {
		l, err := Listen("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Port()
		l.Stop()
		// Its wait outlasts the test's: only a refusal at once ends the dial in time.
		wait.Returns(t, "the dial ends at once", func() {
			if _, err := Dial(bg, "127.0.0.1", port, 2*wait.Limit); !errors.Is(err, ErrConnectionLost) {
				t.Errorf("got %v", err)
			}
		})
		if _, err := Dial(bg, "127.0.0.1", 0, wait.Limit); !errors.Is(err, ErrMalformed) {
			t.Errorf("port 0: %v", err)
		}
	}) {
		return
	}

	if !t.Run("bytes cross the link both ways, one connection is served, a close ends the other side but loses nothing sent", func(t *testing.T) {
		l := linked(t)
		upward, downward := pattern(20*1024, 0x5A), pattern(20*1024, 0xA5)
		errs := make(chan error, 2)
		go func() { _, err := l.client.Write(upward); errs <- err }()
		go func() { _, err := l.server.Write(downward); errs <- err }()
		type got struct {
			b   []byte
			err error
		}
		up := make(chan got, 1)
		go func() { b, err := receiveUneven(l.server, len(upward)); up <- got{b, err} }()
		if down, err := receiveUneven(l.client, len(downward)); err != nil || !bytes.Equal(down, downward) {
			t.Errorf("downward: %v", err)
		}
		if u := wait.Recv(t, "the upward bytes", up); u.err != nil || !bytes.Equal(u.b, upward) {
			t.Errorf("upward: %v", u.err)
		}
		for range 2 {
			if err := wait.Recv(t, "a write", errs); err != nil {
				t.Error(err)
			}
		}

		// A second attempt is refused, or connected and never served.
		if second, err := Dial(bg, "127.0.0.1", l.port, wait.Limit); err == nil {
			_ = second.SetReadDeadline(time.Now().Add(wait.Limit))
			if _, err := second.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !isReset(err) {
				t.Errorf("second connection: %v", err)
			}
			second.Close()
		} else if !errors.Is(err, ErrConnectionLost) {
			t.Errorf("second dial: %v", err)
		}

		pending := make(chan error, 1)
		go func() { _, err := l.server.Read(make([]byte, 1)); pending <- err }()
		if _, err := l.client.Write([]byte{0, 0}); err != nil {
			t.Fatal(err)
		}
		l.client.Close()
		if err := wait.Recv(t, "the read ends", pending); err != nil {
			t.Errorf("a read of what was sent before the close: %v", err)
		}
		if _, err := l.server.Read(make([]byte, 2)); err != nil {
			t.Errorf("what was sent before the close: %v", err)
		}
		if _, err := l.server.Read(make([]byte, 1)); err == nil {
			t.Error("read past the close")
		}
	}) {
		return
	}

	if !t.Run("the listener passes over connections that never speak and makes room at its cap", func(t *testing.T) {
		l, timers := listening(t)
		accepted, failed := acceptAsync(l, within)
		probe, err := Dial(bg, "127.0.0.1", l.Port(), wait.Limit)
		if err != nil {
			t.Fatal(err)
		}
		probe.Close()
		silent, err := Dial(bg, "127.0.0.1", l.Port(), wait.Limit)
		if err != nil {
			t.Fatal(err)
		}
		defer silent.Close()
		// Both are taken; the silent one is dropped once its time is up (the closed probe's is no matter).
		timers.await(t, quiet, 2)
		for _, tm := range timers.of(quiet) {
			tm.fire <- time.Now()
		}
		if !closedByPeer(silent) {
			t.Error("the silent connection was kept")
		}
		var squatters []Stream
		for range maxSilent {
			s, err := Dial(bg, "127.0.0.1", l.Port(), wait.Limit)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			squatters = append(squatters, s)
		}
		device, err := Dial(bg, "127.0.0.1", l.Port(), wait.Limit)
		if err != nil {
			t.Fatal(err)
		}
		defer device.Close()
		// The device is taken, still silent, and the oldest squatter made room for it.
		timers.await(t, quiet, maxSilent+3)
		if !closedByPeer(squatters[0]) {
			t.Error("the oldest silent connection was kept")
		}
		if _, err := device.Write([]byte("hello")); err != nil {
			t.Fatal(err)
		}
		select {
		case s := <-accepted:
			defer s.Close()
			got := make([]byte, 5)
			if _, err := io.ReadFull(s, got); err != nil || string(got) != "hello" {
				t.Errorf("%q %v", got, err)
			}
		case err := <-failed:
			t.Fatal(err)
		case <-wait.Timeout():
			t.Fatal("the device was not taken")
		}
	}) {
		return
	}

	if !t.Run("a code running out, a stop, a cancelled context or the system ends the accept", func(t *testing.T) {
		l, timers := listening(t)
		accepted, failed := acceptAsync(l, within)
		var held []Stream
		for range 3 {
			s, err := Dial(bg, "127.0.0.1", l.Port(), wait.Limit)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			held = append(held, s)
		}
		timers.await(t, quiet, 3)
		timers.await(t, within, 1).fire <- time.Now()
		select {
		case s := <-accepted:
			s.Close()
			t.Fatal("a silent connection was taken")
		case err := <-failed:
			if !errors.Is(err, ErrTimedOut) {
				t.Errorf("got %v", err)
			}
		}
		for i, s := range held {
			if !closedByPeer(s) {
				t.Errorf("silent connection %d still open", i)
			}
		}
		// The code is used up: the listener no longer takes a connection.
		if s, err := Dial(bg, "127.0.0.1", l.Port(), wait.Limit); err == nil {
			s.Close()
			t.Error("a listener that timed out still listens")
		}

		for name, end := range map[string]func(l *Listener, cancel context.CancelFunc){
			"the system": func(l *Listener, _ context.CancelFunc) { _ = l.ln.Close() },
			"a stop":     func(l *Listener, _ context.CancelFunc) { l.Stop() },
			"a cancel":   func(_ *Listener, cancel context.CancelFunc) { cancel() },
		} {
			l, timers := listening(t)
			ctx, cancel := context.WithCancel(bg)
			pending := make(chan error, 1)
			go func() { _, err := l.Accept(ctx, within); pending <- err }()
			timers.await(t, within, 1) // the accept is under way
			end(l, cancel)
			if err := wait.Recv(t, "the accept ends", pending); !errors.Is(err, ErrConnectionLost) {
				t.Errorf("%s: %v", name, err)
			}
			cancel()
		}
	}) {
		return
	}

	if !t.Run("a handshake over any stream: a wrong code fails on both sides, the wait before the first octet counts", func(t *testing.T) {
		code := GeneratePairingCode(RoleSends, "Old phone")
		wrong := code
		wrong.Secret = GeneratePairingCode(RoleSends, "Old phone").Secret
		for name, ends := range map[string]func() (Stream, Stream){
			"the in-memory pair": func() (Stream, Stream) { a, b := streamPair(); return a, b },
			"the link":           func() (Stream, Stream) { l := linked(t); return l.server, l.client },
		} {
			shower, scanner := ends()
			if a, b := both(shower, scanner, code, wrong, Times{}); !errors.Is(a, ErrHandshakeFailed) || !errors.Is(b, ErrHandshakeFailed) {
				t.Errorf("%s: shower %v, scanner %v", name, a, b)
			}
		}
		// A name with an emoji joined by ZWJ and a right-to-left mark never breaks pairing.
		shown := GeneratePairingCode(RoleSends, "Anna‏ 👨‍👩‍👧")
		scanned, err := ParsePairingCode(shown.Text())
		if err != nil || scanned.Device != "Anna 👨👩👧" {
			t.Fatalf("scanned %q, %v", scanned.Device, err)
		}
		a, b := streamPair()
		if x, y := both(a, b, shown, scanned, Times{}); x != nil || y != nil {
			t.Errorf("shower %v, scanner %v", x, y)
		}

		// A responder whose first message does not open answers with the empty frame before it closes.
		shower, scanner := streamPair()
		errs := make(chan error, 1)
		go func() { _, err := Connect(bg, shower, code, false, Times{}); errs <- err }()
		if _, err := scanner.Write(append([]byte{0, 48}, make([]byte, 48)...)); err != nil {
			t.Fatal(err)
		}
		if err := wait.Recv(t, "the responder ends", errs); !errors.Is(err, ErrHandshakeFailed) {
			t.Errorf("responder: %v", err)
		}
		refusal := make([]byte, 3)
		if n, _ := scanner.Read(refusal); n != 2 || refusal[0] != 0 || refusal[1] != 0 {
			t.Errorf("refusal %x", refusal[:n])
		}

		// A connection that waited an hour before its first octet has no time left to shake hands.
		l, _ := listening(t)
		accepted, failed := acceptAsync(l, within)
		before := time.Now()
		hostile, err := Dial(bg, "127.0.0.1", l.Port(), wait.Limit)
		if err != nil {
			t.Fatal(err)
		}
		defer hostile.Close()
		if _, err := hostile.Write([]byte{0}); err != nil {
			t.Fatal(err)
		}
		var s Stream
		select {
		case s = <-accepted:
		case err := <-failed:
			t.Fatal(err)
		case <-wait.Timeout():
			t.Fatal("the listener took no connection")
		}
		if b, ok := s.(begun); !ok || b.Began().Before(before) || b.Began().After(time.Now()) {
			t.Fatalf("the stream does not know when it connected: %v", ok)
		}
		wait.Returns(t, "the handshake ends", func() {
			long := begunAt{Stream: s, at: time.Now().Add(-time.Hour)}
			if _, err := Connect(bg, long, code, false, Times{Handshake: 30 * time.Minute}); !errors.Is(err, ErrTimedOut) {
				t.Errorf("got %v", err)
			}
		})

		lonely, _ := streamPair()
		shaken := make(chan error, 1)
		go func() { _, err := Connect(bg, lonely, code, true, Times{}); shaken <- err }()
		readsWait(t, lonely, true)
		lonely.runOutReads()
		if err := wait.Recv(t, "the handshake ends", shaken); !errors.Is(err, ErrTimedOut) {
			t.Errorf("a silent peer: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a whole move: hello, bundle, done, over the link and over memory", func(t *testing.T) {
		l := linked(t)
		code := GeneratePairingCode(RoleReceives, "New phone")
		type result struct {
			c   *Channel
			err error
		}
		shower := make(chan result, 1)
		go func() { c, err := Connect(bg, l.server, code, false, Times{}); shower <- result{c, err} }()
		sender, err := Connect(bg, l.client, code, true, Times{})
		if err != nil {
			t.Fatal(err)
		}
		r := wait.Recv(t, "the receiver connected", shower)
		if r.err != nil {
			t.Fatal(r.err)
		}
		_ = r.c.SendHello(bg, Hello{Device: "New phone"})
		if name, err := sender.ReceiveHello(bg, 0); err != nil || name.Device != "New phone" {
			t.Fatalf("%q %v", name.Device, err)
		}
		_ = sender.SendBundle(bg, transferBundle)
		if b, err := r.c.ReceiveBundle(bg); err != nil || !reflect.DeepEqual(b, transferBundle) {
			t.Fatalf("bundle: %v", err)
		}
		_ = r.c.SendDone(bg, Done{Restored: true})
		if restored, err := sender.ReceiveDone(bg); err != nil || !restored {
			t.Errorf("%v %v", restored, err)
		}

		s := connected(t, false)
		_ = s.receiver.SendHello(bg, Hello{Device: "New‮enohp\u0007"})
		if name, err := s.sender.ReceiveHello(bg, 0); err != nil || name.Device != "Newenohp" {
			t.Errorf("a hello name is cleaned: %q, %v", name.Device, err)
		}
		if err := s.sender.SendBundle(bg, transferBundle); err != nil {
			t.Fatal(err)
		}
		if b, err := s.receiver.ReceiveBundle(bg); err != nil || !reflect.DeepEqual(b, transferBundle) {
			t.Fatalf("bundle: %v", err)
		}
		_ = s.receiver.SendDone(bg, Done{Restored: false})
		if restored, err := s.sender.ReceiveDone(bg); err != nil || restored {
			t.Errorf("done %v, %v", restored, err)
		}
		// A bundle of a newer version is refused and the session stays up for a stop.
		s = connected(t, false)
		newer := transferBundle
		newer.Version = BundleVersion + 1
		_ = s.sender.SendBundle(bg, newer)
		if _, err := s.receiver.ReceiveBundle(bg); !errors.Is(err, ErrUnsupported) {
			t.Errorf("newer bundle: %v", err)
		}
		_ = s.receiver.SendStop(bg)
		if _, err := s.sender.ReceiveDone(bg); !errors.Is(err, ErrStopped) {
			t.Errorf("done after a stop: %v", err)
		}
	}) {
		return
	}

	if !t.Run("the code is proved, never sent, and only on its own session; hello carries the parts' data; an approve may come once between the bundle and done", func(t *testing.T) {
		s := connected(t, false)
		parts := map[string]json.RawMessage{"x": json.RawMessage(`{"k":"` + strings.Repeat("a", 10*1024) + `"}`)}
		if err := s.sender.OfferCode(bg, "482913", parts); err != nil {
			t.Fatal(err)
		}
		if offered, err := s.receiver.ReceiveCodeOffer(bg); err != nil || !reflect.DeepEqual(offered, parts) {
			t.Fatalf("the offer's parts: %v, %d", err, len(offered))
		}
		if !bytes.Equal(s.sender.Binding(), s.receiver.Binding()) || len(s.sender.Binding()) == 0 {
			t.Error("the two sides are bound to different channels")
		}
		tooMuch := connected(t, false)
		if err := tooMuch.sender.OfferCode(bg, "482913", map[string]json.RawMessage{
			"x": json.RawMessage(`"` + strings.Repeat("a", 257*1024) + `"`)}); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a code offer over 256 KiB: %v", err)
		}
		_ = s.receiver.SendHello(bg, Hello{Device: "New phone", Code: "482913", Parts: parts})
		h, err := s.sender.ReceiveHello(bg, 0)
		if err != nil || !reflect.DeepEqual(h.Parts, parts) {
			t.Fatalf("hello: %v", err)
		}
		if err := s.sender.ConfirmCode(bg, h); err != nil {
			t.Fatalf("the right code: %v", err)
		}
		if err := s.receiver.ReceiveConfirm(bg); err != nil {
			t.Fatalf("the sender's tag: %v", err)
		}

		// A wrong code: the sending side says so, the other side's key is not its own.
		wrong := connected(t, false)
		_ = wrong.sender.OfferCode(bg, "482913", nil)
		_, _ = wrong.receiver.ReceiveCodeOffer(bg)
		_ = wrong.receiver.SendHello(bg, Hello{Device: "New phone", Code: "482914"})
		if h, err := wrong.sender.ReceiveHello(bg, 0); err != nil || !errors.Is(wrong.sender.ConfirmCode(bg, h), ErrWrongCode) {
			t.Errorf("a wrong code was taken: %v", err)
		}
		// A hello without the exchange is a wrong code too.
		bare := connected(t, false)
		_ = bare.sender.OfferCode(bg, "482913", nil)
		_ = bare.receiver.SendHello(bg, Hello{Device: "New phone"})
		if h, err := bare.sender.ReceiveHello(bg, 0); err != nil || !errors.Is(bare.sender.ConfirmCode(bg, h), ErrWrongCode) {
			t.Errorf("a hello without a proof was taken: %v", err)
		}
		// A relay: the right code typed on the real receiver, its hello passed from one session to the
		// sender's other one. The sessions' handshake hashes differ, so the proof does not hold.
		toSender, toReceiver := connected(t, false), connected(t, false)
		_ = toSender.sender.OfferCode(bg, "482913", nil)
		_ = toReceiver.sender.OfferCode(bg, "000000", nil)
		_, _ = toReceiver.receiver.ReceiveCodeOffer(bg)
		_ = toReceiver.receiver.SendHello(bg, Hello{Device: "New phone", Code: "482913"})
		relayed, err := toReceiver.sender.ReceiveHello(bg, 0)
		if err != nil || !errors.Is(toSender.sender.ConfirmCode(bg, relayed), ErrWrongCode) {
			t.Errorf("a relayed proof was taken: %v", err)
		}
		over := connected(t, false)
		if err := over.receiver.SendHello(bg, Hello{Parts: map[string]json.RawMessage{
			"x": json.RawMessage(`"` + strings.Repeat("a", 17*1024) + `"`)}}); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a hello over 16 KiB: %v", err)
		}
		_ = s.sender.SendBundle(bg, transferBundle)
		if _, err := s.receiver.ReceiveBundle(bg); err != nil {
			t.Fatal(err)
		}
		approve := Approve{URI: "https://auth.example.org/device?user_code=WDJB-MJHT", UserCode: "WDJB-MJHT", ExpiresIn: 600,
			Account: "pat@example.org"}
		_ = s.receiver.SendApprove(bg, approve)
		no := false
		_ = s.receiver.SendDone(bg, Done{Restored: true, SignedIn: &no})
		if a, d, err := s.sender.ReceiveAfterBundle(bg); err != nil || d != nil || a == nil || *a != approve {
			t.Fatalf("the approve: %+v %+v %v", a, d, err)
		}
		// The wait for done after it lasts the code's life and a margin: the receiver learns of the
		// code's end at its next poll, a poll's interval (at most a minute) later, then says done.
		margin := connected(t, false)
		_ = margin.sender.SendBundle(bg, transferBundle)
		_, _ = margin.receiver.ReceiveBundle(bg)
		_ = margin.receiver.SendApprove(bg, approve)
		if _, _, err := margin.sender.ReceiveAfterBundle(bg); err != nil {
			t.Fatal(err)
		}
		margin.sender.mu.Lock()
		lasts := margin.sender.approveWait
		margin.sender.mu.Unlock()
		if lasts < 600*time.Second+time.Minute {
			t.Errorf("the wait for done after an approve lasts %v", lasts)
		}
		if a, d, err := s.sender.ReceiveAfterBundle(bg); err != nil || a != nil || d == nil || !d.Restored ||
			d.SignedIn == nil || *d.SignedIn {
			t.Errorf("the done: %+v %+v %v", a, d, err)
		}

		for name, send := range map[string]func(s session){
			"an approve before the bundle": func(s session) { _ = s.receiver.SendApprove(bg, approve) },
			"a done before the bundle":     func(s session) { _ = s.receiver.SendDone(bg, Done{Restored: true}) },
			"a second approve": func(s session) {
				_ = s.sender.SendBundle(bg, transferBundle)
				_, _ = s.receiver.ReceiveBundle(bg)
				_ = s.receiver.SendApprove(bg, approve)
				_ = s.receiver.SendApprove(bg, approve)
			},
			"an approve not https": func(s session) {
				_ = s.sender.SendBundle(bg, transferBundle)
				_, _ = s.receiver.ReceiveBundle(bg)
				_ = s.receiver.SendApprove(bg, Approve{URI: "http://auth.example.org/device", ExpiresIn: 600})
			},
		} {
			s := connected(t, false)
			got := make(chan error, 1)
			go func() {
				var err error
				for err == nil {
					var d *Done
					if _, d, err = s.sender.ReceiveAfterBundle(bg); d != nil {
						break
					}
				}
				got <- err
			}()
			send(s)
			if err := wait.Recv(t, name, got); !errors.Is(err, ErrMalformed) {
				t.Errorf("%s: %v", name, err)
			}
		}
	}) {
		return
	}

	if !t.Run("done is waited for untimed until the bundle goes, then timed; a stop or a leave ends the wait", func(t *testing.T) {
		s := connected(t, false)
		type result struct {
			restored bool
			err      error
		}
		done := make(chan result, 1)
		go func() { r, err := s.sender.ReceiveDone(bg); done <- result{r, err} }()
		// The wait has no deadline yet: running the reads' time out leaves it waiting.
		readsWait(t, s.senderEnd, false)
		s.senderEnd.runOutReads()
		if err := s.sender.SendBundle(bg, transferBundle); err != nil {
			t.Fatal(err)
		}
		readsWait(t, s.senderEnd, true)
		if _, err := s.receiver.ReceiveBundle(bg); err != nil {
			t.Fatal(err)
		}
		_ = s.receiver.SendDone(bg, Done{Restored: true})
		if r := wait.Recv(t, "done", done); r.err != nil || !r.restored {
			t.Errorf("done %v, %v", r.restored, r.err)
		}

		timed := connected(t, false)
		go func() { _, err := timed.sender.ReceiveDone(bg); done <- result{err: err} }()
		_ = timed.sender.SendBundle(bg, transferBundle)
		readsWait(t, timed.senderEnd, true)
		timed.senderEnd.runOutReads()
		if r := wait.Recv(t, "the wait for done ends", done); !errors.Is(r.err, ErrTimedOut) {
			t.Errorf("timed: %v", r.err)
		}

		stopped := connected(t, false)
		go func() { _, err := stopped.sender.ReceiveDone(bg); done <- result{err: err} }()
		readsWait(t, stopped.senderEnd, false)
		_ = stopped.receiver.SendStop(bg)
		if r := wait.Recv(t, "the wait for done ends", done); !errors.Is(r.err, ErrStopped) {
			t.Errorf("stopped: %v", r.err)
		}

		// The receiver holding the bundle while its owner decides hears the sender leave.
		for name, c := range map[string]struct {
			do   func(s session)
			want error
		}{
			"a stop":          {func(s session) { _ = s.sender.SendStop(bg) }, ErrStopped},
			"the peer closes": {func(s session) { s.sender.Close() }, ErrConnectionLost},
			"another record":  {func(s session) { _ = s.sender.SendDone(bg, Done{Restored: true}) }, ErrMalformed},
		} {
			s := connected(t, false)
			left := make(chan error, 1)
			go func() { left <- s.receiver.UntilLeft(bg) }()
			readsWait(t, s.receiverEnd, false)
			c.do(s)
			if err := wait.Recv(t, name, left); !errors.Is(err, c.want) {
				t.Errorf("%s: %v", name, err)
			}
		}
		ctx, cancel := context.WithCancel(bg)
		s = connected(t, false)
		left := make(chan error, 1)
		go func() { left <- s.receiver.UntilLeft(ctx) }()
		readsWait(t, s.receiverEnd, false)
		cancel()
		if err := wait.Recv(t, "its context ends", left); !errors.Is(err, ErrConnectionLost) {
			t.Errorf("a cancelled context: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a stop racing a bundle arrives after it, a send under way is counted", func(t *testing.T) {
		// A bundle bigger than the slow link's threshold (10 000 octets) is held on the wire.
		big := Bundle{Version: 1, Created: transferBundle.Created, Device: "Old phone",
			Parts: map[string]Part{"large": {Version: 1, Content: bytes.Repeat([]byte{0x42}, 12_000)}}}
		s := connected(t, true)
		sending := make(chan error, 1)
		go func() { sending <- s.sender.SendBundle(bg, big) }()
		wait.Recv(t, "the bundle's write is under way", s.slow.held)
		wait.Until(t, "the send is counted", func() bool { return s.sender.sending.Load() == 1 })
		stopped := make(chan error, 1)
		go func() { stopped <- s.sender.SendStop(bg) }()
		wait.Until(t, "the stop is queued", func() bool { return s.sender.sending.Load() == 2 })
		close(s.slow.goOn)
		if b, err := s.receiver.ReceiveBundle(bg); err != nil || !reflect.DeepEqual(b, big) {
			t.Fatalf("bundle: %v", err)
		}
		if _, err := s.receiver.ReceiveBundle(bg); !errors.Is(err, ErrStopped) {
			t.Fatalf("stop: %v", err)
		}
		if err := wait.Recv(t, "the bundle is sent", sending); err != nil {
			t.Fatal(err)
		}
		if err := wait.Recv(t, "the stop is sent", stopped); err != nil {
			t.Fatal(err)
		}
		if n := s.sender.sending.Load(); n != 0 {
			t.Errorf("%d sends counted after they returned", n)
		}
	}) {
		return
	}

	if !t.Run("a cancelled send, an ended context or a peer that stops reading ends the session", func(t *testing.T) {
		s := connected(t, false)
		s.receiverEnd.stopReading()
		ctx, cancel := context.WithCancel(bg)
		sending := make(chan error, 1)
		go func() { sending <- s.sender.SendBundle(ctx, transferBundle) }()
		wait.Until(t, "the write waits for the peer", func() bool { waiting, _ := s.senderEnd.writeWaiting(); return waiting })
		cancel()
		if err := wait.Recv(t, "the send ends", sending); !errors.Is(err, ErrConnectionLost) {
			t.Errorf("send: %v", err)
		}
		if err := s.sender.SendStop(bg); !errors.Is(err, ErrConnectionLost) {
			t.Errorf("after: %v", err)
		}

		// Cancelled as its record had gone whole: the session stays up, so the other side hears the
		// stop that follows, not a lost connection.
		s = connected(t, false)
		going, cancelGoing := context.WithCancel(bg)
		defer cancelGoing()
		s.receiver.stream = newCancelledLink(s.receiverEnd, cancelGoing)
		if err := s.receiver.SendHello(going, Hello{Device: "New phone"}); err != nil {
			t.Errorf("a hello that went whole: %v", err)
		}
		_ = s.receiver.SendStop(bg)
		if _, err := s.sender.ReceiveHello(bg, 0); err != nil {
			t.Errorf("the hello: %v", err)
		}
		if _, err := s.sender.ReceiveDone(bg); !errors.Is(err, ErrStopped) {
			t.Errorf("after the hello the other side heard: %v", err)
		}

		s = connected(t, false)
		ended, stop := context.WithCancel(bg)
		stop()
		if err := s.sender.SendStop(ended); !errors.Is(err, ErrConnectionLost) {
			t.Errorf("an ended context: %v", err)
		}
		// Nothing of it went, so the session stays up for a stop.
		if err := s.sender.endedErr(); err != nil {
			t.Errorf("an ended context ended the session: %v", err)
		}
		s.senderEnd.out.mu.Lock()
		queued := len(s.senderEnd.out.buf)
		s.senderEnd.out.mu.Unlock()
		if queued != 0 {
			t.Errorf("%d octets went", queued)
		}

		s = connected(t, false)
		s.receiverEnd.stopReading()
		sent := make(chan error, 1)
		go func() { sent <- s.sender.SendBundle(bg, transferBundle) }()
		wait.Until(t, "the write waits with its deadline", func() bool {
			waiting, timed := s.senderEnd.writeWaiting()
			return waiting && timed
		})
		s.senderEnd.runOutWrites()
		if err := wait.Recv(t, "the send ends", sent); !errors.Is(err, ErrTimedOut) {
			t.Errorf("bundle: %v", err)
		}
		if err := s.sender.SendStop(bg); !errors.Is(err, ErrTimedOut) {
			t.Errorf("stop: %v", err)
		}
	}) {
		return
	}

	t.Run("a record out of order, too large or not its JSON is refused before it is buffered", func(t *testing.T) {
		s := connected(t, false)
		before := s.receiverEnd.bytesRead()
		_ = s.sender.sendMessages(bg, [][]byte{header(2, MaxMessageSize+1), make([]byte, 1000)})
		if _, err := s.receiver.ReceiveBundle(bg); !errors.Is(err, ErrMalformed) {
			t.Errorf("oversize: %v", err)
		}
		// The frame's length, the five octets of the header and the tag: nothing of the payload.
		if got := s.receiverEnd.bytesRead(); got != before+2+5+16 {
			t.Errorf("read %d octets", got-before)
		}
		for _, h := range [][]byte{header(9, 0), header(0, 0), header(4, 1), {2, 0, 0}} {
			s := connected(t, false)
			_ = s.sender.sendMessages(bg, [][]byte{h})
			if _, err := s.receiver.ReceiveBundle(bg); !errors.Is(err, ErrMalformed) {
				t.Errorf("header %x: %v", h, err)
			}
		}
		s = connected(t, false)
		_ = s.sender.SendDone(bg, Done{Restored: true})
		if _, err := s.receiver.ReceiveBundle(bg); !errors.Is(err, ErrMalformed) {
			t.Errorf("the wrong type: %v", err)
		}
		for _, messages := range [][][]byte{{header(1, 10), {}}, {header(1, 3), []byte(`{"device":"x"}`)}} {
			s := connected(t, false)
			_ = s.sender.sendMessages(bg, messages)
			if _, err := s.receiver.ReceiveHello(bg, 0); !errors.Is(err, ErrMalformed) {
				t.Errorf("a payload message that is empty or too long: %v", err)
			}
		}
		for _, payload := range []string{`{"device":3}`, `[]`, `{"restored":"yes"}`, `x`} {
			s := connected(t, false)
			_ = s.sender.sendMessages(bg, [][]byte{header(1, len(payload)), []byte(payload)})
			if _, err := s.receiver.ReceiveHello(bg, 0); !errors.Is(err, ErrMalformed) {
				t.Errorf("%s: %v", payload, err)
			}
		}
		s = connected(t, false)
		_ = s.sender.sendMessages(bg, [][]byte{header(2, 1000), bytes.Repeat([]byte{0x7B}, 100)})
		s.senderEnd.Close()
		if _, err := s.receiver.ReceiveBundle(bg); !errors.Is(err, ErrConnectionLost) {
			t.Errorf("a cut stream: %v", err)
		}

		s = connected(t, false)
		errs := make(chan error, 2)
		for range 2 {
			go func() { _, err := s.receiver.ReceiveHello(bg, 0); errs <- err }()
		}
		// The second is refused at once, while the first still waits, and times out when its time runs out.
		if err := wait.Recv(t, "a receive ends", errs); !errors.Is(err, ErrMalformed) {
			t.Errorf("the second receive: %v", err)
		}
		readsWait(t, s.receiverEnd, true)
		s.receiverEnd.runOutReads()
		if err := wait.Recv(t, "the first receive ends", errs); !errors.Is(err, ErrTimedOut) {
			t.Errorf("the first receive: %v", err)
		}
	})
}
