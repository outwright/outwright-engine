// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Record types (the setup file's format, "The records").
const (
	recordHello  = 1
	recordBundle = 2
	recordDone   = 3
	recordStop   = 4
	// recordApprove is the receiver's ask, between the bundle and done, for its owner's sign-in
	// to be approved on the sender (version 2).
	recordApprove = 5
	// recordCodeShare is the sending side's CPace share for the confirmation code (version 2).
	recordCodeShare = 6
	// recordCodeConfirm is the sending side's tag that it holds the code's key (version 2).
	recordCodeConfirm = 7

	recordHeaderSize = 5
	// maxRecordMessage is the most plaintext one transport message carries.
	maxRecordMessage = NoiseMaxMessage - noiseTagSize
)

// recordCap is the longest payload of a record type; ok is false for a type there is none of.
func recordCap(typ byte) (int, bool) {
	switch typ {
	case recordHello:
		return 16 * 1024, true
	case recordCodeShare:
		// What the sender's parts offer: a part may list many short marks.
		return 256 * 1024, true
	case recordDone, recordApprove, recordCodeConfirm:
		return 4 * 1024, true
	case recordBundle:
		return MaxMessageSize, true
	case recordStop:
		return 0, true
	}
	return 0, false
}

// timing is when a receive's time starts: now, when this side's bundle went, or never.
type timing int

const (
	timedNow timing = iota
	timedFromBundle
	untimed
)

// Channel is an established move: records over Noise transport messages over a Stream, as
// SetupChannel.swift has it.
//
// On the wire every Noise message is its length (2 octets, big-endian) and the message. A record
// is a message of exactly five octets, type(1) length(4, big-endian), then its payload in messages
// of 1 to 65 519 octets that add up to the length. The header is checked (a known type, a length
// within its type's cap) before any payload is read. Every write and wait is timed (a wait for
// done only once the bundle went, UntilLeft never); any failure ends the session and later calls
// fail with the same error. A call whose ctx ends closes the session with ErrConnectionLost,
// but for a send: one whose record had gone whole is sent, one not begun sends nothing and is
// ErrConnectionLost, and either way the session stays up for a stop.
type Channel struct {
	stream    Stream
	transport *NoiseTransport
	timeout   time.Duration

	// writeMu holds a write from sealing to the stream, so records reach it in the order they
	// were sealed and another send never lands between a record's messages.
	writeMu sync.Mutex
	// sending is how many sends are under way, waiting for their turn or writing; tests wait on
	// it to know a send is in.
	sending atomic.Int32

	mu    sync.Mutex
	ended error
	// receiving is one receive under way: two would take each other's messages.
	receiving bool
	// bundleSent is this side's bundle gone; until then a wait for done is not timed.
	bundleSent bool
	// waitingFromBundle is a wait for done under way, whose time starts when the bundle goes.
	waitingFromBundle bool
	// approved is the receiver's approve taken: one only, and the wait for done is then timed by
	// its expiry (approveWait) instead of the timeout.
	approved    bool
	approveWait time.Duration
	// timedNext is TimeTheWait asked for: an untimed receive is timed after all.
	timedNext bool

	// codeMu guards the confirmation code's exchange: this side's run, the other side's share and
	// the session's key once both shares are known.
	codeMu      sync.Mutex
	code        *codeKey
	senderShare []byte
	codeKeyed   []byte
	shares      [2][]byte
}

// Close ends the session and the stream under it.
func (c *Channel) Close() { c.finish(ErrConnectionLost) }

// finish ends the session on the first failure; every later call fails with the same error.
func (c *Channel) finish(err error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended == nil {
		c.ended = err
		_ = c.stream.Close()
	}
	return c.ended
}

func (c *Channel) endedErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ended
}

type helloRecord struct {
	Device *string                    `json:"device"`
	Code   *codeProof                 `json:"code,omitempty"`
	Parts  map[string]json.RawMessage `json:"parts,omitempty"`
}

// codeProof is the receiving side's CPace share and its tag that it holds the code's key.
type codeProof struct {
	Share []byte `json:"share"`
	Tag   []byte `json:"tag"`
}

// shareRecord is the code offer: the sending side's share, and each part's data for the receiving
// side's part of the same name.
type shareRecord struct {
	Share []byte                     `json:"share"`
	Parts map[string]json.RawMessage `json:"parts,omitempty"`
}

type confirmRecord struct {
	Tag []byte `json:"tag"`
}

type doneRecord struct {
	Restored *bool `json:"restored"`
	SignedIn *bool `json:"signedIn,omitempty"`
}

type approveRecord struct {
	URI       *string `json:"uri"`
	UserCode  string  `json:"userCode,omitempty"`
	ExpiresIn *int    `json:"expiresIn"`
	Account   string  `json:"account,omitempty"`
}

const (
	// maxApproveWait bounds the wait for done after an approve, whatever its expiry says.
	maxApproveWait = 30 * time.Minute
	// approveMargin is the device grant's longest poll interval, beyond the code's life.
	approveMargin = time.Minute
	// maxApproveText bounds an approve's page and code.
	maxApproveText = 2048
)

// Hello is the receiver's first record: its device name, and each part's data for the sender's
// part of the same name. Code is, on SendHello, the code its owner typed from the sender's screen:
// it is never sent, only proved (cpace.go); proof is what a received hello carries of it.
type Hello struct {
	Device string
	Code   string
	Parts  map[string]json.RawMessage
	proof  *codeProof
}

// Approve is the receiver asking the sender's owner to approve a sign-in on a page (RFC 8628):
// the page, the code to type there when the page does not carry it, and how long it is good for.
type Approve struct {
	URI       string
	UserCode  string
	ExpiresIn int
	// Account is the address of the account the sign-in is for, shown to the sender's owner.
	Account string
}

// Done is the receiver's last record: whether it restored the setup, and whether a sign-in it
// asked to be approved went through (nil when it asked none).
type Done struct {
	Restored bool
	SignedIn *bool
}

// SendHello is the receiver's first record; the device name is cut to MaxDevice octets.
func (c *Channel) SendHello(ctx context.Context, h Hello) error {
	name := cutText(h.Device, MaxDevice)
	proof, err := c.proveCode(h.Code)
	if err != nil {
		return c.finish(err)
	}
	payload, err := json.Marshal(helloRecord{Device: &name, Code: proof, Parts: h.Parts})
	if err != nil {
		return ErrMalformed
	}
	return c.send(ctx, recordHello, payload)
}

// ReceiveHello is the receiver's hello, its device name cleaned of control and format characters
// and cut to MaxDevice octets (possibly empty). It is waited for wait, or the session's timeout
// when wait is 0. Hostile.
func (c *Channel) ReceiveHello(ctx context.Context, wait time.Duration) (Hello, error) {
	_, payload, err := c.receive(ctx, timedNow, wait, recordHello)
	if err != nil {
		return Hello{}, err
	}
	var hello helloRecord
	if json.Unmarshal(payload, &hello) != nil || hello.Device == nil ||
		(hello.Code != nil && (len(hello.Code.Share) != shareSize || len(hello.Code.Tag) != tagSize)) {
		return Hello{}, c.finish(ErrMalformed)
	}
	return Hello{Device: cutText(cleanText(*hello.Device), MaxDevice), Parts: hello.Parts, proof: hello.Code}, nil
}

// OfferCode is the sending side's start of the confirmation code's exchange: its CPace share,
// sent at once, the code itself never, and the parts' data for the receiving side.
func (c *Channel) OfferCode(ctx context.Context, code string, parts map[string]json.RawMessage) error {
	k, err := newCodeKey(code, c.transport.binding)
	if err != nil {
		return c.finish(err)
	}
	c.codeMu.Lock()
	c.code = k
	c.codeMu.Unlock()
	payload, err := json.Marshal(shareRecord{Share: k.share, Parts: parts})
	if err != nil {
		return c.finish(ErrMalformed)
	}
	return c.send(ctx, recordCodeShare, payload)
}

// Binding is the handshake's transcript hash.
func (c *Channel) Binding() []byte { return slices.Clone(c.transport.binding) }

// ReceiveCodeOffer is the receiving side taking the sending side's share, for its hello's proof,
// and the parts' data. Hostile.
func (c *Channel) ReceiveCodeOffer(ctx context.Context) (map[string]json.RawMessage, error) {
	_, payload, err := c.receive(ctx, timedNow, 0, recordCodeShare)
	if err != nil {
		return nil, err
	}
	var r shareRecord
	if json.Unmarshal(payload, &r) != nil || len(r.Share) != shareSize {
		return nil, c.finish(ErrMalformed)
	}
	c.codeMu.Lock()
	c.senderShare = r.Share
	c.codeMu.Unlock()
	return r.Parts, nil
}

// proveCode is the receiving side's proof of the code for its hello: nil when no share came (a
// hello sent without the exchange, which the sending side refuses).
func (c *Channel) proveCode(code string) (*codeProof, error) {
	c.codeMu.Lock()
	defer c.codeMu.Unlock()
	if c.senderShare == nil {
		return nil, nil
	}
	k, err := newCodeKey(code, c.transport.binding)
	if err != nil {
		return nil, err
	}
	key, err := k.key(c.senderShare, c.senderShare, k.share)
	if err != nil {
		return nil, err
	}
	c.codeKeyed, c.shares = key, [2][]byte{c.senderShare, k.share}
	return &codeProof{Share: k.share, Tag: confirmTag(key, "receiver", c.senderShare, k.share)}, nil
}

// ConfirmCode is the sending side checking a hello's proof of the code it showed: when the receiving
// side holds the same key it sends its own tag and the move goes on; otherwise ErrWrongCode, and the
// session stays up for a stop.
func (c *Channel) ConfirmCode(ctx context.Context, h Hello) error {
	c.codeMu.Lock()
	k := c.code
	c.codeMu.Unlock()
	if k == nil || h.proof == nil {
		return ErrWrongCode
	}
	key, err := k.key(h.proof.Share, k.share, h.proof.Share)
	if err != nil {
		// A share that is no element: a tag of no key goes, so the other side says a wrong code too.
		noKey := make([]byte, tagSize)
		_, _ = rand.Read(noKey)
		if payload, err := json.Marshal(confirmRecord{Tag: noKey}); err == nil {
			_ = c.send(ctx, recordCodeConfirm, payload)
		}
		return ErrWrongCode
	}
	// This side's tag goes whether or not the other's holds, so the other side can tell a wrong code
	// from a stop; it says nothing of the code to a side without its key.
	payload, err := json.Marshal(confirmRecord{Tag: confirmTag(key, "sender", k.share, h.proof.Share)})
	if err != nil {
		return c.finish(ErrMalformed)
	}
	if err := c.send(ctx, recordCodeConfirm, payload); err != nil {
		return err
	}
	if !hmac.Equal(confirmTag(key, "receiver", k.share, h.proof.Share), h.proof.Tag) {
		return ErrWrongCode
	}
	return nil
}

// ReceiveConfirm is the receiving side's wait for the sending side's tag, untimed while its owner
// may still be asked on the other device, and its check: ErrWrongCode when the other side does not
// hold the code's key. The sending side leaving meanwhile ends it.
func (c *Channel) ReceiveConfirm(ctx context.Context) error {
	_, payload, err := c.receive(ctx, untimed, 0, recordCodeConfirm)
	if err != nil {
		return err
	}
	var r confirmRecord
	if json.Unmarshal(payload, &r) != nil || len(r.Tag) != tagSize {
		return c.finish(ErrMalformed)
	}
	c.codeMu.Lock()
	key, shares := c.codeKeyed, c.shares
	c.codeMu.Unlock()
	if key == nil || !hmac.Equal(confirmTag(key, "sender", shares[0], shares[1]), r.Tag) {
		return c.finish(ErrWrongCode)
	}
	return nil
}

