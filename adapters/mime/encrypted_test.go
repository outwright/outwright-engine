// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"math/rand/v2"
	"testing"
)

func TestTheEncryptedShape(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"Content-Type: application/pkcs7-mime; smime-type=enveloped-data; name=smime.p7m\r\n\r\nMIIB", true},
		{"Content-Type: application/pkcs7-mime; smime-type=signed-data\r\n\r\nMIIB", false},
		{"Content-Type: application/x-pkcs7-mime; name=\"smime.p7m\"\r\n\r\nMIIB", true},
		{"Content-Type: application/x-pkcs7-mime\r\n\r\nMIIB", false},
		{"Content-Type: application/pkcs7-mime; smime-type=authEnveloped-data\r\n\r\nMIIB", true},
		{"Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=x\r\n\r\n--x", true},
		{"From: a@example.org\r\nSubject: s\r\n\r\nhi", false},
		// The p7m name is read as the parser reads parameters (RFC 2231).
		{"Content-Type: application/pkcs7-mime; name*=utf-8''smime.p7m\r\n\r\nMIIB", true},
		{"Content-Type: application/pkcs7-mime; name*0=\"smime\"; name*1=\".p7m\"\r\n\r\nMIIB", true},
		{"Content-Type: application/pkcs7-mime; name=\"a;b.p7m\"\r\n\r\nMIIB", true},
		{"Content-Type: application/pkcs7-mime; smime-type*=us-ascii''enveloped-data\r\n\r\nMIIB", true},
		{"Content-Type: application/pkcs7-mime; smime-type=\"signed-data\"; name=smime.p7m\r\n\r\nMIIB", false},
	}
	for _, c := range cases {
		if got := IsEncryptedShape([]byte(c.raw)); got != c.want {
			t.Errorf("%q: got %v", c.raw, got)
		}
	}
}

// TestTheEncryptedShapeNeverPanicsOnArbitraryBytes: the bytes and the headers read from them are
// judged alike, whatever the bytes.
func TestTheEncryptedShapeNeverPanicsOnArbitraryBytes(t *testing.T) {
	const seed = 0x00815EED
	rng := rand.New(rand.NewPCG(seed, seed))
	starts := []string{
		"Content-Type: application/pkcs7-mime; smime-type=", "Content-Type: application/x-pkcs7-mime; name=\"",
		"Content-Type: application/pkcs7-mime; name*0*=", "Content-Type: multipart/encrypted;;==\"\";",
	}
	random := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(rng.UintN(256))
		}
		return b
	}
	for round := range 400 {
		started := append([]byte(starts[round%len(starts)]), random(rng.IntN(257))...)
		for _, input := range [][]byte{started, random(rng.IntN(513))} {
			want := false
			if m, err := ParseHeaders(input, DefaultLimits()); err == nil {
				want = HasEncryptedShape(m)
			}
			if IsEncryptedShape(input) != want {
				t.Fatalf("seed %x, round %d: %q", seed, round, input)
			}
		}
	}
}
