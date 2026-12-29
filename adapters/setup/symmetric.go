// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"hash"
	"slices"
)

// An OpenPGP message encrypted with a passphrase (RFC 9580), as SymmetricMessage.swift has it: a
// version 6 Symmetric Key Encrypted Session Key packet (section 5.3.2) followed by a version 2
// Symmetrically Encrypted and Integrity Protected Data packet (section 5.13.2) holding a Literal
// Data packet (section 5.9). Binary packets, no armor.
//
// The writer writes Argon2, AES-256 and GCM. The reader also takes AES-128 and AES-192, and the
// iterated and salted S2K. Anything well formed it does not take (other AEAD modes, a v4 SKESK, a
// v1 SEIPD, more than one SKESK, compressed data, public-key packets, other literal formats) is
// ErrUnsupported.

// MaxMessageSize is the largest message OpenMessage reads and SealMessage writes.
const MaxMessageSize = 16 * 1024 * 1024

// maxPackets is more packets at one level than a shape the reader takes.
const maxPackets = 8

// Packet Type IDs (RFC 9580 section 5).
const (
	tagSKESK   = 3
	tagLiteral = 11
	tagSEIPD   = 18
	tagPadding = 21
)

// The ciphers the reader takes (section 9.3), and AEAD mode GCM (section 5.13.5).
const (
	cipherAES128 = 7
	cipherAES192 = 8
	cipherAES256 = 9

	aeadGCM       = 3
	aeadNonceSize = 12
	aeadTagSize   = 16

	s2kIterated = 3
	s2kArgon2   = 4

	writerChunkOctet = 16
	// maxChunks is what a message of MaxMessageSize holds at the smallest chunk size, 64 octets
	// plus a tag.
	maxChunks = MaxMessageSize/(64+aeadTagSize) + 1
)

func cipherKeySize(id byte) (int, error) {
	switch id {
	case cipherAES128:
		return 16, nil
	case cipherAES192:
		return 24, nil
	case cipherAES256:
		return 32, nil
	}
	return 0, ErrUnsupported
}

// SealMessage encrypts plaintext with passphrase. The session key and every salt and nonce are
// fresh random values.
func SealMessage(plaintext, passphrase []byte, p Argon2Parameters) ([]byte, error) {
	if len(plaintext) > MaxMessageSize {
		return nil, ErrTooLarge
	}
	literal, err := writePacket(tagLiteral, slices.Concat([]byte{0x62, 0, 0, 0, 0, 0}, plaintext))
	if err != nil {
		return nil, err
	}
	return sealPackets(literal, passphrase, p)
}

// sealPackets encrypts inner, the packets the SEIPD holds, in an SKESK and a SEIPD.
func sealPackets(inner, passphrase []byte, p Argon2Parameters) ([]byte, error) {
	return sealPacketsChunked(inner, passphrase, p, writerChunkOctet)
}

// sealPacketsChunked is sealPackets with the data packet cut in chunks of the size chunkOctet names
// (64 octets shifted left by it), which a test makes small to cross chunk boundaries cheaply.
func sealPacketsChunked(inner, passphrase []byte, p Argon2Parameters, chunkOctet byte) ([]byte, error) {
	if len(inner) > MaxMessageSize {
		return nil, ErrTooLarge
	}
	p, err := p.Validated()
	if err != nil {
		return nil, err
	}
	const keySize = 32
	sessionKey := randomBytes(keySize)
	salt := randomBytes(16)
	s2kKey, err := Argon2id(passphrase, salt, p, keySize)
	if err != nil {
		return nil, err
	}
	s2k := slices.Concat([]byte{s2kArgon2}, salt, []byte{p.Passes, p.Lanes, p.MemoryExponent})
	header := []byte{tagSKESK | 0xC0, 6, cipherAES256, aeadGCM}
	kek, err := hkdfSHA256(s2kKey, nil, header, keySize)
	if err != nil {
		return nil, err
	}
	nonce := randomBytes(aeadNonceSize)
	wrapped, err := gcmSeal(sessionKey, kek, nonce, header)
	if err != nil {
		return nil, err
	}
	skesk := slices.Concat([]byte{6, byte(3 + len(s2k) + len(nonce)), cipherAES256, aeadGCM, byte(len(s2k))},
		s2k, nonce, wrapped)
	seipd, err := encryptData(inner, sessionKey, chunkOctet)
	if err != nil {
		return nil, err
	}
	first, err := writePacket(tagSKESK, skesk)
	if err != nil {
		return nil, err
	}
	second, err := writePacket(tagSEIPD, seipd)
	if err != nil {
		return nil, err
	}
	message := slices.Concat(first, second)
	if len(message) > MaxMessageSize {
		return nil, ErrTooLarge
	}
	return message, nil
}

// OpenMessage decrypts a message SealMessage wrote, or any of the same shape within what the
// reader takes. A passphrase that does not open the session key is ErrWrongPassphrase; damage
// after that is ErrMalformed.
func OpenMessage(message, passphrase []byte) ([]byte, error) {
	return openMessage(message, passphrase, nil)
}

// openMessage is OpenMessage with the string-to-key checked by within, when given, before it is
// used.
func openMessage(message, passphrase []byte, within func(s2k) error) ([]byte, error) {
	if len(message) > MaxMessageSize {
		return nil, ErrTooLarge
	}
	// Every field of both packets is checked before the passphrase costs any work.
	key, data, err := outerPackets(message)
	if err != nil {
		return nil, err
	}
	if within != nil {
		if err := within(key.s2k); err != nil {
			return nil, err
		}
	}
	sessionKey, err := key.sessionKey(passphrase)
	if err != nil {
		return nil, err
	}
	if size, _ := cipherKeySize(data.cipher); len(sessionKey) != size {
		return nil, ErrMalformed
	}
	inner, err := data.decrypt(sessionKey)
	if err != nil {
		return nil, err
	}
	return literalData(inner)
}

// OpenMessageWith is OpenMessage for a reader that knows the cost its messages are sealed with: it
// takes only an Argon2 string-to-key of at most limit's passes, lanes and memory, each. More is
// ErrTooLarge and any other string-to-key ErrUnsupported, before the passphrase costs any work, so
// whoever holds the message can't make reading it cost more than the reader's own would.
func OpenMessageWith(message, passphrase []byte, limit Argon2Parameters) ([]byte, error) {
	return openMessage(message, passphrase, func(k s2k) error {
		switch {
		case !k.argon:
			return ErrUnsupported
		case k.params.Passes > limit.Passes || k.params.Lanes > limit.Lanes || k.params.MemoryExponent > limit.MemoryExponent:
			return ErrTooLarge
		}
		return nil
	})
}

func encryptData(plaintext, sessionKey []byte, chunkOctet byte) ([]byte, error) {
	salt := randomBytes(32)
	header := []byte{2, cipherAES256, aeadGCM, chunkOctet}
	keys, err := newMessageKeys(sessionKey, salt, header, 32)
	if err != nil {
		return nil, err
	}
	chunk := chunkSize(chunkOctet)
	out := make([]byte, 0, len(header)+len(salt)+len(plaintext)+(len(plaintext)/chunk+2)*aeadTagSize)
	out = append(append(out, header...), salt...)
	aead, err := newGCM(keys.key)
	if err != nil {
		return nil, err
	}
	var index uint64
	for start := 0; start < len(plaintext); start += chunk {
		end := min(start+chunk, len(plaintext))
		out = aead.Seal(out, keys.nonce(index), plaintext[start:end], keys.aad)
		index++
	}
	total := binary.BigEndian.AppendUint64(slices.Clone(keys.aad), uint64(len(plaintext)))
	return aead.Seal(out, keys.nonce(index), nil, total), nil
}

