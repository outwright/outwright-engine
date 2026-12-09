// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package relay

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
)

const (
	authCount       = 16
	privateKeyCount = 32
	// MaxBody is the largest push body taken, the relay's cap.
	MaxBody = 8 * 1024
)

// Keys is the phone's Web Push keys (RFC 8291 §2): a P-256 key pair and a 16-byte authentication
// secret, which the mail server encrypts its push bodies to. Kept only in the secret store.
type Keys struct {
	private *ecdh.PrivateKey
	auth    []byte
}

// GenerateKeys is a fresh key pair and authentication secret.
func GenerateKeys() (Keys, error) {
	private, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return Keys{}, fmt.Errorf("%w: %v", ErrCrypto, err)
	}
	auth := make([]byte, authCount)
	if _, err := rand.Read(auth); err != nil {
		return Keys{}, fmt.Errorf("%w: %v", ErrCrypto, err)
	}
	return Keys{private: private, auth: auth}, nil
}

// Raw is the 32-byte private scalar followed by the 16-byte authentication secret (48 bytes), the
// layout the Swift engine kept too.
func (k Keys) Raw() []byte {
	return append(bytes.Clone(k.private.Bytes()), k.auth...)
}

// P256DH is the public key as an uncompressed point, base64url without padding.
func (k Keys) P256DH() string {
	return base64.RawURLEncoding.EncodeToString(k.private.PublicKey().Bytes())
}

// AuthString is the authentication secret, base64url without padding.
func (k Keys) AuthString() string { return base64.RawURLEncoding.EncodeToString(k.auth) }

// Decrypt opens an aes128gcm Web Push body (RFC 8291, RFC 8188) holding one record: one that does
// not parse is ErrMalformed, one that does not decrypt ErrCrypto.
func (k Keys) Decrypt(body []byte) ([]byte, error) {
	if k.private == nil || len(body) > MaxBody {
		return nil, ErrMalformed
	}
	// RFC 8188 §2.1: salt (16), record size (4), idlen (1), keyid (idlen, the sender's
	// uncompressed public key: 65 under RFC 8291 §4).
	const fixed, keyID = 21, 65
	if len(body) < fixed {
		return nil, ErrMalformed
	}
	salt, recordSize, idlen := body[:16], binary.BigEndian.Uint32(body[16:20]), int(body[20])
	if recordSize < 18 || idlen != keyID || len(body) < fixed+idlen {
		return nil, ErrMalformed
	}
	senderKey, ciphertext := body[fixed:fixed+idlen], body[fixed+idlen:]
	// One record: a tag (16) and at least the delimiter octet, no longer than the record size.
	if len(ciphertext) < 17 || uint64(len(ciphertext)) > uint64(recordSize) {
		return nil, ErrMalformed
	}
	sender, err := ecdh.P256().NewPublicKey(senderKey)
	if err != nil {
		return nil, ErrCrypto
	}
	shared, err := k.private.ECDH(sender)
	if err != nil {
		return nil, ErrCrypto
	}
	receiver := k.private.PublicKey().Bytes()
	// RFC 8291 §3.4: the ECDH secret combined with the authentication secret.
	keyInfo := append(append([]byte("WebPush: info\x00"), receiver...), senderKey...)
	ikm, err := hkdf.Key(sha256.New, shared, k.auth, string(keyInfo), 32)
	if err != nil {
		return nil, ErrCrypto
	}
	// RFC 8188 §2.2 and §2.3: the content encryption key and the nonce.
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, ErrCrypto
	}
	cek, nonce := expand(prk, "Content-Encoding: aes128gcm\x00", 16), expand(prk, "Content-Encoding: nonce\x00", 12)
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, ErrCrypto
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, ErrCrypto
	}
	padded, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, ErrCrypto
	}
	// RFC 8188 §2: zero padding after a delimiter octet; 0x02 marks the last (here, only) record.
	end := len(padded) - 1
	for end >= 0 && padded[end] == 0 {
		end--
	}
	if end < 0 || padded[end] != 2 {
		return nil, ErrMalformed
	}
	return padded[:end], nil
}

// expand is HKDF-Expand for at most one block, all Web Push needs.
func expand(prk []byte, info string, n int) []byte {
	m := hmac.New(sha256.New, prk)
	m.Write([]byte(info))
	m.Write([]byte{1})
	return m.Sum(nil)[:n]
}
