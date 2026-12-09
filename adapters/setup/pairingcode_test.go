// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"strings"
	"testing"
	"unicode/utf8"
)

// codeText is the text of a code whose binary is b, as a newer or broken writer would make it.
func codeText(b []byte) string { return "OWSETUP:" + base64.RawURLEncoding.EncodeToString(b) }

func TestPairingCodeRoundTripsThroughText(t *testing.T) {
	code := GeneratePairingCode(RoleSends, "Anna’s iPhone")
	if code.Version != 1 || len(code.Secret) != 32 || len(code.Service) != 12 ||
		strings.Trim(code.Service, "0123456789abcdef") != "" || !strings.HasPrefix(code.Text(), "OWSETUP:") {
		t.Fatalf("generated %v", code)
	}
	read, err := ParsePairingCode(code.Text())
	if err != nil || !read.Equal(code) {
		t.Errorf("read back: %v", err)
	}
	if bytes.Equal(GeneratePairingCode(RoleSends, "x").Secret, code.Secret) {
		t.Error("two secrets are the same")
	}
}

// A code the phone made (PairingCode.swift) reads here, and the same fields make the same text.
func TestPairingCodeMatchesThePhone(t *testing.T) {
	const phone = "OWSETUP:AQEAAQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHwwwMTIzNDU2Nzg5YWI_QW5uYeKAjyDwn5Go4oCN8J-RqeKAjfC" +
		"fkacgw6nDqcOpw6nDqcOpw6nDqcOpw6nDqcOpw6nDqcOpw6nDqcOp"
	secret := make([]byte, 32)
	for i := range secret {
		secret[i] = byte(i)
	}
	device := "Anna‏ 👨‍👩‍👧 " + strings.Repeat("é", 40)
	made := PairingCode{Version: 1, Role: RoleReceives, Secret: secret, Service: "0123456789ab", Device: device}
	if made.Text() != phone {
		t.Errorf("made %s", made.Text())
	}
	read, err := ParsePairingCode(phone)
	if err != nil {
		t.Fatal(err)
	}
	if read.Role != RoleReceives || !bytes.Equal(read.Secret, secret) || read.Service != "0123456789ab" ||
		read.Device != "Anna 👨👩👧 "+strings.Repeat("é", 18) || read.Text() != phone {
		t.Errorf("read %+v", read)
	}
}

func TestPairingCodeCutsALongDeviceNameAtACharacter(t *testing.T) {
	name := strings.Repeat("ö", 50) // 100 octets
	code := GeneratePairingCode(RoleReceives, name)
	if len(code.Device) > 64 || !strings.HasPrefix(name, code.Device) {
		t.Errorf("device %q", code.Device)
	}
	read, err := ParsePairingCode(code.Text())
	if err != nil || read.Device != code.Device || !utf8.ValidString(read.Device) {
		t.Errorf("read %q, %v", read.Device, err)
	}
	// A letter and its combining accent are one character: never cut between them.
	decomposed := strings.Repeat("é", 30) // 90 octets, 30 characters of 3
	if got := GeneratePairingCode(RoleReceives, decomposed).Device; got != strings.Repeat("é", 21) {
		t.Errorf("decomposed cut to %q", got)
	}
	family := strings.Repeat("x", 60) + "👨‍👩" // the family does not fit whole
	if got := GeneratePairingCode(RoleReceives, family).Device; got != strings.Repeat("x", 60) {
		t.Errorf("joined emoji cut to %q", got)
	}
}

func TestPairingCodeReadsTheDeviceNameCleaned(t *testing.T) {
	code := GeneratePairingCode(RoleSends, "x")
	code.Device = "Anna‮enohp\u0007‏"
	if read, err := ParsePairingCode(code.Text()); err != nil || read.Device != "Annaenohp" {
		t.Errorf("read %q, %v", read.Device, err)
	}
	code.Device = "\u0000‭"
	if read, err := ParsePairingCode(code.Text()); err != nil || read.Device != "" {
		t.Errorf("read %q, %v", read.Device, err)
	}
}

