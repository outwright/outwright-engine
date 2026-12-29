// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"time"
)

// Times bounds a move: the handshake, and every record's write and wait after it. A zero field is
// the setup format's: 30 seconds for the handshake, 300 for a record.
type Times struct {
	Handshake time.Duration
	Records   time.Duration
	// After, when set (by tests), also runs the handshake's time out once it fires for Handshake:
	// the test ends it by hand.
	After func(time.Duration) <-chan time.Time
}

func (t Times) withDefaults() Times {
	if t.Handshake <= 0 {
		t.Handshake = 30 * time.Second
	}
	if t.Records <= 0 {
		t.Records = 300 * time.Second
	}
	return t
}

// Connect starts a move over s: the Noise handshake, keyed by the pairing code's secret and bound
// to the code's octets. The device that scanned the code is the initiator, the one that shows it
// the responder. A side that holds another code ends it with ErrHandshakeFailed on both sides: the
// responder answers a message that does not open with an empty frame before it closes. Any
// failure, ctx ending among them, closes s. The handshake's time counts from when s connected, for
// a stream Listener.Accept gave, so the silence before its first octet is part of it.
func Connect(ctx context.Context, s Stream, code PairingCode, asInitiator bool, times Times) (*Channel, error) {
	times = times.withDefaults()
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	start := time.Now()
	if b, ok := s.(begun); ok && b.Began().Before(start) {
		start = b.Began()
	}
	if times.After != nil {
		passed := times.After(times.Handshake)
		shaken := make(chan struct{})
		defer close(shaken)
		go func() {
			select {
			case <-passed:
				now := time.Now()
				_ = s.SetReadDeadline(now)
				_ = s.SetWriteDeadline(now)
			case <-shaken:
			}
		}()
	}
	transport, err := handshake(s, code, asInitiator, start.Add(times.Handshake))
	if err == nil && ctx.Err() != nil {
		err = ErrConnectionLost
	}
	if err != nil {
		_ = s.Close()
		if ctx.Err() != nil {
			return nil, ErrConnectionLost
		}
		return nil, err
	}
	_ = s.SetReadDeadline(time.Time{})
	_ = s.SetWriteDeadline(time.Time{})
	return &Channel{stream: s, transport: transport, timeout: times.Records}, nil
}

func handshake(s Stream, code PairingCode, asInitiator bool, deadline time.Time) (*NoiseTransport, error) {
	if err := s.SetReadDeadline(deadline); err != nil {
		return nil, ErrConnectionLost
	}
	if err := s.SetWriteDeadline(deadline); err != nil {
		return nil, ErrConnectionLost
	}
	h, err := NewNoiseHandshake(asInitiator, code.Secret, code.Binary(), nil)
	if err != nil {
		return nil, err
	}
	if asInitiator {
		if err := writeHandshake(s, h); err != nil {
			return nil, err
		}
		message, err := readHandshake(s)
		if err != nil {
			return nil, err
		}
		if err := h.ReadMessage(message); err != nil {
			return nil, err
		}
	} else {
		message, err := readHandshake(s)
		if err == nil {
			err = h.ReadMessage(message)
		}
		if errors.Is(err, ErrHandshakeFailed) {
			_, _ = s.Write([]byte{0, 0})
		}
		if err != nil {
			return nil, err
		}
		if err := writeHandshake(s, h); err != nil {
			return nil, err
		}
	}
	return h.Split()
}

func writeHandshake(s Stream, h *NoiseHandshake) error {
	message, err := h.WriteMessage()
	if err != nil {
		return err
	}
	_, err = s.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(message))), message...))
	return streamError(err)
}

// readHandshake is one handshake frame. Any length but a handshake message's (the empty refusal
// among them) fails the handshake before more is read.
func readHandshake(s Stream) ([]byte, error) {
	var length [2]byte
	if _, err := io.ReadFull(s, length[:]); err != nil {
		return nil, streamError(err)
	}
	if binary.BigEndian.Uint16(length[:]) != handshakeMessage {
		return nil, ErrHandshakeFailed
	}
	message := make([]byte, handshakeMessage)
	if _, err := io.ReadFull(s, message); err != nil {
		return nil, streamError(err)
	}
	return message, nil
}
