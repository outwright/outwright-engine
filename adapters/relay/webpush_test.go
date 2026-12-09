// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package relay

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"errors"
	"testing"
)

// RFC 8291 Section 5 and Appendix A, copied verbatim (whitespace removed).
const (
	vectorBody = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml" +
		"mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT" +
		"pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	vectorPrivate = "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"
	vectorPublic  = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	vectorAuth    = "BTBZMqHH6r4Tts7J_aSIgg"
	vectorPlain   = "When I grow up, I want to be a watermelon"
)

func b64(t testing.TB, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func vectorKeys(t testing.TB, auth []byte) Keys {
	t.Helper()
	if auth == nil {
		auth = b64(t, vectorAuth)
	}
	k, err := KeysFromRaw(append(b64(t, vectorPrivate), auth...))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestRFC8291AppendixAVector(t *testing.T) {
	k := vectorKeys(t, nil)
	if k.P256DH() != vectorPublic || k.AuthString() != vectorAuth {
		t.Fatalf("keys %s %s", k.P256DH(), k.AuthString())
	}
	plain, err := k.Decrypt(b64(t, vectorBody))
	if err != nil || string(plain) != vectorPlain {
		t.Fatalf("%q %v", plain, err)
	}
}

func TestKeysRoundTrip(t *testing.T) {
	k, err := GenerateKeys()
	if err != nil {
		t.Fatal(err)
	}
	again, err := KeysFromRaw(k.Raw())
	if err != nil || again.P256DH() != k.P256DH() || again.AuthString() != k.AuthString() {
		t.Fatalf("again %v", err)
	}
	if len(b64(t, k.P256DH())) != 65 || len(b64(t, k.AuthString())) != 16 {
		t.Fatal("wrong sizes")
	}
	other, _ := GenerateKeys()
	if other.P256DH() == k.P256DH() {
		t.Fatal("the same key twice")
	}
}

func TestWrongAuthIsCrypto(t *testing.T) {
	k := vectorKeys(t, bytes.Repeat([]byte{7}, 16))
	if _, err := k.Decrypt(b64(t, vectorBody)); !errors.Is(err, ErrCrypto) {
		t.Fatalf("got %v", err)
	}
}

func TestOversizedBodyIsRefused(t *testing.T) {
	k := vectorKeys(t, nil)
	body := append(b64(t, vectorBody), make([]byte, 8*1024)...)
	if _, err := k.Decrypt(body); err == nil {
		t.Fatal("an oversized body decrypted")
	}
}

// KeysFromRaw reads the layout Raw writes; anything else is ErrCrypto.
func KeysFromRaw(raw []byte) (Keys, error) {
	if len(raw) != privateKeyCount+authCount {
		return Keys{}, ErrCrypto
	}
	private, err := ecdh.P256().NewPrivateKey(raw[:privateKeyCount])
	if err != nil {
		return Keys{}, ErrCrypto
	}
	return Keys{private: private, auth: bytes.Clone(raw[privateKeyCount:])}, nil
}

// decryptRig sets up what FuzzDecrypt reads against, hands its seeds to add and gives back its
// check; TestDecryptSeeds runs the seeds as unit cases.
func decryptRig(f testing.TB, add func(body []byte)) func(*testing.T, []byte) {
	add(b64(f, vectorBody))
	add([]byte{})
	k := vectorKeys(f, nil)
	return func(t *testing.T, body []byte) {
		if _, err := k.Decrypt(body); err != nil && !errors.Is(err, ErrCrypto) && !errors.Is(err, ErrMalformed) {
			t.Fatalf("an error of neither kind: %v", err)
		}
	}
}

func TestDecryptSeeds(t *testing.T) {
	var cases []func()
	var check func(*testing.T, []byte)
	check = decryptRig(t, func(body []byte) { cases = append(cases, func() { check(t, body) }) })
	for _, c := range cases {
		c()
	}
}
