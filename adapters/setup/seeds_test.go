// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"os"
	"strings"
	"testing"
)

// packetsSeeds are FuzzPackets's seeds, run as unit cases by TestPacketsSeeds.
func packetsSeeds(f testing.TB, add func(b []byte)) {
	add(mustPacket(f, literalType, []byte("body")))
	add(partiallyEncoded(f, seipdType, make([]byte, 1500)))
	add([]byte{0xC0 | literalType, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF})
}

func TestPacketsSeeds(t *testing.T) {
	packetsSeeds(t, func(b []byte) { checkPackets(t, b) })
}

func checkPackets(t *testing.T, b []byte) {
	packets, err := readPackets(b, 8)
	if err != nil {
		if !isSetupError(err) {
			t.Fatalf("not a setup error: %v", err)
		}
		return
	}
	total := 0
	for _, p := range packets {
		total += len(p.body)
		if p.typ == 0 || p.typ > 63 {
			t.Fatalf("type %d", p.typ)
		}
	}
	if total > len(b) || len(packets) > 8 {
		t.Fatalf("%d packets, %d octets of bodies from %d", len(packets), total, len(b))
	}
}

// parsePairingCodeSeeds are FuzzParsePairingCode's seeds, run as unit cases by
// TestParsePairingCodeSeeds.
func parsePairingCodeSeeds(_ testing.TB, add func(text string)) {
	add(GeneratePairingCode(RoleSends, "Anna‏ 👨‍👩‍👧").Text())
	add("OWSETUP:")
	add("https://example.org")
	older := GeneratePairingCode(RoleReceives, "x").Binary()
	older[0] = 1
	add(codeText(older))
}

func TestParsePairingCodeSeeds(t *testing.T) {
	parsePairingCodeSeeds(t, func(text string) { checkParsePairingCode(t, text) })
}

func checkParsePairingCode(t *testing.T, text string) {
	code, err := ParsePairingCode(text)
	if err != nil {
		if !isSetupError(err) {
			t.Fatalf("not a setup error: %v", err)
		}
		return
	}
	if len(code.Secret) != 32 || len(code.Service) != 12 || len(code.Device) > 64 {
		t.Fatalf("read %+v", code)
	}
	again, err := ParsePairingCode(code.Text())
	if err != nil || !again.Equal(code) {
		t.Fatalf("does not read back: %v", err)
	}
}

// parsePassphraseSeeds are FuzzParsePassphrase's seeds, run as unit cases by
// TestParsePassphraseSeeds.
func parsePassphraseSeeds(_ testing.TB, add func(typed string)) {
	add("abacus abdomen abdominal abide abiding ability")
	add("ABACUS-abdomen - abdominal abide abiding ability")
	add("t-shirt yo-yo drop-down felt-tip abacus abide")
	add("Bla\u030ab\u0061\u0308r soppa 2026!")
}

func TestParsePassphraseSeeds(t *testing.T) {
	parsePassphraseSeeds(t, func(typed string) { checkParsePassphrase(t, typed) })
}

func checkParsePassphrase(t *testing.T, typed string) {
	share := StrengthShare(typed)
	if share < 0 || share > 100 {
		t.Fatalf("strength share out of range: %d", share)
	}
	pass, err := ParsePassphrase(typed)
	if err != nil {
		if !isSetupError(err) {
			t.Fatalf("not a setup error: %v", err)
		}
		if share != 0 {
			t.Fatalf("no passphrase, yet %d%% of the way", share)
		}
		return
	}
	again, err := ParsePassphrase(pass.Display())
	if err != nil || !again.Equal(pass) {
		t.Fatalf("does not read back: %v", err)
	}
	// All the way exactly when the check passes it.
	if (pass.CheckStrength() == nil) != (share == 100) {
		t.Fatalf("share %d against the check", share)
	}
}

// decodeBundleSeeds are FuzzDecodeBundle's seeds, run as unit cases by TestDecodeBundleSeeds.
func decodeBundleSeeds(_ testing.TB, add func(doc []byte)) {
	if good, err := goWrittenBundle().Encode(); err == nil {
		add(good)
	}
	add([]byte(`{"version":1,"created":"2027-01-15T08:00:00Z","device":"x","parts":{"a":{"version":1,"content":"AAAA"}}}`))
	add([]byte(`{"version":2,"created":"2027-01-15T09:00:00+01:00","device":"x","parts":{}}`))
}

func TestDecodeBundleSeeds(t *testing.T) {
	decodeBundleSeeds(t, func(doc []byte) { checkDecodeBundle(t, doc) })
}

func checkDecodeBundle(t *testing.T, doc []byte) {
	b, err := DecodeBundle(doc)
	if err != nil {
		if !isSetupError(err) {
			t.Fatalf("not a setup error: %v", err)
		}
		return
	}
	if b.Version != BundleVersion || len(b.Parts) > MaxParts {
		t.Fatalf("read %d parts of version %d", len(b.Parts), b.Version)
	}
	for name, p := range b.Parts {
		if len(p.Content) > MaxPartSize {
			t.Fatalf("part %q of %d octets", name, len(p.Content))
		}
		if label, ok := b.Label(name); ok && (label == "" || len(label) > MaxTitle) {
			t.Fatalf("label %q", label)
		}
	}
	if len(b.ShownDevice()) > MaxTitle {
		t.Fatal("device shown too long")
	}
}