// outerPackets is the SKESK and the SEIPD, parsed.
func outerPackets(message []byte) (sessionKeyPacket, dataPacket, error) {
	all, err := readPackets(message, maxPackets)
	if err != nil {
		return sessionKeyPacket{}, dataPacket{}, err
	}
	packets := withoutPadding(all)
	if len(packets) == 0 {
		return sessionKeyPacket{}, dataPacket{}, ErrMalformed
	}
	if len(packets) != 2 || packets[0].typ != tagSKESK || packets[1].typ != tagSEIPD {
		return sessionKeyPacket{}, dataPacket{}, ErrUnsupported
	}
	key, err := parseSessionKeyPacket(packets[0].body)
	if err != nil {
		return sessionKeyPacket{}, dataPacket{}, err
	}
	data, err := parseDataPacket(packets[1].body)
	if err != nil {
		return sessionKeyPacket{}, dataPacket{}, err
	}
	return key, data, nil
}

// withoutPadding is the packets of an Optionally Padded Message (section 10.3) without its
// trailing Padding packets.
func withoutPadding(packets []packet) []packet {
	end := len(packets)
	for end > 0 && packets[end-1].typ == tagPadding {
		end--
	}
	return packets[:end]
}

// literalData is the data of the one literal packet inner holds.
func literalData(inner []byte) ([]byte, error) {
	all, err := readPackets(inner, maxPackets)
	if err != nil {
		return nil, err
	}
	packets := withoutPadding(all)
	if len(packets) == 0 {
		return nil, ErrMalformed
	}
	if len(packets) != 1 || packets[0].typ != tagLiteral {
		return nil, ErrUnsupported
	}
	r := byteReader{b: packets[0].body}
	format, err := r.byte()
	if err != nil {
		return nil, err
	}
	if format != 'b' && format != 'u' && format != 't' {
		return nil, ErrUnsupported
	}
	nameLength, err := r.byte()
	if err != nil {
		return nil, err
	}
	if _, err := r.take(int(nameLength)); err != nil {
		return nil, err
	}
	if _, err := r.take(4); err != nil { // the date
		return nil, err
	}
	return slices.Clone(r.rest()), nil
}

// s2k is a string-to-key specifier (section 3.7.1) the reader takes.
type s2k struct {
	argon  bool
	params Argon2Parameters
	hash   byte
	salt   []byte
	count  int
}

func parseS2K(b []byte) (s2k, error) {
	r := byteReader{b: b}
	kind, err := r.byte()
	if err != nil {
		return s2k{}, err
	}
	switch kind {
	case s2kIterated:
		if len(b) != 11 {
			return s2k{}, ErrMalformed
		}
		h, _ := r.byte()
		if h != 8 && h != 9 && h != 10 { // SHA2-256, SHA2-384, SHA2-512
			return s2k{}, ErrUnsupported
		}
		salt, _ := r.take(8)
		coded, _ := r.byte()
		return s2k{hash: h, salt: slices.Clone(salt), count: (16 + int(coded&15)) << (int(coded>>4) + 6)}, nil
	case s2kArgon2:
		if len(b) != 20 {
			return s2k{}, ErrMalformed
		}
		salt, _ := r.take(16)
		t, _ := r.byte()
		p, _ := r.byte()
		m, _ := r.byte()
		params, err := Argon2Parameters{Passes: t, Lanes: p, MemoryExponent: m}.Validated()
		if err != nil {
			return s2k{}, err
		}
		return s2k{argon: true, params: params, salt: slices.Clone(salt)}, nil
	}
	return s2k{}, ErrUnsupported
}

func (s s2k) key(passphrase []byte, length int) ([]byte, error) {
	if s.argon {
		return Argon2id(passphrase, s.salt, s.params, length)
	}
	var h hash.Hash
	switch s.hash {
	case 9:
		h = sha512.New384()
	case 10:
		h = sha512.New()
	default:
		h = sha256.New()
	}
	// Every hash here is at least as long as the largest key, so one hash context is enough
	// (section 3.7.1.1). The input is hashed repeated until count octets, at least one whole copy.
	input := slices.Concat(s.salt, passphrase)
	remaining := max(s.count, len(input))
	if len(input) > 0 {
		block := bytesRepeated(input, max(1, 65536/len(input)))
		for remaining >= len(block) {
			h.Write(block)
			remaining -= len(block)
		}
		h.Write(block[:remaining])
	}
	digest := h.Sum(nil)
	if len(digest) < length {
		return nil, ErrUnsupported
	}
	return digest[:length], nil
}

