// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	mrand "math/rand/v2"
	"reflect"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// session is two connected channels: the device that shows the code sends, the one that scans it receives.
type session struct {
	sender, receiver       *Channel
	senderEnd, receiverEnd *pairEnd
	slow                   slowLink
}

// connected is a session over a stream pair, whose deadlines pass only when a test runs them out; with slowSender,
// the sender's large writes are held (session.slow).
func connected(t testing.TB, slowSender bool) session {
	t.Helper()
	code := GeneratePairingCode(RoleSends, "Old phone")
	senderEnd, receiverEnd := streamPair()
	var senderLink Stream = senderEnd
	slow := slowLink{pairEnd: senderEnd, held: make(chan struct{}, 1), goOn: make(chan struct{})}
	if slowSender {
		senderLink = slow
	}
	times := Times{}
	type result struct {
		c   *Channel
		err error
	}
	done := make(chan result, 1)
	go func() {
		c, err := Connect(context.Background(), senderLink, code, false, times)
		done <- result{c, err}
	}()
	receiver, err := Connect(context.Background(), receiverEnd, code, true, times)
	if err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil {
		t.Fatal(r.err)
	}
	t.Cleanup(func() {
		r.c.Close()
		receiver.Close()
	})
	return session{sender: r.c, receiver: receiver, senderEnd: senderEnd, receiverEnd: receiverEnd, slow: slow}
}

// readsWait waits until a read on end waits for octets, timed or not as timed says.
func readsWait(t *testing.T, end *pairEnd, timed bool) {
	t.Helper()
	wait.Until(t, "a read waits", func() bool {
		waiting, hasDeadline := end.readWaiting()
		return waiting && hasDeadline == timed
	})
}

// both runs the two ends of a handshake and gives each one's error.
func both(shower, scanner Stream, shown, scanned PairingCode, times Times) (showerErr, scannerErr error) {
	errs := make(chan error, 1)
	go func() {
		_, err := Connect(context.Background(), shower, shown, false, times)
		errs <- err
	}()
	_, scannerErr = Connect(context.Background(), scanner, scanned, true, times)
	return <-errs, scannerErr
}

func header(typ byte, length int) []byte {
	return binary.BigEndian.AppendUint32([]byte{typ}, uint32(length))
}

var transferBundle = Bundle{Version: 1, Created: time.Unix(1_800_000_000, 0).UTC(), Device: "Old phone",
	Parts: map[string]Part{
		"accounts": {Version: 1, Title: "Accounts", Content: []byte(`[{"host":"mail.example.org"}]`)},
		// Larger than one transport message, so the record is split.
		"large": {Version: 1, Content: bytes.Repeat([]byte{0x41}, 200_000)},
	}}

var bg = context.Background()

func TestTransferHappyPath(t *testing.T) {
	s := connected(t, false)
	if err := s.receiver.SendHello(bg, "New phone"); err != nil {
		t.Fatal(err)
	}
	if name, err := s.sender.ReceiveHello(bg); err != nil || name != "New phone" {
		t.Fatalf("hello %q, %v", name, err)
	}
	if err := s.sender.SendBundle(bg, transferBundle); err != nil {
		t.Fatal(err)
	}
	if b, err := s.receiver.ReceiveBundle(bg); err != nil || !reflect.DeepEqual(b, transferBundle) {
		t.Fatalf("bundle: %v", err)
	}
	if err := s.receiver.SendDone(bg, true); err != nil {
		t.Fatal(err)
	}
	if restored, err := s.sender.ReceiveDone(bg); err != nil || !restored {
		t.Errorf("done %v, %v", restored, err)
	}
}

func TestADeviceNameWithAnEmojiNeverBreaksPairing(t *testing.T) {
	// A family emoji joined by ZWJ (a format character) and a right-to-left mark.
	shown := GeneratePairingCode(RoleSends, "Anna‏ 👨‍👩‍👧")
	scanned, err := ParsePairingCode(shown.Text())
	if err != nil || scanned.Device != "Anna 👨👩👧" {
		t.Fatalf("scanned %q, %v", scanned.Device, err)
	}
	showerEnd, scannerEnd := streamPair()
	if a, b := both(showerEnd, scannerEnd, shown, scanned, Times{}); a != nil || b != nil {
		t.Errorf("shower %v, scanner %v", a, b)
	}
}