// The prologue is the octets the code was read from: cleaning the name never changes them.
func TestPairingCodeKeepsTheOctetsItWasReadFrom(t *testing.T) {
	code := GeneratePairingCode(RoleSends, "Anna‏ 👨‍👩‍👧")
	read, err := ParsePairingCode(code.Text())
	if err != nil {
		t.Fatal(err)
	}
	if read.Device != "Anna 👨👩👧" || !bytes.Equal(read.Binary(), code.Binary()) || !read.Equal(code) {
		t.Errorf("read %q %x", read.Device, read.Binary())
	}
	changed := read
	changed.Secret = GeneratePairingCode(RoleSends, "x").Secret
	if bytes.Equal(changed.Binary(), code.Binary()) {
		t.Error("a changed code kept the octets it was read from")
	}
}

func TestPairingCodeNeverShowsItsSecret(t *testing.T) {
	code := GeneratePairingCode(RoleSends, "x")
	secretHex := hex.EncodeToString(code.Secret)
	for _, shown := range []string{fmt.Sprint(code), fmt.Sprintf("%v %+v %#v %s", code, code, code, code),
		fmt.Sprintf("%+v %#v", &code, &code)} {
		if strings.Contains(shown, secretHex) || strings.Contains(shown, fmt.Sprint(code.Secret)) ||
			strings.Contains(shown, fmt.Sprintf("%d %d", code.Secret[0], code.Secret[1])) {
			t.Errorf("%q shows the secret", shown)
		}
	}
}

func TestPairingCodeRefusesNewerVersion(t *testing.T) {
	b := GeneratePairingCode(RoleSends, "x").Binary()
	b[0] = 2
	for _, text := range []string{codeText(b), codeText([]byte{9})} {
		if _, err := ParsePairingCode(text); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: %v", text, err)
		}
	}
}

func TestPairingCodeRefusesOtherQRText(t *testing.T) {
	long := GeneratePairingCode(RoleSends, "x").Text() + strings.Repeat("A", 300)
	for _, text := range []string{"https://example.org", "OWSETUP:", "OWSETUP:a+b/", long} {
		if _, err := ParsePairingCode(text); !errors.Is(err, ErrMalformed) {
			t.Errorf("%.40s: %v", text, err)
		}
	}
}

func TestPairingCodeRefusesBrokenFields(t *testing.T) {
	code := GeneratePairingCode(RoleSends, "x")
	badRole := code.Binary()
	badRole[1] = 3
	trailing := append(code.Binary(), 0)
	invalidName := code.Binary()
	invalidName[len(invalidName)-1] = 0xFF
	binaries := [][]byte{badRole, trailing, invalidName, code.Binary()[:len(code.Binary())-1], {0}, {}}
	for _, service := range []string{"ABCDEF123456", "abcdef12345", "abcdef1234567", "abcdefg12345", "abc def12345", ""} {
		other := code
		other.Service = service
		binaries = append(binaries, other.Binary())
	}
	for _, b := range binaries {
		if _, err := ParsePairingCode(codeText(b)); !errors.Is(err, ErrMalformed) {
			t.Errorf("%x: %v", b, err)
		}
	}
}

func TestPairingCodeReadsArbitraryTextWithoutCrashing(t *testing.T) {
	alphabet := []rune("OWSETUP:abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_+/=ö\u0000 ")
	pick := func() rune { return alphabet[mrand.IntN(len(alphabet))] }
	for range 2000 {
		random := make([]rune, mrand.IntN(300))
		for i := range random {
			random[i] = pick()
		}
		text := string(random)
		if mrand.IntN(2) == 0 {
			text = "OWSETUP:" + text
		}
		_, _ = ParsePairingCode(text)
	}
	valid := []rune(GeneratePairingCode(RoleReceives, "Mutated").Text())
	for range 2000 {
		mutated := append([]rune(nil), valid...)
		for range 1 + mrand.IntN(4) {
			i := mrand.IntN(len(mutated))
			switch mrand.IntN(3) {
			case 0:
				mutated = append(mutated[:i], mutated[i+1:]...)
			case 1:
				mutated = append(mutated[:i], append([]rune{pick()}, mutated[i:]...)...)
			default:
				mutated[i] = pick()
			}
			if len(mutated) == 0 {
				mutated = append([]rune(nil), valid...)
			}
		}
		if code, err := ParsePairingCode(string(mutated)); err == nil {
			if len(code.Secret) != 32 || len(code.Service) > 63 || len(code.Device) > 64 {
				t.Fatalf("read %+v", code)
			}
		}
	}
}
