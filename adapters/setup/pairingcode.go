// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Role is what the device that shows a pairing code does.
type Role uint8

const (
	// RoleReceives is a showing device that receives the setup.
	RoleReceives Role = 1
	// RoleSends is a showing device that sends it.
	RoleSends Role = 2
)

func (r Role) String() string {
	switch r {
	case RoleReceives:
		return "receives"
	case RoleSends:
		return "sends"
	}
	return fmt.Sprintf("Role(%d)", uint8(r))
}

const (
	// PairingCodeVersion is the version this build writes and the only one it pairs with: version 2
	// is the move with a confirmation code and parts in hello (the setup file's format).
	PairingCodeVersion = 2
	// PairingSecretSize is the secret's length in octets.
	PairingSecretSize = 32
	// MaxService is the longest service name, in UTF-8 octets (a DNS-SD instance name).
	MaxService = 63
	// MaxDevice is the longest device name, in UTF-8 octets.
	MaxDevice = 64
	// serviceLength is what a reader takes as the service: what Generate makes.
	serviceLength = 12
	// maxCodeText is the longest text read: more than any code of this version needs.
	maxCodeText = 256
	codePrefix  = "OWSETUP:"
)

// PairingCode is what the QR code of a direct move holds (the setup file's format, "The pairing code"): who
// shows it, the secret both sides prove they hold, the service the showing device listens on,
// and its name. Its text is read from a camera and is hostile. Printing it, or logging it with
// slog, never shows the secret.
//
// Binary: version(1) role(1) secret(32) serviceLength(1) service deviceLength(1) device. Text:
// "OWSETUP:" and the binary in base64url without padding.
type PairingCode struct {
	Version uint8
	Role    Role
	Secret  []byte
	Service string
	// Device is for display: a code read from text holds the name cleaned of control and format
	// characters.
	Device string
	// origin is the octets a code was read from, with the fields they gave: the prologue both
	// sides agree on, though the name shown is cleaned.
	origin *codeOrigin
}

type codeOrigin struct {
	version         uint8
	role            Role
	secret          []byte
	service, device string
	octets          []byte
}

func (o *codeOrigin) matches(c PairingCode) bool {
	return o.version == c.Version && o.role == c.Role && bytes.Equal(o.secret, c.Secret) && o.service == c.Service &&
		o.device == c.Device
}

// GeneratePairingCode is a new code: a random secret and service name, and the device's name cut to
// MaxDevice octets at a character.
func GeneratePairingCode(role Role, device string) PairingCode {
	return PairingCode{Version: PairingCodeVersion, Role: role, Secret: randomBytes(PairingSecretSize),
		Service: hex.EncodeToString(randomBytes(serviceLength / 2)), Device: cutText(device, MaxDevice)}
}

// Binary is the code's octets: those it was read from while its fields are as read, else made
// from its fields, with the service and device names cut to their caps at a character.
func (c PairingCode) Binary() []byte {
	if c.origin != nil && c.origin.matches(c) {
		return bytes.Clone(c.origin.octets)
	}
	service := cutText(c.Service, MaxService)
	device := cutText(c.Device, MaxDevice)
	out := make([]byte, 0, 4+len(c.Secret)+len(service)+len(device))
	out = append(out, c.Version, byte(c.Role))
	out = append(out, c.Secret...)
	out = append(append(out, byte(len(service))), service...)
	return append(append(out, byte(len(device))), device...)
}

// Text is what the QR code holds.
func (c PairingCode) Text() string {
	return codePrefix + base64.RawURLEncoding.EncodeToString(c.Binary())
}

// Equal is true when both codes' octets are: a code read from another's text equals it.
func (c PairingCode) Equal(o PairingCode) bool { return bytes.Equal(c.Binary(), o.Binary()) }

// ParsePairingCode reads a code's text. A newer version is ErrUnsupported; anything else that is
// not a code is ErrMalformed.
func ParsePairingCode(text string) (PairingCode, error) {
	if len(text) > maxCodeText || !strings.HasPrefix(text, codePrefix) {
		return PairingCode{}, ErrMalformed
	}
	body := text[len(codePrefix):]
	if body == "" || len(body)%4 == 1 {
		return PairingCode{}, ErrMalformed
	}
	for i := range len(body) {
		c := body[i]
		if !('A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_') {
			return PairingCode{}, ErrMalformed
		}
	}
	binary, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return PairingCode{}, ErrMalformed
	}
	return readPairingCode(binary)
}

