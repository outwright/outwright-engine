// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// Record types (SETUP_FILE.md, "The records").
const (
	recordHello  = 1
	recordBundle = 2
	recordDone   = 3
	recordStop   = 4

	recordHeaderSize = 5
	// maxRecordMessage is the most plaintext one transport message carries.
	maxRecordMessage = NoiseMaxMessage - noiseTagSize
)

// recordCap is the longest payload of a record type; ok is false for a type there is none of.
func recordCap(typ byte) (int, bool) {
	switch typ {
	case recordHello, recordDone:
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
// fail with the same error. A call whose ctx ends closes the session with ErrConnectionLost.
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
	Device *string `json:"device"`
}

type doneRecord struct {
	Restored *bool `json:"restored"`
}

// SendHello is the receiver's first record: its device name, cut to MaxDevice octets.
func (c *Channel) SendHello(ctx context.Context, device string) error {
	name := cutText(device, MaxDevice)
	payload, err := json.Marshal(helloRecord{Device: &name})
	if err != nil {
		return ErrMalformed
	}
	return c.send(ctx, recordHello, payload)
}

// ReceiveHello is the receiver's device name, cleaned of control and format characters and cut to
// MaxDevice octets; possibly empty. Hostile.
func (c *Channel) ReceiveHello(ctx context.Context) (string, error) {
	payload, err := c.receive(ctx, recordHello, timedNow)
	if err != nil {
		return "", err
	}
	var hello helloRecord
	if json.Unmarshal(payload, &hello) != nil || hello.Device == nil {
		return "", c.finish(ErrMalformed)
	}
	return cutText(cleanText(*hello.Device), MaxDevice), nil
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
	payload, err := c.receive(ctx, recordBundle, timedNow)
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

// SendDone is the receiver's last record: whether it restored the setup.
func (c *Channel) SendDone(ctx context.Context, restored bool) error {
	payload, err := json.Marshal(doneRecord{Restored: &restored})
	if err != nil {
		return ErrMalformed
	}
	return c.send(ctx, recordDone, payload)
}

// ReceiveDone is the receiver's done. The sender may wait for it from before it sends the bundle,
// so the other side leaving (a stop, a dropped link) shows at once: the wait is timed only from
// when this side's bundle went.
func (c *Channel) ReceiveDone(ctx context.Context) (bool, error) {
	payload, err := c.receive(ctx, recordDone, timedFromBundle)
	if err != nil {
		return false, err
	}
	var done doneRecord
	if json.Unmarshal(payload, &done) != nil || done.Restored == nil {
		return false, c.finish(ErrMalformed)
	}
	return *done.Restored, nil
}

// UntilLeft is the receiver holding the bundle while its owner decides: it waits, untimed, for the
// other side to leave and is why (ErrStopped for a stop, a dropped link's error otherwise). Any
// record that comes meanwhile is out of order and ends the session. Closing the channel, or ctx
// ending, ends the wait.
func (c *Channel) UntilLeft(ctx context.Context) error {
	_, err := c.receive(ctx, recordStop, untimed)
	if err == nil {
		return ErrStopped
	}
	return err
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
		return c.finish(ErrConnectionLost)
	}
	stop := context.AfterFunc(ctx, func() { c.finish(ErrConnectionLost) })
	defer stop()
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
	if _, err := c.stream.Write(wire); err != nil {
		return c.finish(streamError(err))
	}
	return nil
}

// receive is the payload of the next record, which must be of the expected type; a stop record is
// ErrStopped. It is timed as when says.
func (c *Channel) receive(ctx context.Context, expected byte, when timing) ([]byte, error) {
	c.mu.Lock()
	if c.ended != nil {
		defer c.mu.Unlock()
		return nil, c.ended
	}
	if c.receiving {
		c.mu.Unlock()
		return nil, ErrMalformed
	}
	c.receiving = true
	var deadline time.Time
	switch {
	case when == timedNow, when == timedFromBundle && c.bundleSent:
		deadline = time.Now().Add(c.timeout)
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
		return nil, c.finish(ErrConnectionLost)
	}
	stop := context.AfterFunc(ctx, func() { c.finish(ErrConnectionLost) })
	defer stop()
	payload, err := c.readRecord(expected)
	if err != nil {
		return nil, c.finish(err)
	}
	return payload, nil
}

func (c *Channel) readRecord(expected byte) ([]byte, error) {
	header, err := c.readMessage()
	if err != nil {
		return nil, err
	}
	if len(header) != recordHeaderSize {
		return nil, ErrMalformed
	}
	limit, known := recordCap(header[0])
	length := int(binary.BigEndian.Uint32(header[1:]))
	if !known || length > limit {
		return nil, ErrMalformed
	}
	if header[0] == recordStop {
		return nil, ErrStopped
	}
	if header[0] != expected {
		return nil, ErrMalformed
	}
	payload := make([]byte, 0, min(length, maxRecordMessage))
	for len(payload) < length {
		message, err := c.readMessage()
		if err != nil {
			return nil, err
		}
		if len(message) == 0 || len(message) > length-len(payload) {
			return nil, ErrMalformed
		}
		payload = append(payload, message...)
	}
	return payload, nil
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
