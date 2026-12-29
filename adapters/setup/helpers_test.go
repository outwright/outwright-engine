// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

// The shared pieces of the scenarios: Argon2 costs, vectors, a fake link, a loopback listener and a
// connected pair of channels.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
)

// phoneWrittenPassphrase opens testdata/swift-written.outwright-setup, a file the phone made.
const phoneWrittenPassphrase = "abacus-abdomen-abdominal-abide-abiding-ability"

var small = Argon2Parameters{Passes: 1, Lanes: 1, MemoryExponent: 10}

func testBundle(version int, parts map[string]Part) Bundle {
	if parts == nil {
		parts = map[string]Part{
			"accounts": {Version: 1, Content: []byte(`{"a":1}`)},
			"keys":     {Version: 1, Content: []byte(`{"k":2}`)},
		}
	}
	return Bundle{Version: version, Created: time.Unix(1_800_000_000, 0).UTC(), Device: "Test phone", Parts: parts}
}

// generated is eight random words of the list as typed, as a passphrase an older version made reads.
func generated(t testing.TB) Passphrase {
	t.Helper()
	words, err := WordList()
	if err != nil {
		t.Fatal(err)
	}
	chosen := make([]string, 0, PassphraseWords)
	for len(chosen) < PassphraseWords {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(words))))
		if err != nil {
			t.Fatal(err)
		}
		if w := words[n.Int64()]; !strings.Contains(w, "-") {
			chosen = append(chosen, w)
		}
	}
	return typed(t, strings.Join(chosen, "-"))
}