func TestWrongCodeEndsTheSession(t *testing.T) {
	code := GeneratePairingCode(RoleSends, "Old phone")
	scanned := code
	scanned.Secret = GeneratePairingCode(RoleSends, "Old phone").Secret
	shower, scanner := streamPair()
	a, b := both(shower, scanner, code, scanned, Times{})
	if !errors.Is(a, ErrHandshakeFailed) || !errors.Is(b, ErrHandshakeFailed) {
		t.Errorf("shower %v, scanner %v", a, b)
	}
}

// A responder whose first message does not open answers with the empty frame before it closes; the initiator
// takes it as the code's failure, not a lost connection.
func TestTheResponderRefusesWithAnEmptyFrame(t *testing.T) {
	code := GeneratePairingCode(RoleSends, "x")
	shower, scanner := streamPair()
	errs := make(chan error, 1)
	go func() {
		_, err := Connect(bg, shower, code, false, Times{})
		errs <- err
	}()
	if _, err := scanner.Write(append([]byte{0, 48}, make([]byte, 48)...)); err != nil {
		t.Fatal(err)
	}
	if err := <-errs; !errors.Is(err, ErrHandshakeFailed) {
		t.Errorf("responder: %v", err)
	}
	refusal := make([]byte, 3)
	n, _ := scanner.Read(refusal)
	if n != 2 || refusal[0] != 0 || refusal[1] != 0 {
		t.Errorf("refusal %x", refusal[:n])
	}
}

func TestStopReachesTheOtherSide(t *testing.T) {
	s := connected(t, false)
	_ = s.receiver.SendHello(bg, "New phone")
	_, _ = s.sender.ReceiveHello(bg)
	if err := s.sender.SendStop(bg); err != nil {
		t.Fatal(err)
	}
	if _, err := s.receiver.ReceiveBundle(bg); !errors.Is(err, ErrStopped) {
		t.Errorf("got %v", err)
	}
}

// The sender waits for done from the confirmation on, so the receiver leaving shows at once; that wait is timed
// only once the bundle went.
func TestDoneIsWaitedForUntimedUntilTheBundleGoes(t *testing.T) {
	s := connected(t, false)
	type result struct {
		restored bool
		err      error
	}
	done := make(chan result, 1)
	go func() {
		r, err := s.sender.ReceiveDone(bg)
		done <- result{r, err}
	}()
	// The wait for done has no deadline yet: running the reads' time out leaves it waiting.
	readsWait(t, s.senderEnd, false)
	s.senderEnd.runOutReads()
	if err := s.sender.SendBundle(bg, transferBundle); err != nil {
		t.Fatal(err)
	}
	if b, err := s.receiver.ReceiveBundle(bg); err != nil || !reflect.DeepEqual(b, transferBundle) {
		t.Fatalf("bundle: %v", err)
	}
	if err := s.receiver.SendDone(bg, true); err != nil {
		t.Fatal(err)
	}
	if r := wait.Recv(t, "done", done); r.err != nil || !r.restored {
		t.Errorf("done %v, %v", r.restored, r.err)
	}
}

func TestDoneIsTimedOnceTheBundleWent(t *testing.T) {
	s := connected(t, false)
	done := make(chan error, 1)
	go func() {
		_, err := s.sender.ReceiveDone(bg)
		done <- err
	}()
	if err := s.sender.SendBundle(bg, transferBundle); err != nil {
		t.Fatal(err)
	}
	readsWait(t, s.senderEnd, true)
	s.senderEnd.runOutReads()
	if err := wait.Recv(t, "the wait for done ends", done); !errors.Is(err, ErrTimedOut) {
		t.Errorf("got %v", err)
	}
}