func readPairingCode(b []byte) (PairingCode, error) {
	r := byteReader{b: b}
	version, err := r.byte()
	if err != nil || version < 1 {
		return PairingCode{}, ErrMalformed
	}
	if version > PairingCodeVersion {
		return PairingCode{}, ErrUnsupported
	}
	if version < PairingCodeVersion {
		return PairingCode{}, ErrOlderCode
	}
	role, err := r.byte()
	if err != nil || (Role(role) != RoleReceives && Role(role) != RoleSends) {
		return PairingCode{}, ErrMalformed
	}
	secret, err := r.take(PairingSecretSize)
	if err != nil {
		return PairingCode{}, ErrMalformed
	}
	service, err := codeString(&r, MaxService)
	if err != nil {
		return PairingCode{}, err
	}
	device, err := codeString(&r, MaxDevice)
	if err != nil {
		return PairingCode{}, err
	}
	if r.remaining() != 0 || len(service) != serviceLength || strings.Trim(service, "0123456789abcdef") != "" {
		return PairingCode{}, ErrMalformed
	}
	code := PairingCode{Version: version, Role: Role(role), Secret: bytes.Clone(secret), Service: service,
		Device: cleanText(device)}
	code.origin = &codeOrigin{version: version, role: code.Role, secret: bytes.Clone(secret), service: service,
		device: code.Device, octets: bytes.Clone(b)}
	return code, nil
}

// codeString is a length octet and that many octets of UTF-8.
func codeString(r *byteReader, maxLength int) (string, error) {
	n, err := r.byte()
	if err != nil || int(n) > maxLength {
		return "", ErrMalformed
	}
	b, err := r.take(int(n))
	if err != nil || !utf8.Valid(b) {
		return "", ErrMalformed
	}
	return string(b), nil
}

func (c PairingCode) String() string {
	return fmt.Sprintf("PairingCode(version: %d, role: %v, service: %s, device: %s, secret: redacted)",
		c.Version, c.Role, c.Service, c.Device)
}

// GoString keeps %#v from showing the secret.
func (c PairingCode) GoString() string { return c.String() }

// LogValue keeps slog from showing the secret.
func (c PairingCode) LogValue() slog.Value { return slog.StringValue(c.String()) }

// cleanText is s without control and format characters (Unicode Cc and Cf, bidirectional
// overrides among them): a hostile name as it may be shown. Possibly empty.
func cleanText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
}

// cutText is s cut to at most n UTF-8 octets at a character: a letter is never parted from its
// combining marks, nor an emoji from what a joiner, a modifier or a selector adds to it.
func cutText(s string, n int) string {
	s = strings.ToValidUTF8(s, "")
	end := 0
	for end < len(s) {
		next := nextCharacter(s, end)
		if next > n {
			break
		}
		end = next
	}
	return s[:end]
}

// nextCharacter is where the character that starts at i ends: an approximation of a Unicode
// extended grapheme cluster (UAX #29) that covers marks, joined emoji, modifiers, selectors, tags,
// flags and CR LF.
func nextCharacter(s string, i int) int {
	first, w := utf8.DecodeRuneInString(s[i:])
	j := i + w
	if first == '\r' {
		if j < len(s) && s[j] == '\n' {
			return j + 1
		}
		return j
	}
	if unicode.Is(unicode.Cc, first) {
		return j
	}
	previous := first
	regional := 0
	if isRegionalIndicator(first) {
		regional = 1
	}
	for j < len(s) {
		r, w := utf8.DecodeRuneInString(s[j:])
		joins := extendsCharacter(r) || previous == 0x200D && !unicode.Is(unicode.Cc, r) ||
			regional%2 == 1 && isRegionalIndicator(r)
		if !joins {
			break
		}
		if isRegionalIndicator(r) {
			regional++
		}
		previous = r
		j += w
	}
	return j
}

func extendsCharacter(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Mc) || r == 0x200D || r >= 0xFE00 && r <= 0xFE0F ||
		r >= 0xE0100 && r <= 0xE01EF || r >= 0x1F3FB && r <= 0x1F3FF || r >= 0xE0020 && r <= 0xE007F
}

func isRegionalIndicator(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }
