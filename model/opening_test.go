// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import "testing"

// TestRemoteContentNeedsIntegrityOnDecryptedContent: remote content is fetched from decrypted
// text only when nobody on the way could have changed it (EFAIL).
func TestRemoteContentNeedsIntegrityOnDecryptedContent(t *testing.T) {
	cases := []struct {
		f    ProtectionFacts
		want bool
	}{
		{ProtectionFacts{Decryption: NotEncrypted}, true},
		{ProtectionFacts{Decryption: DecryptionFailed}, true},
		{ProtectionFacts{Decryption: DecryptionKeyNotHere}, true},
		{ProtectionFacts{Decryption: Decrypted}, false},
		{ProtectionFacts{Decryption: Unreadable}, false},
		{ProtectionFacts{Decryption: Decrypted, Signature: SignatureState{Kind: SignatureValid, Verified: true}}, false},
		{ProtectionFacts{Decryption: Decrypted, ContentIntegrity: true}, true},
		{ProtectionFacts{Decryption: Decryption(99)}, false},
	}
	for i, c := range cases {
		if got := c.f.AllowsRemoteContent(); got != c.want {
			t.Errorf("case %d: got %v", i, got)
		}
	}
}

func TestAnEncryptedContentType(t *testing.T) {
	cases := []struct {
		value  string
		params map[string]string
		want   bool
	}{
		{"multipart/encrypted", nil, true},
		{"application/pkcs7-mime", map[string]string{"smime-type": "enveloped-data", "name": "smime.p7m"}, true},
		{"application/pkcs7-mime", map[string]string{"smime-type": "authEnveloped-data"}, true},
		{"application/pkcs7-mime", map[string]string{"smime-type": "signed-data"}, false},
		{"application/pkcs7-mime", map[string]string{"smime-type": "signed-data", "name": "smime.p7m"}, false},
		{"application/x-pkcs7-mime", map[string]string{"name": "smime.P7M"}, true},
		{"application/x-pkcs7-mime", nil, false},
		{"text/plain", map[string]string{"name": "smime.p7m"}, false},
	}
	for _, c := range cases {
		if got := IsEncryptedContentType(c.value, c.params); got != c.want {
			t.Errorf("%s %v: got %v", c.value, c.params, got)
		}
	}
}