func TestAStopEndsTheWaitForDone(t *testing.T) {
	s := connected(t, false)
	done := make(chan error, 1)
	go func() {
		_, err := s.sender.ReceiveDone(bg)
		done <- err
	}()
	readsWait(t, s.senderEnd, false)
	if err := s.receiver.SendStop(bg); err != nil {
		t.Fatal(err)
	}
	if err := wait.Recv(t, "the wait for done ends", done); !errors.Is(err, ErrStopped) {
		t.Errorf("got %v", err)
	}
}

// untilLeft is the receiver's UntilLeft under way, waiting for the sender.
func untilLeft(t *testing.T, s session) chan error {
	left := make(chan error, 1)
	go func() { left <- s.receiver.UntilLeft(bg) }()
	readsWait(t, s.receiverEnd, false)
	return left
}

// The receiver holding the bundle while its owner decides hears the sender leave.
func TestUntilLeftEndsOnAStop(t *testing.T) {
	s := connected(t, false)
	left := untilLeft(t, s)
	_ = s.sender.SendStop(bg)
	if err := wait.Recv(t, "UntilLeft ends", left); !errors.Is(err, ErrStopped) {
		t.Errorf("got %v", err)
	}
}

func TestUntilLeftEndsWhenThePeerCloses(t *testing.T) {
	s := connected(t, false)
	left := untilLeft(t, s)
	s.sender.Close()
	if err := wait.Recv(t, "UntilLeft ends", left); !errors.Is(err, ErrConnectionLost) {
		t.Errorf("got %v", err)
	}
}

// A record while nothing is expected is out of order: the session ends.
func TestUntilLeftEndsOnAnyOtherRecord(t *testing.T) {
	s := connected(t, false)
	left := untilLeft(t, s)
	_ = s.sender.SendDone(bg, true)
	if err := wait.Recv(t, "UntilLeft ends", left); !errors.Is(err, ErrMalformed) {
		t.Errorf("got %v", err)
	}
	if err := s.receiver.SendDone(bg, true); !errors.Is(err, ErrMalformed) {
		t.Errorf("after: %v", err)
	}
}

// Closing the channel ends the wait, as cancelling its context does.
func TestUntilLeftEndsWhenItsContextEnds(t *testing.T) {
	s := connected(t, false)
	ctx, cancel := context.WithCancel(bg)
	left := make(chan error, 1)
	go func() { left <- s.receiver.UntilLeft(ctx) }()
	readsWait(t, s.receiverEnd, false)
	cancel()
	if err := wait.Recv(t, "UntilLeft ends", left); !errors.Is(err, ErrConnectionLost) {
		t.Errorf("got %v", err)
	}
}

// A bundle of a newer version is refused, and the session stays up for the receiver to say so with a stop.
func TestANewerBundleLeavesRoomForAStop(t *testing.T) {
	s := connected(t, false)
	newer := transferBundle
	newer.Version = BundleVersion + 1
	if err := s.sender.SendBundle(bg, newer); err != nil {
		t.Fatal(err)
	}
	if _, err := s.receiver.ReceiveBundle(bg); !errors.Is(err, ErrUnsupported) {
		t.Errorf("bundle: %v", err)
	}
	if err := s.receiver.SendStop(bg); err != nil {
		t.Fatal(err)
	}
	if _, err := s.sender.ReceiveDone(bg); !errors.Is(err, ErrStopped) {
		t.Errorf("done: %v", err)
	}
}

func TestHelloNameIsCleaned(t *testing.T) {
	s := connected(t, false)
	_ = s.receiver.SendHello(bg, "New‮enohp\u0007")
	if name, err := s.sender.ReceiveHello(bg); err != nil || name != "Newenohp" {
		t.Errorf("%q, %v", name, err)
	}
	empty := connected(t, false)
	_ = empty.receiver.SendHello(bg, "​\u0000‭")
	if name, err := empty.sender.ReceiveHello(bg); err != nil || name != "" {
		t.Errorf("%q, %v", name, err)
	}
}

func TestAStopRacingABundleArrivesAfterIt(t *testing.T) {
	big := Bundle{Version: 1, Created: transferBundle.Created, Device: "Old phone",
		Parts: map[string]Part{"large": {Version: 1, Content: bytes.Repeat([]byte{0x42}, 2_000_000)}}}
	s := connected(t, true)
	// The bundle is queued first; the stop follows while its slow write is under way.
	sending := make(chan error, 1)
	go func() { sending <- s.sender.SendBundle(bg, big) }()
	wait.Recv(t, "the bundle's write is under way", s.slow.held)
	stopped := make(chan error, 1)
	go func() { stopped <- s.sender.SendStop(bg) }()
	wait.Until(t, "the stop is sent", func() bool { return s.sender.sending.Load() == 2 })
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
}

// A send is counted from its call until it returns, its turn included.
func TestASendUnderWayIsCounted(t *testing.T) {
	s := connected(t, true)
	sending := make(chan error, 1)
	go func() { sending <- s.sender.SendBundle(bg, transferBundle) }()
	wait.Recv(t, "the bundle's write is under way", s.slow.held)
	wait.Until(t, "the send is counted", func() bool { return s.sender.sending.Load() == 1 })
	close(s.slow.goOn)
	if err := wait.Recv(t, "the bundle is sent", sending); err != nil {
		t.Fatal(err)
	}
	if n := s.sender.sending.Load(); n != 0 {
		t.Errorf("%d sends counted after the send returned", n)
	}
}

func TestACancelledSendEndsTheSession(t *testing.T) {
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
}

// A context already ended sends nothing and ends the session.
func TestAnEndedContextSendsNothing(t *testing.T) {
	s := connected(t, false)
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if err := s.sender.SendStop(ctx); !errors.Is(err, ErrConnectionLost) {
		t.Errorf("got %v", err)
	}
	s.senderEnd.out.mu.Lock()
	queued := len(s.senderEnd.out.buf)
	s.senderEnd.out.mu.Unlock()
	if queued != 0 {
		t.Errorf("%d octets went", queued)
	}
}

func TestASecondConcurrentReceiveIsRefused(t *testing.T) {
	s := connected(t, false)
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := s.receiver.ReceiveHello(bg)
			errs <- err
		}()
	}
	// The second is refused at once, while the first still waits.
	if err := wait.Recv(t, "a receive ends", errs); !errors.Is(err, ErrMalformed) {
		t.Errorf("the second receive: %v", err)
	}
	readsWait(t, s.receiverEnd, true)
	s.receiverEnd.runOutReads()
	if err := wait.Recv(t, "the first receive ends", errs); !errors.Is(err, ErrTimedOut) {
		t.Errorf("the first receive: %v", err)
	}
}

func TestASendToAPeerThatStopsReadingTimesOut(t *testing.T) {
	s := connected(t, false)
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
}

func TestOversizeRecordIsRefusedBeforeBuffering(t *testing.T) {
	s := connected(t, false)
	before := s.receiverEnd.bytesRead()
	if err := s.sender.sendMessages(bg, [][]byte{header(2, MaxMessageSize+1), make([]byte, 1000)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.receiver.ReceiveBundle(bg); !errors.Is(err, ErrMalformed) {
		t.Errorf("got %v", err)
	}
	// The frame's length, the five octets of the header and the tag: nothing of the payload.
	if got := s.receiverEnd.bytesRead(); got != before+2+5+16 {
		t.Errorf("read %d octets", got-before)
	}
}

func TestUnknownRecordTypeIsRefused(t *testing.T) {
	for _, h := range [][]byte{header(9, 0), header(0, 0), header(4, 1), {2, 0, 0}} {
		s := connected(t, false)
		_ = s.sender.sendMessages(bg, [][]byte{h})
		if _, err := s.receiver.ReceiveBundle(bg); !errors.Is(err, ErrMalformed) {
			t.Errorf("%x: %v", h, err)
		}
	}
}

func TestARecordOfTheWrongTypeIsRefused(t *testing.T) {
	s := connected(t, false)
	_ = s.sender.SendDone(bg, true)
	if _, err := s.receiver.ReceiveBundle(bg); !errors.Is(err, ErrMalformed) {
		t.Errorf("got %v", err)
	}
}

func TestAPayloadMessageThatIsEmptyOrTooLongIsRefused(t *testing.T) {
	for _, messages := range [][][]byte{
		{header(1, 10), {}},
		{header(1, 3), []byte(`{"device":"x"}`)},
	} {
		s := connected(t, false)
		_ = s.sender.sendMessages(bg, messages)
		if _, err := s.receiver.ReceiveHello(bg); !errors.Is(err, ErrMalformed) {
			t.Errorf("got %v", err)
		}
	}
}

func TestARecordThatIsNotItsJSONIsRefused(t *testing.T) {
	for _, payload := range []string{`{"device":3}`, `[]`, `{"restored":"yes"}`, `x`} {
		s := connected(t, false)
		_ = s.sender.sendMessages(bg, [][]byte{header(1, len(payload)), []byte(payload)})
		if _, err := s.receiver.ReceiveHello(bg); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v", payload, err)
		}
	}
}

func TestCutStreamFails(t *testing.T) {
	s := connected(t, false)
	_ = s.sender.sendMessages(bg, [][]byte{header(2, 1000), bytes.Repeat([]byte{0x7B}, 100)})
	s.senderEnd.Close()
	if _, err := s.receiver.ReceiveBundle(bg); !errors.Is(err, ErrConnectionLost) {
		t.Errorf("got %v", err)
	}
}

func TestReceiveTimesOut(t *testing.T) {
	s := connected(t, false)
	received := make(chan error, 1)
	go func() {
		_, err := s.receiver.ReceiveBundle(bg)
		received <- err
	}()
	readsWait(t, s.receiverEnd, true)
	s.receiverEnd.runOutReads()
	if err := wait.Recv(t, "the receive ends", received); !errors.Is(err, ErrTimedOut) {
		t.Errorf("record: %v", err)
	}
	lonely, _ := streamPair()
	code := GeneratePairingCode(RoleSends, "x")
	shaken := make(chan error, 1)
	go func() {
		_, err := Connect(bg, lonely, code, true, Times{})
		shaken <- err
	}()
	readsWait(t, lonely, true)
	lonely.runOutReads()
	if err := wait.Recv(t, "the handshake ends", shaken); !errors.Is(err, ErrTimedOut) {
		t.Errorf("handshake: %v", err)
	}
}

func TestRecordsReadArbitraryBytesWithoutCrashing(t *testing.T) {
	for round := range 200 {
		s := connected(t, false)
		if round%2 == 0 {
			// Raw bytes on the wire: frames that do not open.
			junk := make([]byte, mrand.IntN(400))
			for i := range junk {
				junk[i] = byte(mrand.Uint32())
			}
			_, _ = s.senderEnd.Write(junk)
		} else {
			// Messages that open, with arbitrary records in them.
			var messages [][]byte
			for range 1 + mrand.IntN(4) {
				if mrand.IntN(2) == 0 {
					messages = append(messages, header(byte(mrand.IntN(6)), mrand.IntN(301)))
				} else {
					m := make([]byte, mrand.IntN(300))
					for i := range m {
						m[i] = byte(mrand.Uint32())
					}
					messages = append(messages, m)
				}
			}
			_ = s.sender.sendMessages(bg, messages)
		}
		s.senderEnd.Close()
		var err error
		switch round % 3 {
		case 0:
			_, err = s.receiver.ReceiveBundle(bg)
		case 1:
			_, err = s.receiver.ReceiveHello(bg)
		default:
			_, err = s.receiver.ReceiveDone(bg)
		}
		if err != nil && !isSetupError(err) {
			t.Fatalf("not a setup error: %v", err)
		}
	}
}
