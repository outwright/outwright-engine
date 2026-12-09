// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// The network link over loopback: the listener is not advertised and the other end connects by port.
type link struct {
	listener       *Listener
	server, client Stream
	port           int
}

// timer is one a listener made by hand: how long it was for, and the channel the test fires.
type timer struct {
	d    time.Duration
	fire chan time.Time
}

// handTimers makes a listener's timers by hand: none runs out until the test fires it.
type handTimers struct {
	mu   sync.Mutex
	made []timer
}

// byHand sets l's timers to be made by hand.
func byHand(l *Listener) *handTimers {
	h := &handTimers{}
	l.after = h.after
	return h
}

func (h *handTimers) after(d time.Duration) <-chan time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := timer{d: d, fire: make(chan time.Time, 1)}
	h.made = append(h.made, t)
	return t.fire
}

// of is every timer made for d so far, in the order they were made.
func (h *handTimers) of(d time.Duration) []timer {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []timer
	for _, t := range h.made {
		if t.d == d {
			out = append(out, t)
		}
	}
	return out
}

// await waits until n timers for d were made, and is the n-th.
func (h *handTimers) await(t *testing.T, d time.Duration, n int) timer {
	t.Helper()
	wait.Until(t, "the listener's timers", func() bool { return len(h.of(d)) >= n })
	return h.of(d)[n-1]
}

// within is the code's life the tests give Accept, and quiet the silence they give a connection:
// two lengths a test tells the timers apart by, and that run out only when the test fires them.
const (
	within = time.Hour
	quiet  = 2 * time.Hour
)

// listening is a listener on loopback whose timers the test fires by hand.
func listening(t *testing.T) (*Listener, *handTimers) {
	t.Helper()
	l, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l.quiet = quiet
	return l, byHand(l)
}

func linked(t *testing.T) link {
	t.Helper()
	l, _ := listening(t)
	accepted, failed := acceptAsync(l, within)
	client, err := Dial(bg, "127.0.0.1", l.Port(), wait.Limit)
	if err != nil {
		t.Fatal(err)
	}
	// The listener takes a connection once it speaks; the octet is read back before the test runs.
	if _, err := client.Write([]byte{0x5A}); err != nil {
		t.Fatal(err)
	}
	var server Stream
	select {
	case server = <-accepted:
	case err := <-failed:
		t.Fatal(err)
	case <-wait.Timeout():
		t.Fatal("the listener took no connection")
	}
	first := make([]byte, 1)
	if _, err := io.ReadFull(server, first); err != nil || first[0] != 0x5A {
		t.Fatalf("the first octet: %x %v", first, err)
	}
	t.Cleanup(func() {
		client.Close()
		server.Close()
		l.Stop()
	})
	return link{listener: l, server: server, client: client, port: l.Port()}
}

func pattern(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31) ^ seed
	}
	return b
}

// receiveUneven reads n octets in chunks of uneven sizes, so a read never lines up with a write.
func receiveUneven(s Stream, n int) ([]byte, error) {
	var out []byte
	sizes := []int{1, 4093, 65_537, 17, 30_000}
	for turn := 0; len(out) < n; turn++ {
		chunk := make([]byte, min(sizes[turn%len(sizes)], n-len(out)))
		if _, err := io.ReadFull(s, chunk); err != nil {
			return out, err
		}
		out = append(out, chunk...)
	}
	return out, nil
}