// recordsSeeds are FuzzRecords's seeds, run as unit cases by TestRecordsSeeds.
func recordsSeeds(_ testing.TB, add func(split byte, data []byte, which byte)) {
	add(byte(5), append(header(1, 14), `{"device":"x"}`...), byte(1))
	add(byte(5), append(header(2, 3), "abc"...), byte(0))
	add(byte(5), header(4, 0), byte(2))
	hello := `{"device":"x","code":{"share":"` + strings.Repeat("A", 43) + `=","tag":"` + strings.Repeat("A", 43) + `="},"parts":{"sync":{"id":"a"}}}`
	add(byte(5), append(header(1, len(hello)), hello...), byte(1))
	approve := `{"uri":"https://auth.example.org/device","userCode":"WDJB-MJHT","expiresIn":600}`
	add(byte(5), append(header(5, len(approve)), approve...), byte(4))
	done := `{"restored":true,"signedIn":false}`
	add(byte(5), append(header(3, len(done)), done...), byte(4))
	share := `{"share":"4qEJfA8kUC2gPbgjyEGB1mNkmcE8+DgVNQfx0iE+Mzo="}`
	add(byte(5), append(header(6, len(share)), share...), byte(5))
	offer := `{"share":"4qEJfA8kUC2gPbgjyEGB1mNkmcE8+DgVNQfx0iE+Mzo=","parts":{"sync":{"number":2}}}`
	add(byte(5), append(header(6, len(offer)), offer...), byte(5))
	confirm := `{"tag":"` + strings.Repeat("A", 43) + `="}`
	add(byte(5), append(header(7, len(confirm)), confirm...), byte(6))
}

func TestRecordsSeeds(t *testing.T) {
	recordsSeeds(t, func(split byte, data []byte, which byte) { checkRecords(t, split, data, which) })
}

func checkRecords(t *testing.T, split byte, data []byte, which byte) {
	s := connected(t, false)
	k := min(int(split), len(data))
	_ = s.sender.sendMessages(bg, [][]byte{data[:k], data[k:]})
	s.senderEnd.Close()
	var err error
	switch which % 7 {
	case 0:
		_, err = s.receiver.ReceiveBundle(bg)
	case 1:
		_, err = s.receiver.ReceiveHello(bg, 0)
	case 2:
		_, err = s.receiver.ReceiveDone(bg)
	case 5:
		_, err = s.receiver.ReceiveCodeOffer(bg)
	case 6:
		err = s.receiver.ReceiveConfirm(bg)
	case 4:
		// As the sender after its bundle went, where an approve may come.
		s.receiver.bundleSent = true
		_, _, err = s.receiver.ReceiveAfterBundle(bg)
	default:
		err = s.receiver.UntilLeft(bg)
	}
	if err != nil && !isSetupError(err) {
		t.Fatalf("not a setup error: %v", err)
	}
}

// symmetricOpenSeeds are FuzzSymmetricOpen's seeds, run as unit cases by TestSymmetricOpenSeeds.
func symmetricOpenSeeds(f testing.TB, add func(message []byte)) {
	sealed, err := SealMessage([]byte("fuzz me"), passphrase, tiny)
	if err != nil {
		f.Fatal(err)
	}
	add(sealed)
	if phone, err := os.ReadFile("testdata/swift-message.pgp"); err == nil {
		add(phone)
	}
	add([]byte{0xC3, 0x00})
}

func TestSymmetricOpenSeeds(t *testing.T) {
	symmetricOpenSeeds(t, func(message []byte) { checkSymmetricOpen(t, message) })
}

func checkSymmetricOpen(t *testing.T, message []byte) {
	// A reader with a limit refuses a costly message before any work, cheap or not.
	if _, err := OpenMessageWith(message, passphrase, Argon2Parameters{Passes: 1, Lanes: 1, MemoryExponent: 3}); err != nil && !isSetupError(err) {
		t.Fatalf("not a setup error with a limit: %v", err)
	}
	if !cheap(message) {
		return
	}
	if _, err := OpenMessage(message, passphrase); err != nil && !isSetupError(err) {
		t.Fatalf("not a setup error: %v", err)
	}
}

// cheap is false for a message whose key derivation would cost more than a fuzzing round can spend: what the
// cost octets say is a valid, slow derivation, which TestRefusesCostlyArgon2Parameters covers.
func cheap(message []byte) bool {
	packets, err := readPackets(message, maxPackets)
	if err != nil {
		return true
	}
	for _, p := range packets {
		if p.typ != tagSKESK {
			continue
		}
		k, err := parseSessionKeyPacket(p.body)
		if err == nil && k.s2k.argon && (k.s2k.params.MemoryExponent > 10 || k.s2k.params.Passes > 2) {
			return false
		}
		if err == nil && !k.s2k.argon && k.s2k.count > 1<<20 {
			return false
		}
	}
	return true
}