func bytesRepeated(b []byte, n int) []byte {
	out := make([]byte, 0, len(b)*n)
	for range n {
		out = append(out, b...)
	}
	return out
}

// sessionKeyPacket is a version 6 SKESK (section 5.3.2), checked field by field.
type sessionKeyPacket struct {
	cipher  byte
	s2k     s2k
	nonce   []byte
	wrapped []byte
}

func parseSessionKeyPacket(body []byte) (sessionKeyPacket, error) {
	r := byteReader{b: body}
	version, err := r.byte()
	if err != nil {
		return sessionKeyPacket{}, err
	}
	if version != 6 {
		return sessionKeyPacket{}, ErrUnsupported
	}
	fields, err := r.byte()
	if err != nil {
		return sessionKeyPacket{}, err
	}
	id, err := r.byte()
	if err != nil {
		return sessionKeyPacket{}, err
	}
	if _, err := cipherKeySize(id); err != nil {
		return sessionKeyPacket{}, err
	}
	mode, err := r.byte()
	if err != nil {
		return sessionKeyPacket{}, err
	}
	if mode != aeadGCM {
		return sessionKeyPacket{}, ErrUnsupported
	}
	s2kCount, err := r.byte()
	if err != nil {
		return sessionKeyPacket{}, err
	}
	if int(fields) != 3+int(s2kCount)+aeadNonceSize {
		return sessionKeyPacket{}, ErrMalformed
	}
	s2kBytes, err := r.take(int(s2kCount))
	if err != nil {
		return sessionKeyPacket{}, err
	}
	spec, err := parseS2K(s2kBytes)
	if err != nil {
		return sessionKeyPacket{}, err
	}
	nonce, err := r.take(aeadNonceSize)
	if err != nil {
		return sessionKeyPacket{}, err
	}
	wrapped := r.rest()
	// The wrapped session key is a key for the data packet's cipher (checked against it once open)
	// and a tag.
	switch len(wrapped) - aeadTagSize {
	case 16, 24, 32:
	default:
		return sessionKeyPacket{}, ErrMalformed
	}
	return sessionKeyPacket{cipher: id, s2k: spec, nonce: nonce, wrapped: wrapped}, nil
}

func (k sessionKeyPacket) sessionKey(passphrase []byte) ([]byte, error) {
	size, err := cipherKeySize(k.cipher)
	if err != nil {
		return nil, err
	}
	s2kKey, err := k.s2k.key(passphrase, size)
	if err != nil {
		return nil, err
	}
	aad := []byte{tagSKESK | 0xC0, 6, k.cipher, aeadGCM}
	kek, err := hkdfSHA256(s2kKey, nil, aad, size)
	if err != nil {
		return nil, err
	}
	key, ok := gcmOpen(k.wrapped, kek, k.nonce, aad)
	if !ok {
		return nil, ErrWrongPassphrase
	}
	return key, nil
}

// dataPacket is a version 2 SEIPD (section 5.13.2). The ciphertext is a slice of the message.
type dataPacket struct {
	cipher    byte
	header    []byte
	salt      []byte
	encrypted []byte
	finalTag  []byte
}

func parseDataPacket(body []byte) (dataPacket, error) {
	r := byteReader{b: body}
	version, err := r.byte()
	if err != nil {
		return dataPacket{}, err
	}
	if version != 2 {
		return dataPacket{}, ErrUnsupported
	}
	id, err := r.byte()
	if err != nil {
		return dataPacket{}, err
	}
	if _, err := cipherKeySize(id); err != nil {
		return dataPacket{}, err
	}
	mode, err := r.byte()
	if err != nil {
		return dataPacket{}, err
	}
	if mode != aeadGCM {
		return dataPacket{}, ErrUnsupported
	}
	chunkOctet, err := r.byte()
	if err != nil {
		return dataPacket{}, err
	}
	if chunkOctet > 16 {
		return dataPacket{}, ErrUnsupported
	}
	salt, err := r.take(32)
	if err != nil {
		return dataPacket{}, err
	}
	rest := r.rest()
	if len(rest) < aeadTagSize {
		return dataPacket{}, ErrMalformed
	}
	split := len(rest) - aeadTagSize
	return dataPacket{cipher: id, header: []byte{version, id, aeadGCM, chunkOctet}, salt: salt,
		encrypted: rest[:split], finalTag: rest[split:]}, nil
}

