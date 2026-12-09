// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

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

// The phone's own Argon2id (Argon2.swift), run on these inputs: the engine's matches it.
func TestArgon2idMatchesThePhone(t *testing.T) {
	cases := []struct {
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
	}
	for _, c := range cases {
		got, err := Argon2id(c.password, c.salt, c.p, c.length)
		if err != nil {
			t.Fatalf("%v: %v", c.p, err)
		}
		if hex.EncodeToString(got) != c.want {
			t.Errorf("Argon2id(%q, %v, %d) = %x, want %s", c.password, c.p, c.length, got, c.want)
		}
	}
}

// The reference implementation's Argon2id vector (phc-winner-argon2, test.c): t=2, 64 MiB, p=1.
func TestArgon2idMatchesTheReference(t *testing.T) {
	got, err := Argon2id([]byte("password"), []byte("somesalt"), Argon2Parameters{2, 1, 16}, 32)
	if err != nil {
		t.Fatal(err)
	}
	if want := "09316115d5cf24ed5a15a31a3ba326e5cf32edc24702987c02b6566f61913cf7"; hex.EncodeToString(got) != want {
		t.Errorf("got %x, want %s", got, want)
	}
}

func TestArgon2RefusesHugeMemory(t *testing.T) {
	for _, c := range []struct {
		p    Argon2Parameters
		want error
	}{
		{Argon2Parameters{3, 4, 19}, ErrTooLarge},
		{Argon2Parameters{11, 4, 16}, ErrTooLarge},
		{Argon2Parameters{3, 9, 16}, ErrTooLarge},
		{Argon2Parameters{3, 0, 16}, ErrMalformed},
		{Argon2Parameters{0, 4, 16}, ErrMalformed},
		{Argon2Parameters{3, 4, 2}, ErrMalformed},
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
}

func TestArgon2RefusesBadLengthsAndSalts(t *testing.T) {
	for _, c := range []struct {
		salt   []byte
		length int
	}{{repeat(0, 7), 32}, {repeat(0, 8), 3}, {repeat(0, 8), 1025}} {
		if _, err := Argon2id(nil, c.salt, tiny, c.length); !errors.Is(err, ErrMalformed) {
			t.Errorf("salt %d, length %d: %v", len(c.salt), c.length, err)
		}
	}
}

func TestArgon2SmallParametersAreDeterministic(t *testing.T) {
	p := Argon2Parameters{1, 2, 4}
	salt := repeat(9, 16)
	a, _ := Argon2id([]byte("pw"), salt, p, 32)
	b, _ := Argon2id([]byte("pw"), salt, p, 32)
	salt2 := slices.Clone(salt)
	salt2[0] ^= 1
	c, _ := Argon2id([]byte("pw"), salt2, p, 32)
	if !bytes.Equal(a, b) || bytes.Equal(a, c) || len(a) != 32 {
		t.Errorf("a %x b %x c %x", a, b, c)
	}
}

func TestArgon2LongOutputsWork(t *testing.T) {
	out, err := Argon2id([]byte{1}, repeat(0, 8), Argon2Parameters{1, 1, 3}, 100)
	if err != nil || len(out) != 100 {
		t.Errorf("%d %v", len(out), err)
	}
}

func TestValidatedNeverAcceptsOutOfRangeValues(t *testing.T) {
	for _, passes := range []uint8{0, 1, 2, 3, 9, 10, 11, 12, 128, 255} {
		for lanes := range 256 {
			for exponent := range 256 {
				p := Argon2Parameters{passes, uint8(lanes), uint8(exponent)}
				accepted, err := p.Validated()
				if err != nil {
					continue
				}
				if accepted != p || passes < 1 || passes > 10 || lanes < 1 || lanes > 8 || exponent > 18 ||
					1<<exponent < 8*lanes {
					t.Fatalf("accepted %v", p)
				}
			}
		}
	}
}

func TestBlake2bMatchesRFC7693(t *testing.T) {
	got, err := Blake2b([]byte("abc"), 64)
	if err != nil {
		t.Fatal(err)
	}
	want := "ba80a53f981c4d0d6a2797b69f12f6e94c212f14685ac4b74b12bb6fdbffa2d1" +
		"7d87c5392aab792dc252d5de4533cc9518d38aa8dbf1925ab92386edd4009923"
	if hex.EncodeToString(got) != want {
		t.Errorf("got %x", got)
	}
}

// The phone's own BLAKE2b (Blake2b.swift) on input across a block boundary, at a short length.
func TestBlake2bMatchesThePhone(t *testing.T) {
	got, err := Blake2b(repeat(7, 257), 32)
	if err != nil {
		t.Fatal(err)
	}
	if want := "d0b10e229a3d989562ed77da45bcbc9dc775790e6741718e92fc1d26fad59705"; hex.EncodeToString(got) != want {
		t.Errorf("got %x, want %s", got, want)
	}
}

func TestBlake2bRefusesBadLengths(t *testing.T) {
	for _, n := range []int{0, 65} {
		if _, err := Blake2b(nil, n); !errors.Is(err, ErrMalformed) {
			t.Errorf("length %d: %v", n, err)
		}
	}
}

func TestBlake2bHandlesBlockBoundaries(t *testing.T) {
	seen := map[string]bool{}
	for _, n := range []int{0, 1, 127, 128, 129, 255, 256, 257} {
		h, err := Blake2b(repeat(7, n), 32)
		if err != nil {
			t.Fatal(err)
		}
		seen[string(h)] = true
	}
	if len(seen) != 8 {
		t.Errorf("%d distinct hashes", len(seen))
	}
}

func TestSealThenOpenRoundTrips(t *testing.T) {
	for _, plaintext := range [][]byte{{}, []byte(`{"accounts":[]}`)} {
		sealed, err := SealMessage(plaintext, passphrase, fast)
		if err != nil {
			t.Fatal(err)
		}
		opened, err := OpenMessage(sealed, passphrase)
		if err != nil || !bytes.Equal(opened, plaintext) {
			t.Errorf("opened %q, %v", opened, err)
		}
	}
}

func TestSealThenOpenRoundTripsAcrossChunks(t *testing.T) {
	// 4 MiB chunks: a literal packet of exactly one chunk (1 + 5 header octets, 6 octets of format, name and
	// date), and one that spills a few octets into a second chunk.
	for _, count := range []int{4_194_292, 4_194_400} {
		plaintext := make([]byte, count)
		for i := range plaintext {
			plaintext[i] = byte(i*31 + i>>9)
		}
		sealed, err := SealMessage(plaintext, passphrase, tiny)
		if err != nil {
			t.Fatal(err)
		}
		opened, err := OpenMessage(sealed, passphrase)
		if err != nil || !bytes.Equal(opened, plaintext) {
			t.Errorf("%d: %v", count, err)
		}
	}
}

func TestSealingTwiceGivesDifferentMessages(t *testing.T) {
	a, _ := SealMessage([]byte("same"), passphrase, tiny)
	b, _ := SealMessage([]byte("same"), passphrase, tiny)
	if bytes.Equal(a, b) {
		t.Error("two seals are the same")
	}
}

func TestWrongPassphraseIsRefused(t *testing.T) {
	sealed, _ := SealMessage([]byte("secret"), passphrase, fast)
	if _, err := OpenMessage(sealed, []byte("correct horse battery stapler")); !errors.Is(err, ErrWrongPassphrase) {
		t.Errorf("got %v", err)
	}
}

func TestFlippedCiphertextByteIsRefused(t *testing.T) {
	sealed, _ := SealMessage(repeat(0x41, 300), passphrase, tiny)
	// The SKESK's encrypted session key, the SEIPD's chunk (start and middle), its chunk tag and its final tag.
	skesk := 2 + 85
	for _, position := range []int{skesk - 20, skesk + 50, len(sealed) - 200, len(sealed) - 20, len(sealed) - 1} {
		damaged := slices.Clone(sealed)
		damaged[position] ^= 1
		_, err := OpenMessage(damaged, passphrase)
		if !errors.Is(err, ErrMalformed) && !errors.Is(err, ErrWrongPassphrase) {
			t.Errorf("position %d: %v", position, err)
		}
	}
}

func TestTruncatedMessageIsRefused(t *testing.T) {
	sealed, _ := SealMessage([]byte("secret"), passphrase, tiny)
	for _, n := range []int{0, 1, 10, len(sealed) - 16, len(sealed) - 1} {
		if _, err := OpenMessage(sealed[:n], passphrase); err == nil {
			t.Errorf("%d octets opened", n)
		}
	}
}

// RFC 9580 Appendix A.11: "Hello, world!" encrypted with the passphrase "password", AES-128, AEAD-GCM and the
// iterated and salted S2K, followed by a padding packet inside the encrypted data.
func TestOpensRFC9580GCMSample(t *testing.T) {
	skesk := unhex(t, `
		c3 3c 06 1a 07 03 0b 03 08 e9 d3 97 85 b2 07 00 08 ff b4 2e 7c 48 3e f4 88 44 57 cb 37 26 b9 b3
		db 9f f7 76 e5 f4 d9 a4 09 52 e2 44 72 98 85 1a bf ff 75 26 df 2d d5 54 41 75 79 a7 79 9f`)
	seipd := unhex(t, `
		d2 69 02 07 03 06 fc b9 44 90 bc b9 8b bd c9 d1 06 c6 09 02 66 94 0f 72 e8 9e dc 21 b5 59 6b 15
		76 b1 01 ed 0f 9f fc 6f c6 d6 5b bf d2 4d cd 07 90 96 6e 6d 1e 85 a3 00 53 78 4c b1 d8 b6 a0 69
		9e f1 21 55 a7 b2 ad 62 58 53 1b 57 65 1f d7 77 79 12 fa 95 e3 5d 9b 40 21 6f 69 a4 c2 48 db 28
		ff 43 31 f1 63 29 07 39 9e 6f f9`)
	message := append(slices.Clone(skesk), seipd...)
	opened, err := OpenMessage(message, []byte("password"))
	if err != nil || string(opened) != "Hello, world!" {
		t.Errorf("opened %q, %v", opened, err)
	}
	if _, err := OpenMessage(message, []byte("pass")); !errors.Is(err, ErrWrongPassphrase) {
		t.Errorf("wrong passphrase: %v", err)
	}
}

// RFC 9580 Appendix A.12.1: a v4 SKESK and a v1 SEIPD, which this reader does not take.
func TestRefusesVersion4SKESK(t *testing.T) {
	message, err := base64.StdEncoding.DecodeString("wycEBwScUvg8J/leUNU1RA7N/zE2AQQVnlL8rSLPP5VlQsunlO+ECxHSPgGYGKY+" +
		"YJz4u6F+DDlDBOr5NRQXt/KJIf4m4mOlKyC/uqLbpnLJZMnTq3o79GxBTdIdOzhH" + "XfA3pqV4mTzF")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenMessage(message, []byte("password")); !errors.Is(err, ErrUnsupported) {
		t.Errorf("got %v", err)
	}
}

// A message the phone sealed (SymmetricMessage.swift) opens here.
func TestOpensAMessageThePhoneSealed(t *testing.T) {
	message, err := os.ReadFile("testdata/swift-message.pgp")
	if err != nil {
		t.Fatal(err)
	}
	opened, err := OpenMessage(message, passphrase)
	if err != nil || string(opened) != "written by the phone" {
		t.Errorf("opened %q, %v", opened, err)
	}
}

func TestRefusesCostlyArgon2Parameters(t *testing.T) {
	sealed, _ := SealMessage([]byte("secret"), passphrase, tiny)
	// Packet header (2), version, count, cipher, AEAD, S2K length, S2K type and 16 octets of salt: then t, p, m.
	costly := slices.Clone(sealed)
	costly[26] = 30
	if _, err := OpenMessage(costly, passphrase); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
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

func TestRefusesWellFormedShapesItDoesNotTakeAsUnsupported(t *testing.T) {
	sealed, _ := SealMessage([]byte("secret"), passphrase, tiny)
	packets, err := readPackets(sealed, 2)
	if err != nil {
		t.Fatal(err)
	}
	skeskPacket := mustPacket(t, packets[0].typ, packets[0].body)
	marker := mustPacket(t, 10, []byte("PGP"))
	padding := mustPacket(t, 21, []byte{1, 2, 3})
	outer := [][]byte{
		concat(skeskPacket, sealed),                       // two SKESKs
		concat(marker, sealed),                            //
		sealed[len(skeskPacket):],                         // a SEIPD alone
		concat(sealed, padding, skeskPacket),              // padding that does not trail
		concat(bytes.Repeat(padding, maxPackets), sealed), //
	}
	for i, m := range outer {
		if _, err := OpenMessage(m, passphrase); !errors.Is(err, ErrUnsupported) {
			t.Errorf("outer %d: %v", i, err)
		}
	}
	literal := mustPacket(t, 11, append([]byte{0x62, 0, 0, 0, 0, 0}, "data"...))
	inner := [][]byte{
		concat(literal, literal),
		mustPacket(t, 8, []byte{0}), // compressed data
		mustPacket(t, 11, append([]byte{0x6d, 0, 0, 0, 0, 0}, "mime"...)), // format m
	}
	for i, packets := range inner {
		m, err := sealPackets(packets, passphrase, tiny)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := OpenMessage(m, passphrase); !errors.Is(err, ErrUnsupported) {
			t.Errorf("inner %d: %v", i, err)
		}
	}
	if _, err := OpenMessage(nil, passphrase); !errors.Is(err, ErrMalformed) {
		t.Errorf("empty message: %v", err)
	}
	empty, _ := sealPackets(nil, passphrase, tiny)
	if _, err := OpenMessage(empty, passphrase); !errors.Is(err, ErrMalformed) {
		t.Errorf("no literal: %v", err)
	}
}

func TestIgnoresTrailingPaddingPackets(t *testing.T) {
	padding := mustPacket(t, 21, []byte{9, 9, 9})
	literal := mustPacket(t, 11, append([]byte{0x62, 0, 0, 0, 0, 0}, "data"...))
	m, err := sealPackets(concat(literal, padding, padding), passphrase, tiny)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := OpenMessage(concat(m, padding, padding), passphrase)
	if err != nil || string(opened) != "data" {
		t.Errorf("opened %q, %v", opened, err)
	}
}

func TestOpensASEIPDInPartialLengths(t *testing.T) {
	plaintext := make([]byte, 3000)
	for i := range plaintext {
		plaintext[i] = byte(i)
	}
	literal := partiallyEncoded(t, 11, append([]byte{0x62, 0, 0, 0, 0, 0}, plaintext...))
	sealed, err := sealPackets(literal, passphrase, tiny)
	if err != nil {
		t.Fatal(err)
	}
	packets, err := readPackets(sealed, 2)
	if err != nil {
		t.Fatal(err)
	}
	m := concat(mustPacket(t, packets[0].typ, packets[0].body), partiallyEncoded(t, packets[1].typ, packets[1].body))
	opened, err := OpenMessage(m, passphrase)
	if err != nil || !bytes.Equal(opened, plaintext) {
		t.Errorf("%v", err)
	}
}

func TestRefusesOversizeInput(t *testing.T) {
	if _, err := OpenMessage(repeat(0xc3, MaxMessageSize+1), passphrase); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
	if _, err := SealMessage(make([]byte, MaxMessageSize+1), passphrase, tiny); !errors.Is(err, ErrTooLarge) {
		t.Errorf("seal: %v", err)
	}
}

func TestOpensArbitraryBytesWithoutCrashing(t *testing.T) {
	r := splitMix64(0x5e70f11e)
	for range 2000 {
		_, _ = OpenMessage(r.bytes(int(r.next()%4097)), passphrase)
	}
	sealed, _ := SealMessage([]byte("mutate me"), passphrase, tiny)
	// The Argon2 cost octets (24...26) are left alone: changing them only makes a valid, slower key derivation,
	// which TestRefusesCostlyArgon2Parameters covers.
	var positions []int
	for i := range sealed {
		if i < 24 || i > 26 {
			positions = append(positions, i)
		}
	}
	for round := range 2000 {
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
		if _, err := OpenMessage(mutated, passphrase); err != nil {
			var e Error
			if !errors.As(err, &e) {
				t.Fatalf("not a setup error: %v", err)
			}
		}
	}
}

func TestWordListHas7776UniqueWords(t *testing.T) {
	words, err := WordList()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, w := range words {
		seen[w] = true
	}
	if len(words) != 7776 || len(seen) != 7776 {
		t.Errorf("%d words, %d unique", len(words), len(seen))
	}
}

func TestGeneratedPassphraseHasSixListedWords(t *testing.T) {
	words, _ := WordList()
	pass, err := GeneratePassphrase()
	if err != nil {
		t.Fatal(err)
	}
	if len(pass.Words()) != 6 {
		t.Fatalf("%d words", len(pass.Words()))
	}
	for _, w := range pass.Words() {
		if !slices.Contains(words, w) {
			t.Errorf("%q is not listed", w)
		}
	}
	other, _ := GeneratePassphrase()
	if other.Equal(pass) {
		t.Error("two passphrases are the same")
	}
}

func TestTypedPassphraseForgivesCaseAndSpacing(t *testing.T) {
	pass, _ := GeneratePassphrase()
	upper := make([]string, 0, 6)
	for _, w := range pass.Words() {
		upper = append(upper, strings.ToUpper(w))
	}
	messy := "  " + strings.Join(upper, " -  ") + " "
	for _, typed := range []string{messy, pass.Display()} {
		got, err := ParsePassphrase(typed)
		if err != nil || !got.Equal(pass) {
			t.Errorf("typed %v: %v", got, err)
		}
	}
}

func TestGeneratedPassphrasesNeverHoldAHyphenatedWordAndTypeBack(t *testing.T) {
	for range 2000 {
		pass, err := GeneratePassphrase()
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range pass.Words() {
			if strings.Contains(w, "-") {
				t.Fatalf("hyphenated %q", w)
			}
		}
		back, err := ParsePassphrase(pass.Display())
		if err != nil || !back.Equal(pass) {
			t.Fatalf("typed back: %v", err)
		}
	}
}

func TestPrintingNeverShowsTheWords(t *testing.T) {
	pass, _ := GeneratePassphrase()
	for _, shown := range []string{fmt.Sprint(pass), fmt.Sprintf("%v %+v %#v %s", pass, pass, pass, pass),
		fmt.Sprintf("%v", &pass), fmt.Sprintf("%#v", &pass)} {
		tokens := strings.FieldsFunc(strings.ToLower(shown), func(r rune) bool { return r < 'a' || r > 'z' })
		for _, w := range pass.Words() {
			if slices.Contains(tokens, w) {
				t.Errorf("%q shows %q", shown, w)
			}
		}
	}
}

// A passphrase the owner chose is any text: it seals a file and opens it again, however the
// keyboard composed its letters.
func TestAPassphraseOfTheOwnersOwnSealsAndOpens(t *testing.T) {
	composed, decomposed := "Blåbärssoppa på söndag", "Blåbärssoppa på söndag"
	a, err := ParsePassphrase(" " + composed + " ")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParsePassphrase(decomposed)
	if err != nil || !a.Equal(b) {
		t.Fatalf("not the same passphrase: %v", err)
	}
	sealed, err := SealMessage([]byte("plain"), []byte(a.Display()), small)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := OpenMessage(sealed, []byte(b.Display()))
	if err != nil || string(plain) != "plain" {
		t.Fatalf("%q %v", plain, err)
	}
}

func TestNothingOrTooMuchIsNoPassphrase(t *testing.T) {
	for _, typed := range []string{"", "  \t\n", strings.Repeat("a", 1025), "\xff\xfe"} {
		if _, err := ParsePassphrase(typed); !errors.Is(err, ErrMalformed) {
			t.Errorf("%.20q: %v", typed, err)
		}
	}
}

func TestWeakPassphrasesAreRefusedAndOrdinaryOnesAreNot(t *testing.T) {
	for _, weak := range []string{"hunter2", "password123", "letmein", "12345678", "aaaaaaaaaaaa", "abcdefgh12345",
		"qwertyuiop123", "Password1!", "one two", "abacus abacus abacus abacus abacus abacus"} {
		p := typed(t, weak)
		if err := p.CheckStrength(); !errors.Is(err, ErrWeakPassphrase) {
			t.Errorf("%q passes: %v", weak, err)
		}
	}
	for _, fine := range []string{"correct horse battery", "k3Jp9xQmzV", "blåbärssoppa på söndag", "my dog Bruno chases cars", "stRong de!io 54kQp", "abacus abdomen abdominal abide abiding ability"} {
		if err := typed(t, fine).CheckStrength(); err != nil {
			t.Errorf("%q: %v", fine, err)
		}
	}
	for range 50 {
		if err := generated(t).CheckStrength(); err != nil {
			t.Fatal(err)
		}
	}
}
