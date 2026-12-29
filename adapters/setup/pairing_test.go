// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestPairingAndHandshake is what two devices agree on before they talk: the code one shows and the
// other scans, the Noise handshake keyed by it, and the packets the setup message is made of.
func TestPairingAndHandshake(t *testing.T) {
	if !t.Run("a code round trips through its text and matches the phone's", func(t *testing.T) {
		code := GeneratePairingCode(RoleSends, "Anna’s iPhone")
		if code.Version != 2 || len(code.Secret) != 32 || len(code.Service) != 12 ||
			strings.Trim(code.Service, "0123456789abcdef") != "" || !strings.HasPrefix(code.Text(), "OWSETUP:") {
			t.Fatalf("generated %v", code)
		}
		if read, err := ParsePairingCode(code.Text()); err != nil || !read.Equal(code) {
			t.Errorf("read back: %v", err)
		}
		if bytes.Equal(GeneratePairingCode(RoleSends, "x").Secret, code.Secret) {
			t.Error("two secrets are the same")
		}
		const phone = "OWSETUP:AgEAAQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHwwwMTIzNDU2Nzg5YWI_QW5uYeKAjyDwn5Go4oCN8J-RqeKAjfC" +
			"fkacgw6nDqcOpw6nDqcOpw6nDqcOpw6nDqcOpw6nDqcOpw6nDqcOp"
		secret := make([]byte, 32)
		for i := range secret {
			secret[i] = byte(i)
		}
		made := PairingCode{Version: 2, Role: RoleReceives, Secret: secret, Service: "0123456789ab",
			Device: "Anna‏ 👨‍👩‍👧 " + strings.Repeat("é", 40)}
		if made.Text() != phone {
			t.Errorf("made %s", made.Text())
		}
		read, err := ParsePairingCode(phone)
		if err != nil || read.Role != RoleReceives || !bytes.Equal(read.Secret, secret) ||
			read.Device != "Anna 👨👩👧 "+strings.Repeat("é", 18) || read.Text() != phone {
			t.Errorf("read %+v, %v", read, err)
		}
	}) {
		return
	}

	if !t.Run("the device name is cut at a character and cleaned, the octets read are kept, the secret is never shown", func(t *testing.T) {
		code := GeneratePairingCode(RoleReceives, strings.Repeat("ö", 50))
		if read, err := ParsePairingCode(code.Text()); len(code.Device) > MaxDevice || err != nil || read.Device != code.Device || !utf8.ValidString(read.Device) {
			t.Errorf("a long name: %q, %v", code.Device, err)
		}
		if got := GeneratePairingCode(RoleReceives, strings.Repeat("e\u0301", 30)).Device; got != strings.Repeat("e\u0301", 21) {
			t.Errorf("a letter and its accent are cut between: %q", got)
		}
		if got := GeneratePairingCode(RoleReceives, strings.Repeat("x", 60)+"👨‍👩").Device; got != strings.Repeat("x", 60) {
			t.Errorf("a joined emoji is cut: %q", got)
		}
		for device, want := range map[string]string{"Anna‮enohp\u0007‏": "Annaenohp", "\u0000‭": ""} {
			code.Device = device
			if read, err := ParsePairingCode(code.Text()); err != nil || read.Device != want {
				t.Errorf("%q read as %q, %v", device, read.Device, err)
			}
		}
		shown := GeneratePairingCode(RoleSends, "Anna‏ 👨‍👩‍👧")
		read, err := ParsePairingCode(shown.Text())
		if err != nil || read.Device != "Anna 👨👩👧" || !bytes.Equal(read.Binary(), shown.Binary()) || !read.Equal(shown) {
			t.Errorf("read %q %x, %v", read.Device, read.Binary(), err)
		}
		changed := read
		changed.Secret = GeneratePairingCode(RoleSends, "x").Secret
		if bytes.Equal(changed.Binary(), shown.Binary()) {
			t.Error("a changed code kept the octets it was read from")
		}
		secretHex := hex.EncodeToString(shown.Secret)
		for _, text := range []string{fmt.Sprintf("%v %+v %#v %s", shown, shown, shown, shown), fmt.Sprintf("%+v %#v", &shown, &shown)} {
			if strings.Contains(text, secretHex) || strings.Contains(text, fmt.Sprint(shown.Secret)) {
				t.Errorf("%q shows the secret", text)
			}
		}
	}) {
		return
	}

	if !t.Run("a code of a newer or an older version, other text or broken fields is refused", func(t *testing.T) {
		good := GeneratePairingCode(RoleSends, "x")
		older := good.Binary()
		older[0] = 1
		if _, err := ParsePairingCode(codeText(older)); !errors.Is(err, ErrOlderCode) {
			t.Errorf("a version 1 code: %v", err)
		}
		newer := good.Binary()
		newer[0] = 3
		for _, text := range []string{codeText(newer), codeText([]byte{9})} {
			if _, err := ParsePairingCode(text); !errors.Is(err, ErrUnsupported) {
				t.Errorf("%s: %v", text, err)
			}
		}
		for _, text := range []string{"https://example.org", "OWSETUP:", "OWSETUP:a+b/", good.Text() + strings.Repeat("A", 300)} {
			if _, err := ParsePairingCode(text); !errors.Is(err, ErrMalformed) {
				t.Errorf("%.40s: %v", text, err)
			}
		}
		badRole := good.Binary()
		badRole[1] = 3
		invalidName := good.Binary()
		invalidName[len(invalidName)-1] = 0xFF
		binaries := [][]byte{badRole, append(good.Binary(), 0), invalidName, good.Binary()[:len(good.Binary())-1], {0}, {}}
		for _, service := range []string{"ABCDEF123456", "abcdef12345", "abcdef1234567", "abcdefg12345", "abc def12345", ""} {
			other := good
			other.Service = service
			binaries = append(binaries, other.Binary())
		}
		for _, b := range binaries {
			if _, err := ParsePairingCode(codeText(b)); !errors.Is(err, ErrMalformed) {
				t.Errorf("%x: %v", b, err)
			}
		}
	}) {
		return
	}

	if !t.Run("the handshake matches the reference vectors and carries messages both ways", func(t *testing.T) {
		raw, err := os.ReadFile("testdata/noise-nnpsk0.json")
		if err != nil {
			t.Fatal(err)
		}
		var v noiseVector
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatal(err)
		}
		psk, prologue := unhex(t, v.PSK), unhex(t, v.Prologue)
		i, _ := NewNoiseHandshake(true, psk, prologue, unhex(t, v.InitiatorEphemeral))
		r, _ := NewNoiseHandshake(false, psk, prologue, unhex(t, v.ResponderEphemeral))
		first, err := i.WriteMessage()
		if err != nil || !bytes.Equal(first, unhex(t, v.Message1)) {
			t.Fatalf("message 1 %x, %v", first, err)
		}
		if err := r.ReadMessage(first); err != nil {
			t.Fatal(err)
		}
		second, err := r.WriteMessage()
		if err != nil || !bytes.Equal(second, unhex(t, v.Message2)) {
			t.Fatalf("message 2 %x, %v", second, err)
		}
		if err := i.ReadMessage(second); err != nil || !i.IsComplete() || !r.IsComplete() {
			t.Fatalf("not complete: %v", err)
		}
		sender, _ := i.Split()
		receiver, _ := r.Split()
		for _, m := range v.InitiatorToResponder {
			sealed, err := sender.Seal(unhex(t, m.Plaintext))
			if err != nil || !bytes.Equal(sealed, unhex(t, m.Ciphertext)) {
				t.Errorf("sealed %x, %v", sealed, err)
			}
			if opened, err := receiver.Open(sealed); err != nil || !bytes.Equal(opened, unhex(t, m.Plaintext)) {
				t.Errorf("opened %x, %v", opened, err)
			}
		}
		for _, m := range v.ResponderToInitiator {
			sealed, err := receiver.Seal(unhex(t, m.Plaintext))
			if err != nil || !bytes.Equal(sealed, unhex(t, m.Ciphertext)) {
				t.Errorf("sealed %x, %v", sealed, err)
			}
		}

		a, b := connectedTransports(t)
		for _, c := range []struct {
			from, to *NoiseTransport
			p        []byte
		}{{a, b, bytes.Repeat([]byte{7}, 5000)}, {b, a, []byte{}}, {a, b, []byte{1, 2, 3}}} {
			sealed, err := c.from.Seal(c.p)
			if opened, err2 := c.to.Open(sealed); err != nil || err2 != nil || !bytes.Equal(opened, c.p) {
				t.Errorf("%d octets: %v %v", len(c.p), err, err2)
			}
		}
		if _, err := a.Seal(make([]byte, NoiseMaxMessage)); !errors.Is(err, ErrTooLarge) {
			t.Errorf("over the limit: %v", err)
		}
		if largest, err := a.Seal(make([]byte, NoiseMaxMessage-16)); err != nil || len(largest) != NoiseMaxMessage {
			t.Errorf("largest %d, %v", len(largest), err)
		}
	}) {
		return
	}

	if !t.Run("another code, a call out of turn or an altered message ends the handshake", func(t *testing.T) {
		i, r := handshakes(t, repeat(8, 32), noisePrologue)
		first, _ := i.WriteMessage()
		if err := r.ReadMessage(first); !errors.Is(err, ErrHandshakeFailed) {
			t.Errorf("another secret: %v", err)
		}
		if _, err := r.WriteMessage(); !errors.Is(err, ErrMalformed) || r.IsComplete() {
			t.Errorf("a failed handshake goes on: %v", err)
		}
		i, r = handshakes(t, noisePSK, []byte("other"))
		first, _ = i.WriteMessage()
		if err := r.ReadMessage(first); !errors.Is(err, ErrHandshakeFailed) {
			t.Errorf("another prologue: %v", err)
		}
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		i, _ = NewNoiseHandshake(true, noisePSK, noisePrologue, key)
		r, _ = NewNoiseHandshake(false, noisePSK, noisePrologue, nil)
		m1, _ := i.WriteMessage()
		_ = r.ReadMessage(m1)
		wrong, _ := NewNoiseHandshake(true, repeat(9, 32), noisePrologue, key)
		_, _ = wrong.WriteMessage()
		second, _ := r.WriteMessage()
		if err := wrong.ReadMessage(second); !errors.Is(err, ErrHandshakeFailed) {
			t.Errorf("the initiator with another code: %v", err)
		}
		if _, err := NewNoiseHandshake(true, []byte{1, 2}, nil, nil); !errors.Is(err, ErrMalformed) {
			t.Errorf("a short secret: %v", err)
		}
		i, r = handshakes(t, noisePSK, noisePrologue)
		if _, err := r.WriteMessage(); !errors.Is(err, ErrMalformed) {
			t.Errorf("responder first: %v", err)
		}
		if err := i.ReadMessage(make([]byte, 48)); !errors.Is(err, ErrMalformed) {
			t.Errorf("initiator reads first: %v", err)
		}
		if _, err := i.Split(); !errors.Is(err, ErrMalformed) {
			t.Errorf("split before completion: %v", err)
		}
		m1, _ = i.WriteMessage()
		_ = r.ReadMessage(m1)
		m2, _ := r.WriteMessage()
		_ = i.ReadMessage(m2)
		if _, err := i.Split(); err != nil {
			t.Fatal(err)
		}
		if _, err := i.Split(); !errors.Is(err, ErrMalformed) {
			t.Errorf("second split: %v", err)
		}
		a, b := connectedTransports(t)
		altered, _ := a.Seal([]byte("secret"))
		altered[0] ^= 1
		valid, _ := a.Seal([]byte("next"))
		if _, err := b.Open(altered); !errors.Is(err, ErrHandshakeFailed) {
			t.Errorf("altered: %v", err)
		}
		if _, err := b.Open(valid); !errors.Is(err, ErrHandshakeFailed) {
			t.Errorf("after altered: %v", err)
		}
		if _, err := b.Seal([]byte{1}); !errors.Is(err, ErrHandshakeFailed) {
			t.Errorf("seal after altered: %v", err)
		}
	}) {
		return
	}

	t.Run("packets read what they write and refuse what they must", func(t *testing.T) {
		for _, c := range []struct{ n, header int }{{0, 2}, {191, 2}, {192, 3}, {8383, 3}, {8384, 6}} {
			body := make([]byte, c.n)
			for i := range body {
				body[i] = byte(i)
			}
			written := mustPacket(t, literalType, body)
			packets, err := readPackets(written, 1)
			if len(written)-c.n != c.header || err != nil || len(packets) != 1 || !bytes.Equal(packets[0].body, body) {
				t.Errorf("%d octets: header %d, %v", c.n, len(written)-c.n, err)
			}
		}
		for _, typ := range []byte{0, 64} {
			if _, err := writePacket(typ, nil); !errors.Is(err, ErrMalformed) {
				t.Errorf("type %d: %v", typ, err)
			}
		}
		body := make([]byte, 1500)
		for i := range body {
			body[i] = byte(i * 7)
		}
		for _, typ := range []byte{seipdType, literalType} {
			if packets, err := readPackets(partiallyEncoded(t, typ, body), 1); err != nil || len(packets) != 1 || !bytes.Equal(packets[0].body, body) {
				t.Errorf("partial lengths, type %d: %v", typ, err)
			}
		}
		for name, c := range map[string]struct {
			b    []byte
			want error
		}{
			"a first partial under 512": {slices.Concat([]byte{0xC0 | literalType, 0xE8}, repeat(1, 256), []byte{0x01, 0x02}), ErrMalformed},
			"partials on a SKESK":       {slices.Concat([]byte{0xC0 | 3, 0xE9}, repeat(1, 512), []byte{0}), ErrMalformed},
			"partials on padding":       {slices.Concat([]byte{0xC0 | 21, 0xE9}, repeat(1, 512), []byte{0}), ErrMalformed},
			"a legacy header":           {[]byte{0x80 | 11<<2, 0}, ErrUnsupported},
			"no format bit":             {[]byte{0x0B, 0}, ErrMalformed},
			"type zero":                 {[]byte{0xC0, 0}, ErrMalformed},
			"more packets than asked":   {slices.Concat(mustPacket(t, 21, nil), mustPacket(t, 21, nil)), ErrUnsupported},
		} {
			if _, err := readPackets(c.b, 1); !errors.Is(err, c.want) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
}