// SendApprove asks the sender's owner to approve a sign-in on a page.
func (c *Channel) SendApprove(ctx context.Context, a Approve) error {
	uri, expires := a.URI, a.ExpiresIn
	payload, err := json.Marshal(approveRecord{URI: &uri, UserCode: a.UserCode, ExpiresIn: &expires, Account: a.Account})
	if err != nil {
		return ErrMalformed
	}
	return c.send(ctx, recordApprove, payload)
}

// SendBundle sends the bundle; a wait for done is timed from when it went.
func (c *Channel) SendBundle(ctx context.Context, b Bundle) error {
	// The bundle is made under the write lock: a stop sent after this call began goes after it.
	c.sending.Add(1)
	defer c.sending.Add(-1)
	c.writeMu.Lock()
	payload, err := b.Encode()
	if err == nil {
		err = c.sendLocked(ctx, recordMessages(recordBundle, payload))
	}
	c.writeMu.Unlock()
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bundleSent = true
	if c.waitingFromBundle {
		_ = c.stream.SetReadDeadline(time.Now().Add(c.timeout))
	}
	return nil
}

// ReceiveBundle is the bundle the other side sent. One of a newer version is ErrUnsupported and
// leaves the session up, so this side can still say so with SendStop; any other failure ends it.
func (c *Channel) ReceiveBundle(ctx context.Context) (Bundle, error) {
	_, payload, err := c.receive(ctx, timedNow, 0, recordBundle)
	if err != nil {
		return Bundle{}, err
	}
	b, err := DecodeBundle(payload)
	if errors.Is(err, ErrUnsupported) {
		return Bundle{}, err
	}
	if err != nil {
		return Bundle{}, c.finish(err)
	}
	return b, nil
}

// SendDone is the receiver's last record.
func (c *Channel) SendDone(ctx context.Context, d Done) error {
	payload, err := json.Marshal(doneRecord{Restored: &d.Restored, SignedIn: d.SignedIn})
	if err != nil {
		return ErrMalformed
	}
	return c.send(ctx, recordDone, payload)
}

// ReceiveDone is the receiver's done. The sender may wait for it from before it sends the bundle,
// so the other side leaving (a stop, a dropped link) shows at once: the wait is timed only from
// when this side's bundle went. An approve meanwhile is out of order.
func (c *Channel) ReceiveDone(ctx context.Context) (bool, error) {
	_, payload, err := c.receive(ctx, timedFromBundle, 0, recordDone)
	if err != nil {
		return false, err
	}
	d, err := c.readDone(payload)
	return d.Restored, err
}

// ReceiveAfterBundle is the receiver's next record after the bundle: one approve, or its done.
// It may be waited for from before the bundle goes, as ReceiveDone; an approve before the bundle
// went, a second one, or one whose page is not https is out of order and ends the session. After an
// approve, the wait for done is timed by its expiry (at most 30 minutes). Hostile.
func (c *Channel) ReceiveAfterBundle(ctx context.Context) (*Approve, *Done, error) {
	typ, payload, err := c.receive(ctx, timedFromBundle, 0, recordDone, recordApprove)
	if err != nil {
		return nil, nil, err
	}
	if typ == recordDone {
		c.mu.Lock()
		sent := c.bundleSent
		c.mu.Unlock()
		if !sent {
			// Done says the bundle was brought in: before it went, it is out of order.
			return nil, nil, c.finish(ErrMalformed)
		}
		d, err := c.readDone(payload)
		if err != nil {
			return nil, nil, err
		}
		return nil, &d, nil
	}
	var a approveRecord
	c.mu.Lock()
	inOrder := c.bundleSent && !c.approved
	c.approved = true
	c.mu.Unlock()
	if !inOrder || json.Unmarshal(payload, &a) != nil || a.URI == nil || a.ExpiresIn == nil || *a.ExpiresIn <= 0 ||
		len(*a.URI) > maxApproveText || len(a.UserCode) > maxApproveText || len(a.Account) > maxApproveText || !httpsURL(*a.URI) {
		return nil, nil, c.finish(ErrMalformed)
	}
	c.mu.Lock()
	// The receiver learns the code ran out only at its next poll, up to a poll's longest interval
	// later, and then says done: the wait lasts that and a record's time beyond the code's life.
	c.approveWait = min(time.Duration(min(*a.ExpiresIn, int(maxApproveWait/time.Second)))*time.Second, maxApproveWait) +
		approveMargin + c.timeout
	c.mu.Unlock()
	return &Approve{URI: *a.URI, UserCode: cleanText(a.UserCode), ExpiresIn: *a.ExpiresIn, Account: cleanText(a.Account)}, nil, nil
}