func chunkSize(octet byte) int { return 1 << (int(min(octet, 16)) + 6) }

// decrypt is the plaintext, once every chunk and the final tag over the total length
// authenticate.
func (d dataPacket) decrypt(sessionKey []byte) ([]byte, error) {
	keys, err := newMessageKeys(sessionKey, d.salt, d.header, len(sessionKey))
	if err != nil {
		return nil, err
	}
	stride := chunkSize(d.header[3]) + aeadTagSize
	if (len(d.encrypted)+stride-1)/stride > maxChunks {
		return nil, ErrTooLarge
	}
	aead, err := newGCM(keys.key)
	if err != nil {
		return nil, ErrMalformed
	}
	plaintext := make([]byte, 0, len(d.encrypted))
	var index uint64
	for start := 0; start < len(d.encrypted); start += stride {
		end := min(start+stride, len(d.encrypted))
		// A chunk holds at least one octet: an empty chunk is never written.
		if end-start <= aeadTagSize {
			return nil, ErrMalformed
		}
		plaintext, err = aead.Open(plaintext, keys.nonce(index), d.encrypted[start:end], keys.aad)
		if err != nil {
			return nil, ErrMalformed
		}
		index++
	}
	total := binary.BigEndian.AppendUint64(slices.Clone(keys.aad), uint64(len(plaintext)))
	if _, err := aead.Open(nil, keys.nonce(index), d.finalTag, total); err != nil {
		return nil, ErrMalformed
	}
	return plaintext, nil
}

// messageKeys is the message key, the IV and the associated data of a v2 SEIPD (section 5.13.2).
type messageKeys struct {
	key, ivPrefix, aad []byte
}

func newMessageKeys(sessionKey, salt, header []byte, keySize int) (messageKeys, error) {
	aad := slices.Concat([]byte{tagSEIPD | 0xC0}, header)
	const ivSize = aeadNonceSize - 8
	derived, err := hkdfSHA256(sessionKey, salt, aad, keySize+ivSize)
	if err != nil {
		return messageKeys{}, err
	}
	return messageKeys{key: derived[:keySize], ivPrefix: derived[keySize:], aad: aad}, nil
}

// nonce of chunk index: the IV, then the index as 8 big-endian octets.
func (k messageKeys) nonce(index uint64) []byte {
	return binary.BigEndian.AppendUint64(slices.Clone(k.ivPrefix), index)
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b) // crypto/rand.Read never fails
	return b
}

// hkdfSHA256 is HKDF with SHA-256 (RFC 5869).
func hkdfSHA256(ikm, salt, info []byte, length int) ([]byte, error) {
	out, err := hkdf.Key(sha256.New, ikm, salt, string(info), length)
	if err != nil {
		return nil, ErrMalformed
	}
	return out, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrMalformed
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrMalformed
	}
	return aead, nil
}

// gcmSeal is the ciphertext of plaintext followed by its 16-octet tag.
func gcmSeal(plaintext, key, nonce, aad []byte) ([]byte, error) {
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	return aead.Seal(nil, nonce, plaintext, aad), nil
}

// gcmOpen opens a ciphertext followed by its tag; false when it does not authenticate.
func gcmOpen(sealed, key, nonce, aad []byte) ([]byte, bool) {
	if len(sealed) < aeadTagSize {
		return nil, false
	}
	aead, err := newGCM(key)
	if err != nil {
		return nil, false
	}
	out, err := aead.Open(nil, nonce, sealed, aad)
	return out, err == nil
}
