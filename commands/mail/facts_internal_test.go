// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"testing"

	"github.com/outwright/outwright-engine/model"
)

// Each signature state reads as its own word; an unknown key names its fingerprint as the signer.
func TestEverySignatureStateHasItsWord(t *testing.T) {
	cases := []struct {
		state      model.SignatureState
		signer     string
		word, name string
	}{
		{model.SignatureState{Kind: model.NoSignature}, "", "none", ""},
		{model.SignatureState{Kind: model.SignatureValid}, "AA", "valid", "AA"},
		{model.SignatureState{Kind: model.SignatureValid, Verified: true}, "AA", "verified", "AA"},
		{model.SignatureState{Kind: model.SignatureInvalid}, "", "invalid", ""},
		{model.SignatureState{Kind: model.SignatureNotFromSender}, "AA", "not_from_sender", "AA"},
		{model.SignatureState{Kind: model.SignatureUnknownKey, Fingerprint: "BB"}, "", "unknown_key", "BB"},
		{model.SignatureState{Kind: model.SignatureUncheckable}, "", "uncheckable", ""},
		{model.SignatureState{Kind: model.SignatureNotVerified}, "AA", "not_verified", "AA"},
	}
	for _, c := range cases {
		word, name := signatureFacts(model.ProtectionFacts{Signature: c.state, Signer: c.signer})
		if word != c.word || name != c.name {
			t.Errorf("%+v: %q %q, want %q %q", c.state, word, name, c.word, c.name)
		}
	}
}

// Each decryption outcome reads as its own word; a key not on this device is told from a failure.
func TestEveryDecryptionOutcomeHasItsWord(t *testing.T) {
	cases := map[model.Decryption]string{
		model.NotEncrypted:         "not_encrypted",
		model.Decrypted:            "decrypted",
		model.DecryptionFailed:     "failed",
		model.Unreadable:           "unreadable",
		model.DecryptionKeyNotHere: "key_not_here",
	}
	for d, want := range cases {
		if got := decryptionWord(d); got != want {
			t.Errorf("%d: %q, want %q", d, got, want)
		}
	}
}
