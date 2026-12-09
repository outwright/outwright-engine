// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"bytes"
	"encoding/base64"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// sextetByBit is base64 read a digit at a time, both alphabets, skipping every other byte: what
// lenientBase64 must read, however fast it reads it.
func sextetByBit(in []byte) []byte {
	var out []byte
	var acc, bits uint32
	for _, c := range in {
		v := strings.IndexByte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/", c)
		switch c {
		case '-':
			v = 62
		case '_':
			v = 63
		}
		if v < 0 {
			continue
		}
		acc = (acc<<6 | uint32(v)) & 0xFFFF
		bits += 6
		if bits >= 8 {
			bits -= 8
			out = append(out, byte(acc>>bits))
			acc &= 1<<bits - 1
		}
	}
	return out
}

// Any bytes read as base64 give what reading them a digit at a time gives: lines broken anywhere,
// lines of whole groups as a writer breaks them, both alphabets mixed, padding and stray bytes in the middle, a digit or two left over, and bodies
// longer than one chunk.
func TestLenientBase64ReadsAsDigitByDigit(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	const digits = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/-_"
	for i := range 400 {
		size := r.IntN(300)
		if i%20 == 0 {
			size = base64Chunk*2 + r.IntN(5000)
		}
		in := make([]byte, size)
		for j := range in {
			switch k := r.IntN(100); {
			case k < 85:
				in[j] = digits[r.IntN(len(digits))]
			case k < 92:
				in[j] = "\r\n \t"[r.IntN(4)]
			case k < 95:
				in[j] = '='
			default:
				in[j] = byte(r.IntN(256))
			}
		}
		if i%10 == 5 {
			in = wrapped(in, r)
		}
		if got, want := lenientBase64(in), sextetByBit(in); !bytes.Equal(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Fatalf("%d bytes: %d read, %d wanted", len(in), len(got), len(want))
		}
	}
}

// wrapped is the bytes base64-encoded in lines of 76 ending in CR LF, as a writer sends a file, with
// now and then a stray byte, a line of another length, or a URL-safe digit in it.
func wrapped(data []byte, r *rand.Rand) []byte {
	encoded := []byte(base64.StdEncoding.EncodeToString(data))
	var out []byte
	for len(encoded) > 0 {
		n := min(76, len(encoded))
		if r.IntN(10) == 0 {
			n = min(1+r.IntN(80), len(encoded))
		}
		line := slices.Clone(encoded[:n])
		encoded = encoded[n:]
		if r.IntN(20) == 0 {
			line[r.IntN(len(line))] = "-_ =\r*"[r.IntN(6)]
		}
		out = append(append(out, line...), "\r\n"...)
	}
	return out
}