func (c *Channel) readDone(payload []byte) (Done, error) {
	var done doneRecord
	if json.Unmarshal(payload, &done) != nil || done.Restored == nil {
		return Done{}, c.finish(ErrMalformed)
	}
	return Done{Restored: *done.Restored, SignedIn: done.SignedIn}, nil
}

// httpsURL is an absolute https URL with a host.
func httpsURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != ""
}

// UntilLeft is the receiver holding the bundle while its owner decides: it waits, untimed, for the
// other side to leave and is why (ErrStopped for a stop, a dropped link's error otherwise). Any
// record that comes meanwhile is out of order and ends the session. Closing the channel, or ctx
// ending, ends the wait.
func (c *Channel) UntilLeft(ctx context.Context) error {
	_, _, err := c.receive(ctx, untimed, 0, recordStop)
	if err == nil {
		return ErrStopped
	}
	return err
}

// TimeTheWait gives a receive under way, untimed until now, the session's timeout from now.
// One not begun yet is timed when it begins.
func (c *Channel) TimeTheWait() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended == nil && c.receiving {
		_ = c.stream.SetReadDeadline(time.Now().Add(c.timeout))
		return
	}
	c.timedNext = true
}

// SendStop tells the other side the owner cancelled.
func (c *Channel) SendStop(ctx context.Context) error {
	return c.send(ctx, recordStop, nil)
}

func (c *Channel) send(ctx context.Context, typ byte, payload []byte) error {
	return c.sendMessages(ctx, recordMessages(typ, payload))
}

// recordMessages is a record's header and payload as transport messages; nil when the payload is
// over its type's cap.
func recordMessages(typ byte, payload []byte) [][]byte {
	if limit, _ := recordCap(typ); len(payload) > limit {
		return nil
	}
	messages := [][]byte{binary.BigEndian.AppendUint32([]byte{typ}, uint32(len(payload)))}
	for start := 0; start < len(payload); start += maxRecordMessage {
		messages = append(messages, payload[start:min(start+maxRecordMessage, len(payload))])
	}
	return messages
}

// sendMessages seals the messages in order and writes them as one, after the writes before it. A
// write that does not finish within the timeout ends the session.
func (c *Channel) sendMessages(ctx context.Context, messages [][]byte) error {
	c.sending.Add(1)
	defer c.sending.Add(-1)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.sendLocked(ctx, messages)
}

