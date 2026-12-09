// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import "strings"

// Decryption is whether a message was protected from readers on the way, and whether it could be
// opened.
type Decryption int

// The decryption outcomes.
const (
	NotEncrypted Decryption = iota
	Decrypted
	DecryptionFailed
	// Unreadable: opened, but what was inside is not a message that can be read.
	Unreadable
	// DecryptionKeyNotHere: encrypted only to keys of which this device holds no secret (the
	// owner's key on another device), told apart from a message that is damaged.
	DecryptionKeyNotHere
)

// SignatureKind is what is known of who a message is from, beyond its From header.
type SignatureKind int

// The signature states.
const (
	NoSignature SignatureKind = iota
	SignatureValid
	SignatureInvalid
	SignatureNotFromSender
	SignatureUnknownKey
	// SignatureUncheckable is a signature that can't be checked, such as one made with a refused
	// algorithm.
	SignatureUncheckable
	// SignatureNotVerified is a signature that checks against the certificate it carries, but one
	// nothing trusted vouches for (not from a trusted authority, expired, not for e-mail): anyone
	// could have made it, so it says nothing of who sent the message.
	SignatureNotVerified
)

// SignatureState is a signature's kind with what it carries.
type SignatureState struct {
	Kind SignatureKind
	// Verified is a valid signature's: the signer's key is verified.
	Verified bool
	// Fingerprint is an unknown key's.
	Fingerprint string
}

// ProtectionID names a protection (a way of encrypting or signing mail).
type ProtectionID string

// ProtectionFacts are what opening a message found about its protection.
type ProtectionFacts struct {
	Decryption Decryption
	Signature  SignatureState
	ResentBy   *Address
	// Signer is the fingerprint of the key or certificate that made the signature, as the
	// protection can name it; "" when it names none. Says nothing about trust on its own.
	Signer string
	// FromIsProtected: the From shown came from inside the protection, not from the headers
	// anyone on the way could write.
	FromIsProtected bool
	// OuterFrom is the From of the headers anyone on the way could write, when the From shown may
	// be another one.
	OuterFrom *Address
	// Protection is which protection opened the message; "" when not said.
	Protection ProtectionID
	// ContentIntegrity: the opening vouches that the decrypted content is as its sender wrote it.
	// Without it, someone on the way may have changed the ciphertext into content that reaches
	// out (EFAIL).
	ContentIntegrity bool
}

// AllowsRemoteContent is whether what is shown may fetch remote content (pictures) once the owner
// asks: always for content that was not decrypted, else only with ContentIntegrity.
func (f ProtectionFacts) AllowsRemoteContent() bool {
	switch f.Decryption {
	case NotEncrypted, DecryptionFailed, DecryptionKeyNotHere:
		return true
	case Decrypted, Unreadable:
		return f.ContentIntegrity
	}
	return false
}

// OpenedMessage is a stored message as it is read: its content (the decrypted message when it was
// opened, the stored one otherwise) and what opening it found.
type OpenedMessage struct {
	Content []byte
	Facts   *ProtectionFacts
}

// IsEncryptedContentType is whether a Content-Type, its value and parameters as the MIME reader
// gives them, is multipart/encrypted (RFC 1847) or an enveloped application/pkcs7-mime (RFC 8551).
func IsEncryptedContentType(value string, params map[string]string) bool {
	switch strings.ToLower(value) {
	case "multipart/encrypted":
		return true
	case "application/pkcs7-mime", "application/x-pkcs7-mime":
	default:
		return false
	}
	if kind, ok := params["smime-type"]; ok {
		kind = strings.ToLower(kind)
		return kind == "enveloped-data" || kind == "authenveloped-data"
	}
	return strings.HasSuffix(strings.ToLower(params["name"]), ".p7m")
}
