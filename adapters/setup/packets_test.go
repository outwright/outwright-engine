// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"errors"
	"slices"
	"testing"
)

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

func TestPacketsReadWhatTheyWrite(t *testing.T) {
	for _, n := range []int{0, 191, 192, 8383, 8384, 70_000} {
		body := make([]byte, n)
		for i := range body {
			body[i] = byte(i)
		}
		packets, err := readPackets(mustPacket(t, literalType, body), 1)
		if err != nil || len(packets) != 1 || packets[0].typ != literalType || !bytes.Equal(packets[0].body, body) {
			t.Errorf("%d: %v", n, err)
		}
	}
}

func TestPacketsWriteTheShortestLength(t *testing.T) {
	for _, c := range []struct {
		n      int
		header int
	}{{0, 2}, {191, 2}, {192, 3}, {8383, 3}, {8384, 6}} {
		if got := len(mustPacket(t, literalType, make([]byte, c.n))) - c.n; got != c.header {
			t.Errorf("%d octets: header %d, want %d", c.n, got, c.header)
		}
	}
	for _, typ := range []byte{0, 64} {
		if _, err := writePacket(typ, nil); !errors.Is(err, ErrMalformed) {
			t.Errorf("type %d: %v", typ, err)
		}
	}
}

func TestPacketsJoinPartialLengthBodies(t *testing.T) {
	body := make([]byte, 1500)
	for i := range body {
		body[i] = byte(i * 7)
	}
	for _, typ := range []byte{seipdType, literalType} {
		packets, err := readPackets(partiallyEncoded(t, typ, body), 1)
		if err != nil || len(packets) != 1 || packets[0].typ != typ || !bytes.Equal(packets[0].body, body) {
			t.Errorf("type %d: %v", typ, err)
		}
	}
}

func TestPacketsRefuseAFirstPartialUnder512Octets(t *testing.T) {
	// A 256-octet partial (0xE8), then a final 1-octet length.
	b := slices.Concat([]byte{0xC0 | literalType, 0xE8}, repeat(1, 256), []byte{0x01, 0x02})
	if _, err := readPackets(b, 1); !errors.Is(err, ErrMalformed) {
		t.Errorf("got %v", err)
	}
}

func TestPacketsRefusePartialLengthsOnPacketsThatAreNotData(t *testing.T) {
	for _, typ := range []byte{3, 21} { // SKESK, padding
		b := slices.Concat([]byte{0xC0 | typ, 0xE9}, repeat(1, 512), []byte{0})
		if _, err := readPackets(b, 1); !errors.Is(err, ErrMalformed) {
			t.Errorf("type %d: %v", typ, err)
		}
	}
}

func TestPacketsRefuseLegacyHeadersAndTypeZero(t *testing.T) {
	if _, err := readPackets([]byte{0x80 | 11<<2, 0}, 1); !errors.Is(err, ErrUnsupported) {
		t.Errorf("legacy: %v", err)
	}
	for _, b := range [][]byte{{0x0B, 0}, {0xC0, 0}} {
		if _, err := readPackets(b, 1); !errors.Is(err, ErrMalformed) {
			t.Errorf("%x: %v", b, err)
		}
	}
}

func TestPacketsRefuseMorePacketsThanAsked(t *testing.T) {
	b := slices.Concat(mustPacket(t, 21, nil), mustPacket(t, 21, nil))
	if _, err := readPackets(b, 1); !errors.Is(err, ErrUnsupported) {
		t.Errorf("got %v", err)
	}
}

func TestPacketsReadArbitraryBytesWithoutCrashing(t *testing.T) {
	r := splitMix64(0xbad5eed)
	for round := range 4000 {
		b := r.bytes(int(r.next() % 2049))
		// Half of them start like an OpenPGP-format header, so the length paths are reached.
		if round%2 == 0 && len(b) > 0 {
			b[0] |= 0xC0
		}
		if packets, err := readPackets(b, 8); err == nil {
			total := 0
			for _, p := range packets {
				total += len(p.body)
			}
			if total > len(b) {
				t.Fatalf("%d octets of bodies from %d", total, len(b))
			}
		}
	}
}