// sendLocked is sendMessages with writeMu held; no messages is a payload over its cap.
func (c *Channel) sendLocked(ctx context.Context, messages [][]byte) error {
	if messages == nil {
		return ErrTooLarge
	}
	if err := c.endedErr(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		// Nothing of the record went: the session stays up for a stop.
		return ErrConnectionLost
	}
	var wire []byte
	for _, m := range messages {
		sealed, err := c.transport.Seal(m)
		if err != nil {
			return c.finish(err)
		}
		wire = binary.BigEndian.AppendUint16(wire, uint16(len(sealed)))
		wire = append(wire, sealed...)
	}
	if err := c.stream.SetWriteDeadline(time.Now().Add(c.timeout)); err != nil {
		return c.finish(ErrConnectionLost)
	}
	// ctx ending cuts the write short and nothing more: a record that had gone whole leaves the
	// session up, so what follows it (a stop) still reaches the other side.
	cut := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(cut)
		_ = c.stream.SetWriteDeadline(time.Now())
	})
	_, err := c.stream.Write(wire)
	if !stop() {
		// Done before the next write sets its own deadline.
		<-cut
	}
	switch {
	case err != nil && ctx.Err() != nil:
		return c.finish(ErrConnectionLost)
	case err != nil:
		return c.finish(streamError(err))
	}
	return nil
}

// receive is the type and payload of the next record, which must be of an expected type; a stop
// record is ErrStopped. It is timed as when says, a timedNow wait for wait when that is not 0.
func (c *Channel) receive(ctx context.Context, when timing, wait time.Duration, expected ...byte) (byte, []byte, error) {
	c.mu.Lock()
	if c.ended != nil {
		defer c.mu.Unlock()
		return 0, nil, c.ended
	}
	if c.receiving {
		c.mu.Unlock()
		return 0, nil, ErrMalformed
	}
	c.receiving = true
	if wait == 0 {
		wait = c.timeout
	}
	var deadline time.Time
	switch {
	case when == timedFromBundle && c.approveWait > 0:
		deadline = time.Now().Add(c.approveWait)
	case when == untimed && c.timedNext:
		// Asked for one wait only: a later untimed one (holding the bundle) stays untimed.
		deadline, c.timedNext = time.Now().Add(wait), false
	case when == timedNow, when == timedFromBundle && c.bundleSent:
		deadline = time.Now().Add(wait)
	case when == timedFromBundle:
		c.waitingFromBundle = true
	}
	err := c.stream.SetReadDeadline(deadline)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.receiving = false
		c.waitingFromBundle = false
		c.mu.Unlock()
	}()
	if err != nil {
		return 0, nil, c.finish(ErrConnectionLost)
	}
	stop := context.AfterFunc(ctx, func() { c.finish(ErrConnectionLost) })
	defer stop()
	typ, payload, err := c.readRecord(expected)
	if err != nil {
		return 0, nil, c.finish(err)
	}
	return typ, payload, nil
}

func (c *Channel) readRecord(expected []byte) (byte, []byte, error) {
	header, err := c.readMessage()
	if err != nil {
		return 0, nil, err
	}
	if len(header) != recordHeaderSize {
		return 0, nil, ErrMalformed
	}
	limit, known := recordCap(header[0])
	length := int(binary.BigEndian.Uint32(header[1:]))
	if !known || length > limit {
		return 0, nil, ErrMalformed
	}
	if header[0] == recordStop {
		return 0, nil, ErrStopped
	}
	if !slices.Contains(expected, header[0]) {
		return 0, nil, ErrMalformed
	}
	payload := make([]byte, 0, min(length, maxRecordMessage))
	for len(payload) < length {
		message, err := c.readMessage()
		if err != nil {
			return 0, nil, err
		}
		if len(message) == 0 || len(message) > length-len(payload) {
			return 0, nil, ErrMalformed
		}
		payload = append(payload, message...)
	}
	return header[0], payload, nil
}

// readMessage is the next transport message, opened.
func (c *Channel) readMessage() ([]byte, error) {
	var length [2]byte
	if _, err := io.ReadFull(c.stream, length[:]); err != nil {
		return nil, streamError(err)
	}
	sealed := make([]byte, binary.BigEndian.Uint16(length[:]))
	if _, err := io.ReadFull(c.stream, sealed); err != nil {
		return nil, streamError(err)
	}
	return c.transport.Open(sealed)
}