func typed(t testing.TB, s string) Passphrase {
	t.Helper()
	p, err := ParsePassphrase(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// sealedPlain is plain sealed as a file by a writer that checks nothing.
func sealedPlain(t testing.TB, plain []byte, pass Passphrase) []byte {
	t.Helper()
	file, err := SealMessage(plain, []byte(pass.Display()), small)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

// bundleJSON encodes without the writer's checks, with the same date format.
func bundleJSON(t testing.TB, parts map[string]Part) []byte {
	t.Helper()
	raw := map[string]any{"version": 1, "created": "2027-01-15T08:00:00Z", "device": "x", "parts": map[string]any{}}
	ps := raw["parts"].(map[string]any)
	for name, p := range parts {
		ps[name] = map[string]any{"version": p.Version, "content": p.Content}
	}
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// isSetupError is true for an error of this package: a reader fails with nothing else.
func isSetupError(err error) bool {
	var e Error
	return errors.As(err, &e)
}

// goWrittenBundle is a bundle as the engine writes one, a seed of the fuzz test.
func goWrittenBundle() Bundle {
	return Bundle{Version: 1, Created: time.Date(2026, 11, 19, 8, 0, 0, 0, time.UTC), Device: "Outwright on a Mac",
		Parts: map[string]Part{
			"accounts":      {Version: 1, Title: "Accounts", Content: []byte(`{"accounts":[]}`)},
			"subscriptions": {Version: 1, Title: "Subscriptions", Content: []byte(`{"calendars":[]}`)},
			"future":        {Version: 7, Content: []byte(`{"x":true}`)},
		}}
}

// fast and tiny are small Argon2 costs, so a test does not spend seconds deriving a key.
var (
	fast       = Argon2Parameters{Passes: 1, Lanes: 1, MemoryExponent: 10}
	tiny       = Argon2Parameters{Passes: 1, Lanes: 1, MemoryExponent: 3}
	passphrase = []byte("correct horse battery staple")
)

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.Join(strings.Fields(s), ""))
	if err != nil {
		t.Fatalf("hex: %v", err)
	}
	return b
}

func repeat(b byte, n int) []byte { return bytes.Repeat([]byte{b}, n) }

// splitMix64 is a small seeded generator, so a failing property test can be run again.
type splitMix64 uint64

func (s *splitMix64) next() uint64 {
	*s += 0x9e3779b97f4a7c15
	m := uint64(*s)
	m = (m ^ (m >> 30)) * 0xbf58476d1ce4e5b9
	m = (m ^ (m >> 27)) * 0x94d049bb133111eb
	return m ^ (m >> 31)
}

func (s *splitMix64) bytes(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(s.next())
	}
	return out
}

// rfc9580GCMSample is RFC 9580 Appendix A.11's message.
func rfc9580GCMSample(t *testing.T) []byte {
	t.Helper()
	skesk := unhex(t, `
		c3 3c 06 1a 07 03 0b 03 08 e9 d3 97 85 b2 07 00 08 ff b4 2e 7c 48 3e f4 88 44 57 cb 37 26 b9 b3
		db 9f f7 76 e5 f4 d9 a4 09 52 e2 44 72 98 85 1a bf ff 75 26 df 2d d5 54 41 75 79 a7 79 9f`)
	seipd := unhex(t, `
		d2 69 02 07 03 06 fc b9 44 90 bc b9 8b bd c9 d1 06 c6 09 02 66 94 0f 72 e8 9e dc 21 b5 59 6b 15
		76 b1 01 ed 0f 9f fc 6f c6 d6 5b bf d2 4d cd 07 90 96 6e 6d 1e 85 a3 00 53 78 4c b1 d8 b6 a0 69
		9e f1 21 55 a7 b2 ad 62 58 53 1b 57 65 1f d7 77 79 12 fa 95 e3 5d 9b 40 21 6f 69 a4 c2 48 db 28
		ff 43 31 f1 63 29 07 39 9e 6f f9`)
	return append(slices.Clone(skesk), seipd...)
}

func mustPacket(t testing.TB, typ byte, body []byte) []byte {
	t.Helper()
	p, err := writePacket(typ, body)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func concat(parts ...[]byte) []byte { return slices.Concat(parts...) }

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

func isReset(err error) bool {
	var op *net.OpError
	return errors.As(err, &op)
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

// begunAt is a stream that connected at at.
type begunAt struct {
	Stream
	at time.Time
}

func (b begunAt) Began() time.Time { return b.at }

var (
	noisePSK      = repeat(7, 32)
	noisePrologue = []byte("outwright-pairing")
)

type noiseVector struct {
	PSK                  string `json:"psk"`
	Prologue             string `json:"prologue"`
	InitiatorEphemeral   string `json:"initiatorEphemeral"`
	ResponderEphemeral   string `json:"responderEphemeral"`
	Message1             string `json:"message1"`
	Message2             string `json:"message2"`
	InitiatorToResponder []struct {
		Plaintext, Ciphertext string
	} `json:"initiatorToResponder"`
	ResponderToInitiator []struct {
		Plaintext, Ciphertext string
	} `json:"responderToInitiator"`
}

func handshakes(t testing.TB, responderPSK, responderPrologue []byte) (*NoiseHandshake, *NoiseHandshake) {
	t.Helper()
	i, err := NewNoiseHandshake(true, noisePSK, noisePrologue, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewNoiseHandshake(false, responderPSK, responderPrologue, nil)
	if err != nil {
		t.Fatal(err)
	}
	return i, r
}

func connectedTransports(t testing.TB) (*NoiseTransport, *NoiseTransport) {
	t.Helper()
	i, r := handshakes(t, noisePSK, noisePrologue)
	m1, err := i.WriteMessage()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ReadMessage(m1); err != nil {
		t.Fatal(err)
	}
	m2, err := r.WriteMessage()
	if err != nil {
		t.Fatal(err)
	}
	if err := i.ReadMessage(m2); err != nil {
		t.Fatal(err)
	}
	a, err := i.Split()
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.Split()
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

const (
	seipdType   = 18
	literalType = 11
)

// partiallyEncoded is body as one packet in partial lengths: a 512-octet part, 256-octet parts while more than 256
// are left, and a final definite length.
func partiallyEncoded(t testing.TB, typ byte, body []byte) []byte {
	t.Helper()
	out := append([]byte{0xC0 | typ, 0xE9}, body[:min(512, len(body))]...)
	rest := body[min(512, len(body)):]
	for len(rest) > 256 {
		out = append(append(out, 0xE8), rest[:256]...)
		rest = rest[256:]
	}
	return append(out, mustPacket(t, typ, rest)[1:]...)
}

// codeText is the text of a code whose binary is b, as a newer or broken writer would make it.
func codeText(b []byte) string { return "OWSETUP:" + base64.RawURLEncoding.EncodeToString(b) }

// streamPair is two ends of an in-memory Stream, for testing a move without a network, as the phone's
// SetupStreamPair. Each direction is buffered: a write returns once its octets are queued.
func streamPair() (*pairEnd, *pairEnd) {
	one, other := newPipe(), newPipe()
	return &pairEnd{in: one, out: other}, &pairEnd{in: other, out: one}
}

// pipe is one direction: what was written and not yet read, with the reader's and writer's deadlines. It keeps no
// clock: a deadline passes only when the test runs it out (runOutReads, runOutWrites), and a new deadline set after
// that is a fresh one.
type pipe struct {
	mu               sync.Mutex
	buf              []byte
	read             int
	closed           bool
	stalled          bool
	readDeadline     time.Time
	writeDeadline    time.Time
	readRanOut       bool
	writeRanOut      bool
	readers, writers int
	wake             chan struct{}
}

func newPipe() *pipe { return &pipe{wake: make(chan struct{})} }

// signal wakes every waiter; the caller holds mu.
func (p *pipe) signal() {
	close(p.wake)
	p.wake = make(chan struct{})
}

// wait waits for a change, counted in waiters while it does; false once the deadline has been run out. The caller
// holds mu, which wait gives up while it waits and takes again.
func (p *pipe) wait(deadline time.Time, ranOut bool, waiters *int) bool {
	if !deadline.IsZero() && ranOut {
		return false
	}
	wake := p.wake
	*waiters++
	p.mu.Unlock()
	<-wake
	p.mu.Lock()
	*waiters--
	return true
}

func (p *pipe) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.signal()
}

// pairEnd is one end. Close cuts the stream both ways: what was already sent can still be read, then a read ends
// with io.EOF.
type pairEnd struct {
	in, out *pipe
}

func (e *pairEnd) Read(b []byte) (int, error) {
	p := e.in
	p.mu.Lock()
	defer p.mu.Unlock()
	for {
		if len(p.buf) > 0 && len(b) > 0 {
			n := copy(b, p.buf)
			p.buf = p.buf[n:]
			p.read += n
			p.signal()
			return n, nil
		}
		if p.closed {
			return 0, io.EOF
		}
		if !p.wait(p.readDeadline, p.readRanOut, &p.readers) {
			return 0, os.ErrDeadlineExceeded
		}
	}
}

func (e *pairEnd) Write(b []byte) (int, error) {
	p := e.out
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.stalled && !p.closed {
		if !p.wait(p.writeDeadline, p.writeRanOut, &p.writers) {
			return 0, os.ErrDeadlineExceeded
		}
	}
	if p.closed {
		return 0, io.ErrClosedPipe
	}
	p.buf = append(p.buf, b...)
	p.signal()
	return len(b), nil
}

func (e *pairEnd) Close() error {
	e.in.close()
	e.out.close()
	return nil
}

func (e *pairEnd) SetReadDeadline(t time.Time) error {
	e.in.mu.Lock()
	defer e.in.mu.Unlock()
	e.in.readDeadline, e.in.readRanOut = t, false
	e.in.signal()
	return nil
}

func (e *pairEnd) SetWriteDeadline(t time.Time) error {
	e.out.mu.Lock()
	defer e.out.mu.Unlock()
	// One already past ends a write at once, as a connection's does.
	e.out.writeDeadline, e.out.writeRanOut = t, !t.IsZero() && !t.After(time.Now())
	e.out.signal()
	return nil
}

// runOutReads runs this end's read deadline out, as if its time had passed: a read waiting with one ends.
func (e *pairEnd) runOutReads() {
	e.in.mu.Lock()
	defer e.in.mu.Unlock()
	e.in.readRanOut = true
	e.in.signal()
}

// runOutWrites runs this end's write deadline out: a write waiting with one ends.
func (e *pairEnd) runOutWrites() {
	e.out.mu.Lock()
	defer e.out.mu.Unlock()
	e.out.writeRanOut = true
	e.out.signal()
}

// readWaiting is whether a read on this end waits for octets, and whether it has a deadline.
func (e *pairEnd) readWaiting() (waiting, timed bool) {
	e.in.mu.Lock()
	defer e.in.mu.Unlock()
	return e.in.readers > 0, !e.in.readDeadline.IsZero()
}

// writeWaiting is whether a write on this end waits for the other to read, and whether it has a deadline.
func (e *pairEnd) writeWaiting() (waiting, timed bool) {
	e.out.mu.Lock()
	defer e.out.mu.Unlock()
	return e.out.writers > 0, !e.out.writeDeadline.IsZero()
}

// bytesRead is how many octets this end's reads have returned.
func (e *pairEnd) bytesRead() int {
	e.in.mu.Lock()
	defer e.in.mu.Unlock()
	return e.in.read
}

// stopReading stops this end reading, as a peer that hangs would: a write to it waits until the stream is closed
// or its deadline is run out.
func (e *pairEnd) stopReading() {
	e.in.mu.Lock()
	defer e.in.mu.Unlock()
	e.in.stalled = true
	e.in.signal()
}

// slowLink holds a large write until the test lets it go, as a slow network would, so a small write after it could
// overtake it: held says a large write is held, and go on lets it go.
type slowLink struct {
	*pairEnd
	held chan struct{}
	goOn chan struct{}
}

func (s slowLink) Write(b []byte) (int, error) {
	if len(b) > 10_000 {
		s.held <- struct{}{}
		<-s.goOn
	}
	return s.pairEnd.Write(b)
}

// cancelledLink is a link whose write has reached the other side when its context is cancelled, and
// returns only once the cancel has been acted on: the write told to end, or the link closed.
type cancelledLink struct {
	Stream
	cancel  context.CancelFunc
	went    *atomic.Bool
	actedOn chan struct{}
	once    *sync.Once
}

func newCancelledLink(s Stream, cancel context.CancelFunc) cancelledLink {
	return cancelledLink{Stream: s, cancel: cancel, went: &atomic.Bool{}, actedOn: make(chan struct{}), once: &sync.Once{}}
}

func (l cancelledLink) acted() {
	if l.went.Load() {
		l.once.Do(func() { close(l.actedOn) })
	}
}

func (l cancelledLink) Write(b []byte) (int, error) {
	n, err := l.Stream.Write(b)
	if l.went.CompareAndSwap(false, true) {
		l.cancel()
		select {
		case <-l.actedOn:
		case <-wait.Timeout():
			return n, errors.New("the cancel did nothing to the stream")
		}
	}
	return n, err
}

func (l cancelledLink) SetWriteDeadline(t time.Time) error {
	err := l.Stream.SetWriteDeadline(t)
	l.acted()
	return err
}

func (l cancelledLink) Close() error {
	err := l.Stream.Close()
	l.acted()
	return err
}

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
	r := wait.Recv(t, "the sender connected", done)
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
		"large": {Version: 1, Content: bytes.Repeat([]byte{0x41}, 70_000)},
	}}

var bg = context.Background()

// receiveUneven reads n octets in chunks of uneven sizes, so a read never lines up with a write.
func receiveUneven(s Stream, n int) ([]byte, error) {
	var out []byte
	sizes := []int{1, 4093, 17, 3000}
	for turn := 0; len(out) < n; turn++ {
		chunk := make([]byte, min(sizes[turn%len(sizes)], n-len(out)))
		if _, err := io.ReadFull(s, chunk); err != nil {
			return out, err
		}
		out = append(out, chunk...)
	}
	return out, nil
}
