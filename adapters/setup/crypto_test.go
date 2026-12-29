// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"slices"
	"testing"
)

// TestCryptoPrimitives is what the setup file stands on: Argon2id and BLAKE2b against the vectors of
// the phone and the specifications, and the RFC 9580 symmetric message sealed, opened and refused.
func TestCryptoPrimitives(t *testing.T) {
	if !t.Run("Argon2id matches the phone and refuses what it must", func(t *testing.T) {
		for _, c := range []struct {
			password, salt []byte
			p              Argon2Parameters
			length         int
			want           string
		}{
			{[]byte("pw"), repeat(9, 16), Argon2Parameters{1, 2, 4}, 32,
				"f5d49335641640f3caa27a2ecbdfc7b1eda9478afdd3052a02abeb01312d263a"},
			{[]byte("correct horse"), []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, Argon2Parameters{3, 4, 10}, 32,
				"90b2db8be7d84dcfa2ea4c6bf6483191646d4d8e9cb83490ea9bba076c4502e4"},
			{[]byte{1}, repeat(0, 8), Argon2Parameters{1, 1, 3}, 100,
				"886bf3d70f493d04a3d1c4e4a023dde127f64bf619f71f3ebf8f5a47ec0b452eb9060666e588ae880974a441a9060105a1b33bce" +
					"182a03b1b9d830bff7dc8d0d96b65109d88e1710aac193596d49aee111f7467778781a5c65e92d76567badba617a5abe"},
			{nil, repeat(0xAB, 32), Argon2Parameters{2, 3, 7}, 64,
				"2f327dfc5e22857392f73e57a764210b6b18280675498583dad7d943fba7b052" +
					"0d758046a33a18dca82fe8ff3b67d6184a344e97b7423ee23be3b9e4b5ae87e4"},
		} {
			got, err := Argon2id(c.password, c.salt, c.p, c.length)
			if err != nil || hex.EncodeToString(got) != c.want {
				t.Errorf("Argon2id(%v) = %x, %v", c.p, got, err)
			}
		}
		for _, c := range []struct {
			p    Argon2Parameters
			want error
		}{
			{Argon2Parameters{3, 4, 19}, ErrTooLarge}, {Argon2Parameters{11, 4, 16}, ErrTooLarge}, {Argon2Parameters{3, 9, 16}, ErrTooLarge},
			{Argon2Parameters{3, 0, 16}, ErrMalformed}, {Argon2Parameters{0, 4, 16}, ErrMalformed}, {Argon2Parameters{3, 4, 2}, ErrMalformed},
		} {
			if _, err := c.p.Validated(); !errors.Is(err, c.want) {
				t.Errorf("%v: %v, want %v", c.p, err, c.want)
			}
		}
		if _, err := Argon2id(nil, repeat(0, 16), Argon2Parameters{3, 4, 19}, 32); !errors.Is(err, ErrTooLarge) {
			t.Errorf("derive with 512 MiB: %v", err)
		}
		if v, err := WriterParameters.Validated(); err != nil || v != WriterParameters {
			t.Errorf("writer parameters: %v %v", v, err)
		}
		for _, c := range []struct {
			salt   []byte
			length int
		}{{repeat(0, 7), 32}, {repeat(0, 8), 3}, {repeat(0, 8), 1025}} {
			if _, err := Argon2id(nil, c.salt, tiny, c.length); !errors.Is(err, ErrMalformed) {
				t.Errorf("salt %d, length %d: %v", len(c.salt), c.length, err)
			}
		}
		a, _ := Argon2id([]byte("pw"), repeat(9, 16), tiny, 32)
		b, _ := Argon2id([]byte("pw"), repeat(9, 16), tiny, 32)
		c, _ := Argon2id([]byte("pw"), repeat(8, 16), tiny, 32)
		if !bytes.Equal(a, b) || bytes.Equal(a, c) {
			t.Error("small parameters are not deterministic")
		}
		for _, passes := range []uint8{0, 1, 3, 10, 11, 255} {
			for lanes := range 10 {
				for exponent := range 24 {
					p := Argon2Parameters{passes, uint8(lanes), uint8(exponent)}
					if accepted, err := p.Validated(); err == nil &&
						(accepted != p || passes < 1 || passes > 10 || lanes < 1 || lanes > 8 || exponent > 18 || 1<<exponent < 8*lanes) {
						t.Fatalf("accepted %v", p)
					}
				}
			}
		}
	}) {
		return
	}

	if !t.Run("BLAKE2b matches RFC 7693 and the phone, and refuses bad lengths", func(t *testing.T) {
		got, err := Blake2b([]byte("abc"), 64)
		if want := "ba80a53f981c4d0d6a2797b69f12f6e94c212f14685ac4b74b12bb6fdbffa2d1" +
			"7d87c5392aab792dc252d5de4533cc9518d38aa8dbf1925ab92386edd4009923"; err != nil || hex.EncodeToString(got) != want {
			t.Errorf("RFC 7693: %x, %v", got, err)
		}
		got, err = Blake2b(repeat(7, 257), 32)
		if want := "d0b10e229a3d989562ed77da45bcbc9dc775790e6741718e92fc1d26fad59705"; err != nil || hex.EncodeToString(got) != want {
			t.Errorf("the phone's: %x, %v", got, err)
		}
		for _, n := range []int{0, 65} {
			if _, err := Blake2b(nil, n); !errors.Is(err, ErrMalformed) {
				t.Errorf("length %d: %v", n, err)
			}
		}
		seen := map[string]bool{}
		for _, n := range []int{0, 1, 127, 128, 129, 255, 256, 257} {
			h, _ := Blake2b(repeat(7, n), 32)
			seen[string(h)] = true
		}
		if len(seen) != 8 {
			t.Errorf("%d distinct hashes across block boundaries", len(seen))
		}
	}) {
		return
	}

	if !t.Run("a message seals and opens, across chunks, and only with its passphrase", func(t *testing.T) {
		for _, plaintext := range [][]byte{{}, []byte(`{"accounts":[]}`)} {
			sealed, err := SealMessage(plaintext, passphrase, fast)
			if opened, err2 := OpenMessage(sealed, passphrase); err != nil || err2 != nil || !bytes.Equal(opened, plaintext) {
				t.Errorf("%q: %v %v", plaintext, err, err2)
			}
		}
		// 64-octet chunks: a literal packet of exactly one chunk (2 octets of header, 6 of format, name and date), one that
		// spills a few octets into a second chunk, and several chunks.
		for _, count := range []int{56, 62, 200} {
			plaintext := make([]byte, count)
			for i := range plaintext {
				plaintext[i] = byte(i*31 + i>>3)
			}
			literal := mustPacket(t, tagLiteral, append([]byte{0x62, 0, 0, 0, 0, 0}, plaintext...))
			sealed, err := sealPacketsChunked(literal, passphrase, tiny, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, data, err := outerPackets(sealed); err != nil || data.header[3] != 0 {
				t.Fatalf("%d: chunk octet %v, %v", count, data.header, err)
			}
			if opened, err := OpenMessage(sealed, passphrase); err != nil || !bytes.Equal(opened, plaintext) {
				t.Errorf("%d: %v", count, err)
			}
		}
		a, _ := SealMessage([]byte("same"), passphrase, tiny)
		b, _ := SealMessage([]byte("same"), passphrase, tiny)
		if bytes.Equal(a, b) {
			t.Error("two seals are the same")
		}
		if _, err := OpenMessage(a, []byte("correct horse battery stapler")); !errors.Is(err, ErrWrongPassphrase) {
			t.Errorf("wrong passphrase: %v", err)
		}
		long, _ := SealMessage(repeat(0x41, 300), passphrase, tiny)
		skesk := 2 + 85
		for _, position := range []int{skesk - 20, skesk + 50, len(long) - 200, len(long) - 20, len(long) - 1} {
			damaged := slices.Clone(long)
			damaged[position] ^= 1
			if _, err := OpenMessage(damaged, passphrase); !errors.Is(err, ErrMalformed) && !errors.Is(err, ErrWrongPassphrase) {
				t.Errorf("flipped %d: %v", position, err)
			}
		}
		for _, n := range []int{0, 1, 10, len(a) - 16, len(a) - 1} {
			if _, err := OpenMessage(a[:n], passphrase); err == nil {
				t.Errorf("%d octets opened", n)
			}
		}
	}) {
		return
	}

	if !t.Run("messages other writers made open, and what is out of reach is refused", func(t *testing.T) {
		sample := rfc9580GCMSample(t)
		if opened, err := OpenMessage(sample, []byte("password")); err != nil || string(opened) != "Hello, world!" {
			t.Errorf("RFC 9580 A.11: %q, %v", opened, err)
		}
		if _, err := OpenMessage(sample, []byte("pass")); !errors.Is(err, ErrWrongPassphrase) {
			t.Errorf("wrong passphrase on it: %v", err)
		}
		phone, err := os.ReadFile("testdata/swift-message.pgp")
		if err != nil {
			t.Fatal(err)
		}
		if opened, err := OpenMessage(phone, passphrase); err != nil || string(opened) != "written by the phone" {
			t.Errorf("the phone's: %q, %v", opened, err)
		}
		v4, _ := base64.StdEncoding.DecodeString("wycEBwScUvg8J/leUNU1RA7N/zE2AQQVnlL8rSLPP5VlQsunlO+ECxHSPgGYGKY+" +
			"YJz4u6F+DDlDBOr5NRQXt/KJIf4m4mOlKyC/uqLbpnLJZMnTq3o79GxBTdIdOzhH" + "XfA3pqV4mTzF")
		if _, err := OpenMessage(v4, []byte("password")); !errors.Is(err, ErrUnsupported) {
			t.Errorf("version 4 SKESK: %v", err)
		}

		sealed, _ := SealMessage([]byte("secret"), passphrase, tiny)
		if opened, err := OpenMessageWith(sealed, passphrase, tiny); err != nil || string(opened) != "secret" {
			t.Errorf("within the limit: %q, %v", opened, err)
		}
		for _, p := range []Argon2Parameters{{2, 1, 3}, {1, 2, 4}, {1, 1, 10}} {
			costly, _ := SealMessage([]byte("secret"), passphrase, p)
			if _, err := OpenMessageWith(costly, passphrase, tiny); !errors.Is(err, ErrTooLarge) {
				t.Errorf("%+v over the limit: %v", p, err)
			}
		}
		if _, err := OpenMessageWith(sample, []byte("password"), WriterParameters); !errors.Is(err, ErrUnsupported) {
			t.Errorf("an iterated string-to-key: %v", err)
		}
		// Packet header (2), version, count, cipher, AEAD, S2K length, S2K type and 16 octets of salt: then t, p, m.
		costly := slices.Clone(sealed)
		costly[26] = 30
		if _, err := OpenMessage(costly, passphrase); !errors.Is(err, ErrTooLarge) {
			t.Errorf("a costly string-to-key: %v", err)
		}

		packets, err := readPackets(sealed, 2)
		if err != nil {
			t.Fatal(err)
		}
		skeskPacket := mustPacket(t, packets[0].typ, packets[0].body)
		marker, padding := mustPacket(t, 10, []byte("PGP")), mustPacket(t, 21, []byte{1, 2, 3})
		for i, m := range [][]byte{
			concat(skeskPacket, sealed), concat(marker, sealed), sealed[len(skeskPacket):],
			concat(sealed, padding, skeskPacket), concat(bytes.Repeat(padding, maxPackets), sealed),
		} {
			if _, err := OpenMessage(m, passphrase); !errors.Is(err, ErrUnsupported) {
				t.Errorf("outer shape %d: %v", i, err)
			}
		}
		literal := mustPacket(t, 11, append([]byte{0x62, 0, 0, 0, 0, 0}, "data"...))
		for i, inner := range [][]byte{concat(literal, literal), mustPacket(t, 8, []byte{0}),
			mustPacket(t, 11, append([]byte{0x6d, 0, 0, 0, 0, 0}, "mime"...))} {
			m, _ := sealPackets(inner, passphrase, tiny)
			if _, err := OpenMessage(m, passphrase); !errors.Is(err, ErrUnsupported) {
				t.Errorf("inner shape %d: %v", i, err)
			}
		}
		if _, err := OpenMessage(nil, passphrase); !errors.Is(err, ErrMalformed) {
			t.Errorf("empty message: %v", err)
		}
		none, _ := sealPackets(nil, passphrase, tiny)
		if _, err := OpenMessage(none, passphrase); !errors.Is(err, ErrMalformed) {
			t.Errorf("no literal: %v", err)
		}
		trailing, _ := sealPackets(concat(literal, padding, padding), passphrase, tiny)
		if opened, err := OpenMessage(concat(trailing, padding, padding), passphrase); err != nil || string(opened) != "data" {
			t.Errorf("trailing padding: %q, %v", opened, err)
		}
		plaintext := make([]byte, 1500)
		for i := range plaintext {
			plaintext[i] = byte(i)
		}
		partial := partiallyEncoded(t, 11, append([]byte{0x62, 0, 0, 0, 0, 0}, plaintext...))
		inPartials, _ := sealPackets(partial, passphrase, tiny)
		outer, _ := readPackets(inPartials, 2)
		m := concat(mustPacket(t, outer[0].typ, outer[0].body), partiallyEncoded(t, outer[1].typ, outer[1].body))
		if opened, err := OpenMessage(m, passphrase); err != nil || !bytes.Equal(opened, plaintext) {
			t.Errorf("a SEIPD in partial lengths: %v", err)
		}
	}) {
		return
	}

	t.Run("oversize input is refused and arbitrary bytes never crash it", func(t *testing.T) {
		if _, err := OpenMessage(repeat(0xc3, MaxMessageSize+1), passphrase); !errors.Is(err, ErrTooLarge) {
			t.Errorf("open: %v", err)
		}
		if _, err := SealMessage(make([]byte, MaxMessageSize+1), passphrase, tiny); !errors.Is(err, ErrTooLarge) {
			t.Errorf("seal: %v", err)
		}
		r := splitMix64(0x5e70f11e)
		for range 100 {
			_, _ = OpenMessage(r.bytes(int(r.next()%1025)), passphrase)
		}
		sealed, _ := SealMessage([]byte("mutate me"), passphrase, tiny)
		var positions []int
		for i := range sealed {
			// The Argon2 cost octets (24 to 26) are left alone: changing them only makes a valid, slower derivation.
			if i < 24 || i > 26 {
				positions = append(positions, i)
			}
		}
		for round := range 200 {
			mutated := slices.Clone(sealed)
			p := positions[r.next()%uint64(len(positions))]
			switch round % 4 {
			case 0:
				mutated = mutated[:p]
			case 1:
				mutated = slices.Insert(mutated, p, byte(r.next()))
			default:
				mutated[p] ^= byte(r.next() | 1)
			}
			if _, err := OpenMessage(mutated, passphrase); err != nil && !isSetupError(err) {
				t.Fatalf("not a setup error: %v", err)
			}
		}
	})
}
