// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"math"
	"sync/atomic"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"
)

const (
	noiseProtocolName = "Noise_NNpsk0_25519_ChaChaPoly_SHA256"
	noiseKeySize      = 32
	noiseTagSize      = 16
	// NoiseMaxMessage is the largest message the Noise specification allows, tag included.
	NoiseMaxMessage = 65535
	// handshakeMessage is a Noise handshake message: an ephemeral key and the tag of the empty
	// payload.
	handshakeMessage = noiseKeySize + noiseTagSize
)

// NoiseHandshake is the handshake of Noise_NNpsk0_25519_ChaChaPoly_SHA256 (the Noise
// specification, revision 34), as Noise.swift has it: two messages, "psk, e" and "e, ee", with
// empty payloads. Both sides prove they hold the 32-octet pre-shared key, and the prologue binds
// the session to what the two sides agreed outside it. Once both messages are through, Split gives
// the transport. Any failure leaves the handshake unusable: every later call fails.
type NoiseHandshake struct {
	state           symmetricState
	initiator       bool
	psk             []byte
	ephemeral       []byte
	ephemeralPublic []byte
	remoteEphemeral []byte
	// step is 0 while the initiator's message is next, 1 for the responder's, 2 complete.
	step   int
	failed bool
	spent  bool
}

// NewNoiseHandshake starts a handshake. ephemeral is the 32-octet private key to use, nil for a
// fresh one (tests pass one).
func NewNoiseHandshake(initiator bool, psk, prologue, ephemeral []byte) (*NoiseHandshake, error) {
	if len(psk) != noiseKeySize {
		return nil, ErrMalformed
	}
	if ephemeral == nil {
		ephemeral = randomBytes(curve25519.ScalarSize)
	}
	if len(ephemeral) != curve25519.ScalarSize {
		return nil, ErrMalformed
	}
	public, err := curve25519.X25519(ephemeral, curve25519.Basepoint)
	if err != nil {
		return nil, ErrMalformed
	}
	h := &NoiseHandshake{initiator: initiator, psk: append([]byte(nil), psk...),
		ephemeral: append([]byte(nil), ephemeral...), ephemeralPublic: public}
	h.state.init(noiseProtocolName)
	h.state.mixHash(prologue)
	return h, nil
}

// IsComplete is true once both messages are through.
func (h *NoiseHandshake) IsComplete() bool { return h.step == 2 && !h.failed }

func (h *NoiseHandshake) myTurnToWrite() bool {
	if h.initiator {
		return h.step == 0
	}
	return h.step == 1
}

// WriteMessage is the next message to send: the initiator's first or the responder's reply. A call
// out of turn is ErrMalformed.
func (h *NoiseHandshake) WriteMessage() ([]byte, error) {
	if h.failed || !h.myTurnToWrite() {
		return nil, ErrMalformed
	}
	if h.initiator {
		h.state.mixKeyAndHash(h.psk)
	}
	message := append([]byte(nil), h.ephemeralPublic...)
	h.state.mixHash(h.ephemeralPublic)
	h.state.mixKey(h.ephemeralPublic)
	if !h.initiator {
		shared, err := agree(h.ephemeral, h.remoteEphemeral)
		if err != nil {
			h.failed = true
			return nil, err
		}
		h.state.mixKey(shared)
	}
	sealed, err := h.state.encryptAndHash(nil)
	if err != nil {
		h.failed = true
		return nil, err
	}
	h.step++
	return append(message, sealed...), nil
}

// ReadMessage takes the other side's message: ErrHandshakeFailed when it does not come from a
// holder of the key and the prologue, ErrMalformed for a call out of turn.
func (h *NoiseHandshake) ReadMessage(message []byte) error {
	if h.failed || h.myTurnToWrite() || h.step > 1 {
		return ErrMalformed
	}
	if err := h.read(message); err != nil {
		h.failed = true
		return err
	}
	h.step++
	return nil
}

