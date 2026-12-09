// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import "encoding/binary"

// packet is one OpenPGP packet: its Packet Type ID and its body (RFC 9580 section 4). A body with
// a definite length is a slice of the bytes read; one in partial lengths is put together anew.
type packet struct {
	typ  byte
	body []byte
}

const minimumFirstPartial = 512

// partialTypes may use partial body lengths (section 4.2.1.4): compressed, symmetrically
// encrypted, literal, and the two encrypted and integrity protected data packets.
func partialType(typ byte) bool {
	switch typ {
	case 8, 9, 11, 18, 20:
		return true
	}
	return false
}

// readPackets splits b into packets with OpenPGP-format headers. More than maxPackets is a shape
// no reader here takes (ErrUnsupported), and so is a legacy-format header. Every length is checked
// against what is left before anything is taken, so a hostile length never allocates.
func readPackets(b []byte, maxPackets int) ([]packet, error) {
	r := byteReader{b: b}
	var packets []packet
	for r.remaining() > 0 {
		if len(packets) >= maxPackets {
			return nil, ErrUnsupported
		}
		first, err := r.byte()
		if err != nil {
			return nil, err
		}
		if first&0x80 == 0 {
			return nil, ErrMalformed
		}
		if first&0x40 == 0 {
			return nil, ErrUnsupported
		}
		typ := first & 0x3F
		if typ == 0 {
			return nil, ErrMalformed
		}
		body, err := packetBody(typ, &r)
		if err != nil {
			return nil, err
		}
		packets = append(packets, packet{typ: typ, body: body})
	}
	return packets, nil
}

// writePacket is one packet with an OpenPGP-format header and the shortest definite length that
// holds the body.
func writePacket(typ byte, body []byte) ([]byte, error) {
	if typ == 0 || typ >= 64 {
		return nil, ErrMalformed
	}
	n := len(body)
	if uint64(n) > 0xFFFFFFFF {
		return nil, ErrTooLarge
	}
	out := make([]byte, 0, n+6)
	out = append(out, 0xC0|typ)
	switch {
	case n < 192:
		out = append(out, byte(n))
	case n < 8384:
		rest := n - 192
		out = append(out, byte(rest>>8)+192, byte(rest))
	default:
		out = append(out, 0xFF)
		out = binary.BigEndian.AppendUint32(out, uint32(n))
	}
	return append(out, body...), nil
}

func packetBody(typ byte, r *byteReader) ([]byte, error) {
	n, partial, err := packetLength(r)
	if err != nil {
		return nil, err
	}
	if !partial {
		return r.take(n)
	}
	if !partialType(typ) || n < minimumFirstPartial {
		return nil, ErrMalformed
	}
	first, err := r.take(n)
	if err != nil {
		return nil, err
	}
	body := append([]byte(nil), first...)
	// Every round takes at least one octet, so the input's size bounds the loop.
	for range r.remaining() + 1 {
		n, partial, err := packetLength(r)
		if err != nil {
			return nil, err
		}
		part, err := r.take(n)
		if err != nil {
			return nil, err
		}
		body = append(body, part...)
		if !partial {
			return body, nil
		}
	}
	return nil, ErrMalformed
}

func packetLength(r *byteReader) (n int, partial bool, err error) {
	first, err := r.byte()
	if err != nil {
		return 0, false, err
	}
	switch {
	case first < 192:
		return int(first), false, nil
	case first < 224:
		second, err := r.byte()
		if err != nil {
			return 0, false, err
		}
		return (int(first)-192)<<8 + int(second) + 192, false, nil
	case first == 255:
		octets, err := r.take(4)
		if err != nil {
			return 0, false, err
		}
		return int(binary.BigEndian.Uint32(octets)), false, nil
	}
	return 1 << (first & 0x1F), true, nil
}

// byteReader is a cursor over bytes that refuses to read past their end. What it hands out are
// slices of the same storage.
type byteReader struct {
	b   []byte
	off int
}

func (r *byteReader) remaining() int { return len(r.b) - r.off }

func (r *byteReader) byte() (byte, error) {
	if r.off >= len(r.b) {
		return 0, ErrMalformed
	}
	v := r.b[r.off]
	r.off++
	return v, nil
}

func (r *byteReader) take(n int) ([]byte, error) {
	if n < 0 || n > r.remaining() {
		return nil, ErrMalformed
	}
	s := r.b[r.off : r.off+n : r.off+n]
	r.off += n
	return s, nil
}

// rest is everything not read yet.
func (r *byteReader) rest() []byte {
	s := r.b[r.off:len(r.b):len(r.b)]
	r.off = len(r.b)
	return s
}