func TestBytesCrossTheLink(t *testing.T) {
	l := linked(t)
	upward, downward := pattern(200*1024, 0x5A), pattern(200*1024, 0xA5)
	errs := make(chan error, 2)
	go func() {
		for start := 0; start < len(upward); start += 50_000 {
			if _, err := l.client.Write(upward[start:min(start+50_000, len(upward))]); err != nil {
				errs <- err
				return
			}
		}
		errs <- nil
	}()
	go func() {
		_, err := l.server.Write(downward)
		errs <- err
	}()
	type got struct {
		b   []byte
		err error
	}
	up := make(chan got, 1)
	go func() {
		b, err := receiveUneven(l.server, len(upward))
		up <- got{b, err}
	}()
	down, err := receiveUneven(l.client, len(downward))
	if err != nil || !bytes.Equal(down, downward) {
		t.Errorf("downward: %v", err)
	}
	if u := <-up; u.err != nil || !bytes.Equal(u.b, upward) {
		t.Errorf("upward: %v", u.err)
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

func TestListenerAcceptsOnlyOneConnection(t *testing.T) {
	l := linked(t)
	// A second attempt is refused, or connected and then never served.
	if second, err := Dial(bg, "127.0.0.1", l.port, wait.Limit); err == nil {
		_ = second.SetReadDeadline(time.Now().Add(wait.Limit))
		if _, err := second.Read(make([]byte, 1)); !errors.Is(err, io.EOF) && !isReset(err) {
			t.Errorf("second connection: %v", err)
		}
		second.Close()
	} else if !errors.Is(err, ErrConnectionLost) {
		t.Errorf("second dial: %v", err)
	}
	if _, err := l.client.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(l.server, got); err != nil || string(got) != "ping" {
		t.Errorf("%q %v", got, err)
	}
}

// A connection that closes or stays silent before it speaks is not the device: the listener goes
// on to the one that speaks, and hands its words over whole.
func TestListenerPassesOverConnectionsThatNeverSpeak(t *testing.T) {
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
	// The silent one, the second taken, is dropped once its time is up.
	timers.await(t, quiet, 2).fire <- time.Now()
	if !closedByPeer(silent) {
		t.Error("the silent connection was kept")
	}
	device, err := Dial(bg, "127.0.0.1", l.Port(), wait.Limit)
	if err != nil {
		t.Fatal(err)
	}
	defer device.Close()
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
}

func isReset(err error) bool {
	var op *net.OpError
	return errors.As(err, &op)
}

func TestListenerTimesOutWithoutAConnection(t *testing.T) {
	l, timers := listening(t)
	defer l.Stop()
	_, failed := acceptAsync(l, within)
	timers.await(t, within, 1).fire <- time.Now()
	if err := wait.Recv(t, "the accept ends", failed); !errors.Is(err, ErrTimedOut) {
		t.Errorf("got %v", err)
	}
	// The code is used up: the listener no longer takes a connection.
	if s, err := Dial(bg, "127.0.0.1", l.Port(), wait.Limit); err == nil {
		s.Close()
		t.Error("a listener that timed out still listens")
	}
}

// The system ending the listening socket ends an accept waiting on it at once, not when the code runs out.
func TestAListenerTheSystemEndsEndsThePendingAccept(t *testing.T) {
	l, timers := listening(t)
	_, pending := acceptAsync(l, within)
	timers.await(t, within, 1) // the accept is under way
	_ = l.ln.Close()
	if err := wait.Recv(t, "the accept ends", pending); !errors.Is(err, ErrConnectionLost) {
		t.Errorf("got %v", err)
	}
}

func TestStopAndACancelledContextEndTheAccept(t *testing.T) {
	l, timers := listening(t)
	_, pending := acceptAsync(l, within)
	timers.await(t, within, 1) // the accept is under way
	l.Stop()
	if err := wait.Recv(t, "the accept ends", pending); !errors.Is(err, ErrConnectionLost) {
		t.Errorf("stop: %v", err)
	}
	l2, timers2 := listening(t)
	ctx, cancel := context.WithCancel(bg)
	go func() {
		_, err := l2.Accept(ctx, within)
		pending <- err
	}()
	timers2.await(t, within, 1)
	cancel()
	if err := wait.Recv(t, "the accept ends", pending); !errors.Is(err, ErrConnectionLost) {
		t.Errorf("cancel: %v", err)
	}
}

func TestDialingWhereNothingListensIsLostAtOnce(t *testing.T) {
	l, _ := Listen("127.0.0.1:0")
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
}

func TestClosingOneSideEndsTheOther(t *testing.T) {
	l := linked(t)
	pending := make(chan error, 1)
	go func() {
		_, err := l.server.Read(make([]byte, 1))
		pending <- err
	}()
	l.client.Close()
	if err := wait.Recv(t, "the read ends", pending); err == nil {
		t.Error("the read went on")
	}
}

// The responder writes its refusal and closes right away; the scanner still reads the refusal.
func TestWhatWasSentBeforeCloseStillArrives(t *testing.T) {
	l := linked(t)
	if _, err := l.server.Write([]byte{0, 0}); err != nil {
		t.Fatal(err)
	}
	l.server.Close()
	got := make([]byte, 2)
	if _, err := io.ReadFull(l.client, got); err != nil || !bytes.Equal(got, []byte{0, 0}) {
		t.Errorf("%x %v", got, err)
	}
	if _, err := l.client.Read(make([]byte, 1)); err == nil {
		t.Error("read past the close")
	}
}

// Over the network too, the scanner of a wrong code reads the refusal and reports the code, not a lost link.
func TestAWrongCodeIsReportedOverTheLink(t *testing.T) {
	l := linked(t)
	code := GeneratePairingCode(RoleSends, "Old phone")
	scanned := code
	scanned.Secret = GeneratePairingCode(RoleSends, "Old phone").Secret
	a, b := both(l.server, l.client, code, scanned, Times{})
	if !errors.Is(a, ErrHandshakeFailed) || !errors.Is(b, ErrHandshakeFailed) {
		t.Errorf("shower %v, scanner %v", a, b)
	}
}

// A whole move over loopback TCP.
func TestAMoveCrossesTheLink(t *testing.T) {
	l := linked(t)
	code := GeneratePairingCode(RoleReceives, "New phone")
	type result struct {
		c   *Channel
		err error
	}
	shower := make(chan result, 1)
	go func() {
		c, err := Connect(bg, l.server, code, false, Times{})
		shower <- result{c, err}
	}()
	sender, err := Connect(bg, l.client, code, true, Times{})
	if err != nil {
		t.Fatal(err)
	}
	r := <-shower
	if r.err != nil {
		t.Fatal(r.err)
	}
	receiver := r.c
	_ = receiver.SendHello(bg, "New phone")
	if name, err := sender.ReceiveHello(bg); err != nil || name != "New phone" {
		t.Fatalf("%q %v", name, err)
	}
	_ = sender.SendBundle(bg, transferBundle)
	if b, err := receiver.ReceiveBundle(bg); err != nil || len(b.Parts["large"].Content) != 200_000 {
		t.Fatalf("bundle: %v", err)
	}
	_ = receiver.SendDone(bg, true)
	if restored, err := sender.ReceiveDone(bg); err != nil || !restored {
		t.Errorf("%v %v", restored, err)
	}
}

// acceptAsync runs l.Accept in the background.
func acceptAsync(l *Listener, within time.Duration) (chan Stream, chan error) {
	accepted := make(chan Stream, 1)
	failed := make(chan error, 1)
	go func() {
		s, err := l.Accept(bg, within)
		if err != nil {
			failed <- err
			return
		}
		accepted <- s
	}()
	return accepted, failed
}

// closedByPeer is true when the other end closed s: a read ends with EOF or a reset, not at its
// deadline.
func closedByPeer(s Stream) bool {
	_ = s.SetReadDeadline(time.Now().Add(wait.Limit))
	_, err := s.Read(make([]byte, 1))
	return errors.Is(err, io.EOF) || (isReset(err) && !errors.Is(err, os.ErrDeadlineExceeded))
}

// At the cap of silent connections the oldest is dropped to make room: whoever holds that many
// open does not shut the device that scanned the code out.
func TestAtTheCapTheOldestSilentConnectionMakesRoom(t *testing.T) {
	l, timers := listening(t)
	accepted, failed := acceptAsync(l, within)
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
	timers.await(t, quiet, maxSilent+1)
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
		t.Fatal("the device was shut out")
	}
}

// A code that runs out with silent connections still held is ErrTimedOut, and they are closed.
func TestACodeRunningOutClosesTheSilentConnections(t *testing.T) {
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
	// All three are taken and wait for their first octet when the code runs out.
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
}

// begunAt is a stream that connected at at.
type begunAt struct {
	Stream
	at time.Time
}

func (b begunAt) Began() time.Time { return b.at }

// A connection that waits before its first octet and then stalls holds the showing device no longer
// than the handshake's time in all: the wait counts against it. The stream Accept gives knows when
// it connected, and the handshake counts from then.
func TestTheWaitBeforeTheFirstOctetCountsAgainstTheHandshake(t *testing.T) {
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
	after := time.Now()
	b, ok := s.(begun)
	if !ok || b.Began().Before(before) || b.Began().After(after) {
		t.Fatalf("the stream does not know when it connected: %v", ok)
	}
	// Connected an hour ago, with half an hour to shake hands: the time is up before it starts.
	code := GeneratePairingCode(RoleReceives, "New Mac")
	wait.Returns(t, "the handshake ends", func() {
		long := begunAt{Stream: s, at: time.Now().Add(-time.Hour)}
		if _, err := Connect(bg, long, code, false, Times{Handshake: 30 * time.Minute}); !errors.Is(err, ErrTimedOut) {
			t.Errorf("got %v", err)
		}
	})
}