func (h *NoiseHandshake) read(message []byte) error {
	if len(message) != handshakeMessage {
		return ErrHandshakeFailed
	}
	remote := append([]byte(nil), message[:noiseKeySize]...)
	if !h.initiator {
		h.state.mixKeyAndHash(h.psk)
	}
	h.state.mixHash(remote)
	h.state.mixKey(remote)
	if h.initiator {
		shared, err := agree(h.ephemeral, remote)
		if err != nil {
			return err
		}
		h.state.mixKey(shared)
	}
	h.remoteEphemeral = remote
	_, err := h.state.decryptAndHash(message[noiseKeySize:])
	return err
}

func agree(private, remote []byte) ([]byte, error) {
	if remote == nil {
		return nil, ErrHandshakeFailed
	}
	shared, err := curve25519.X25519(private, remote)
	if err != nil {
		return nil, ErrHandshakeFailed
	}
	return shared, nil
}

// Split is the transport, once both messages are through. It spends the handshake: a second call
// is ErrMalformed, so one set of keys never starts two counters.
func (h *NoiseHandshake) Split() (*NoiseTransport, error) {
	if !h.IsComplete() || h.spent {
		return nil, ErrMalformed
	}
	h.spent = true
	binding := append([]byte(nil), h.state.hash...)
	first, second := h.state.split()
	var t *NoiseTransport
	var err error
	if h.initiator {
		t, err = newTransport(first, second)
	} else {
		t, err = newTransport(second, first)
	}
	if t != nil {
		t.binding = binding
	}
	return t, err
}

// NoiseTransport is the two directions of an established Noise session. Each message is a
// ChaCha20-Poly1305 ciphertext with its tag, no associated data, under a counter nonce, so messages
// are opened in the order they were sealed. A message that does not open ends the session: every
// later Seal and Open fails. Seal and Open may run at once, each on its own goroutine; two Seals
// (or two Opens) may not.
type NoiseTransport struct {
	// binding is the handshake's hash once it was done: the same on both sides of one session and on
	// no other, what the confirmation code's exchange is bound to.
	binding        []byte
	send, receive  noiseCipher
	sendCounter    uint64
	receiveCounter uint64
	poisoned       atomic.Bool
}

func newTransport(sendKey, receiveKey []byte) (*NoiseTransport, error) {
	s, err := newNoiseCipher(sendKey)
	if err != nil {
		return nil, err
	}
	r, err := newNoiseCipher(receiveKey)
	if err != nil {
		return nil, err
	}
	return &NoiseTransport{send: s, receive: r}, nil
}

// Seal is plaintext sealed for the other side, at most NoiseMaxMessage octets with its tag.
func (t *NoiseTransport) Seal(plaintext []byte) ([]byte, error) {
	if t.poisoned.Load() {
		return nil, ErrHandshakeFailed
	}
	if len(plaintext) > NoiseMaxMessage-noiseTagSize || t.sendCounter == math.MaxUint64 {
		return nil, ErrTooLarge
	}
	sealed := t.send.seal(plaintext, t.sendCounter, nil)
	t.sendCounter++
	return sealed, nil
}

// Open is the next message from the other side.
func (t *NoiseTransport) Open(ciphertext []byte) ([]byte, error) {
	if t.poisoned.Load() {
		return nil, ErrHandshakeFailed
	}
	if t.receiveCounter == math.MaxUint64 || len(ciphertext) > NoiseMaxMessage {
		t.poisoned.Store(true)
		return nil, ErrHandshakeFailed
	}
	plaintext, err := t.receive.open(ciphertext, t.receiveCounter, nil)
	if err != nil {
		t.poisoned.Store(true)
		return nil, err
	}
	t.receiveCounter++
	return plaintext, nil
}

// noiseCipher is ChaCha20-Poly1305 as Noise uses it: the nonce is four zero octets and the
// counter, 64 bits little-endian.
type noiseCipher struct{ aead cipher.AEAD }

func newNoiseCipher(key []byte) (noiseCipher, error) {
	aead, err := chacha20poly1305.New(key)
	if err != nil {
		return noiseCipher{}, ErrMalformed
	}
	return noiseCipher{aead: aead}, nil
}

func noiseNonce(counter uint64) []byte {
	nonce := make([]byte, 12)
	binary.LittleEndian.PutUint64(nonce[4:], counter)
	return nonce
}

func (c noiseCipher) seal(plaintext []byte, counter uint64, ad []byte) []byte {
	return c.aead.Seal(nil, noiseNonce(counter), plaintext, ad)
}

func (c noiseCipher) open(sealed []byte, counter uint64, ad []byte) ([]byte, error) {
	if len(sealed) < noiseTagSize {
		return nil, ErrHandshakeFailed
	}
	out, err := c.aead.Open(nil, noiseNonce(counter), sealed, ad)
	if err != nil {
		return nil, ErrHandshakeFailed
	}
	if out == nil {
		out = []byte{}
	}
	return out, nil
}

// symmetricState is the SymmetricState of Noise section 5.2 for SHA-256 and ChaCha20-Poly1305.
type symmetricState struct {
	chainingKey, hash []byte
	cipher            *noiseCipher
	counter           uint64
}

// init: the protocol name is longer than 32 octets, so it is hashed (section 5.2).
func (s *symmetricState) init(name string) {
	h := sha256.Sum256([]byte(name))
	s.hash = h[:]
	s.chainingKey = append([]byte(nil), h[:]...)
}

func (s *symmetricState) mixHash(data []byte) {
	h := sha256.New()
	h.Write(s.hash)
	h.Write(data)
	s.hash = h.Sum(nil)
}

func (s *symmetricState) setKey(key []byte) {
	c, err := newNoiseCipher(key)
	if err != nil {
		return // a 32-octet HMAC-SHA256 output is always a key
	}
	s.cipher = &c
	s.counter = 0
}

func (s *symmetricState) mixKey(input []byte) {
	out := noiseHKDF(s.chainingKey, input, 2)
	s.chainingKey = out[0]
	s.setKey(out[1])
}

func (s *symmetricState) mixKeyAndHash(input []byte) {
	out := noiseHKDF(s.chainingKey, input, 3)
	s.chainingKey = out[0]
	s.mixHash(out[1])
	s.setKey(out[2])
}

func (s *symmetricState) encryptAndHash(plaintext []byte) ([]byte, error) {
	if s.cipher == nil {
		s.mixHash(plaintext)
		return plaintext, nil
	}
	if s.counter == math.MaxUint64 {
		return nil, ErrHandshakeFailed
	}
	sealed := s.cipher.seal(plaintext, s.counter, s.hash)
	s.counter++
	s.mixHash(sealed)
	return sealed, nil
}

func (s *symmetricState) decryptAndHash(ciphertext []byte) ([]byte, error) {
	if s.cipher == nil {
		s.mixHash(ciphertext)
		return ciphertext, nil
	}
	if s.counter == math.MaxUint64 {
		return nil, ErrHandshakeFailed
	}
	plaintext, err := s.cipher.open(ciphertext, s.counter, s.hash)
	if err != nil {
		return nil, err
	}
	s.counter++
	s.mixHash(ciphertext)
	return plaintext, nil
}

// split is the two transport keys, the initiator's sending key first.
func (s *symmetricState) split() ([]byte, []byte) {
	out := noiseHKDF(s.chainingKey, nil, 2)
	return out[0], out[1]
}

// noiseHKDF is the HKDF of Noise section 4.3 with HMAC-SHA256: outputs chained 32-octet blocks.
func noiseHKDF(chainingKey, input []byte, outputs int) [][]byte {
	extract := hmac.New(sha256.New, chainingKey)
	extract.Write(input)
	temp := extract.Sum(nil)
	var blocks [][]byte
	var previous []byte
	for i := 1; i <= outputs; i++ {
		m := hmac.New(sha256.New, temp)
		m.Write(previous)
		m.Write([]byte{byte(i)})
		previous = m.Sum(nil)
		blocks = append(blocks, previous)
	}
	return blocks
}
