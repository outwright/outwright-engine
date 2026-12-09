// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	mrand "math/rand/v2"
	"os"
	"testing"
)

var (
	noisePSK      = repeat(7, 32)
	noisePrologue = []byte("outwright-pairing")
)

type noiseVector struct {
	PSK                  string `json:"psk"`
	Prologue             string `json:"prologue"`
	InitiatorEphemeral   string `json:"initiatorEphemeral"`
	ResponderEphemeral   string `json:"responderEphemeral"`
	Message1             string `json:"message1"`
	Message2             string `json:"message2"`
	InitiatorToResponder []struct {
		Plaintext, Ciphertext string
	} `json:"initiatorToResponder"`
	ResponderToInitiator []struct {
		Plaintext, Ciphertext string
	} `json:"responderToInitiator"`
}

func handshakes(t testing.TB, responderPSK, responderPrologue []byte) (*NoiseHandshake, *NoiseHandshake) {
	t.Helper()
	i, err := NewNoiseHandshake(true, noisePSK, noisePrologue, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewNoiseHandshake(false, responderPSK, responderPrologue, nil)
	if err != nil {
		t.Fatal(err)
	}
	return i, r
}

func connectedTransports(t testing.TB) (*NoiseTransport, *NoiseTransport) {
	t.Helper()
	i, r := handshakes(t, noisePSK, noisePrologue)
	m1, err := i.WriteMessage()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.ReadMessage(m1); err != nil {
		t.Fatal(err)
	}
	m2, err := r.WriteMessage()
	if err != nil {
		t.Fatal(err)
	}
	if err := i.ReadMessage(m2); err != nil {
		t.Fatal(err)
	}
	a, err := i.Split()
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.Split()
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

// The vectors the phone's tests check against (flynn/noise's NNpsk0), with the same ephemeral keys.
func TestNoiseMatchesFlynnNoiseVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/noise-nnpsk0.json")
	if err != nil {
		t.Fatal(err)
	}
	var v noiseVector
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	psk, prologue := unhex(t, v.PSK), unhex(t, v.Prologue)
	i, err := NewNoiseHandshake(true, psk, prologue, unhex(t, v.InitiatorEphemeral))
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewNoiseHandshake(false, psk, prologue, unhex(t, v.ResponderEphemeral))
	if err != nil {
		t.Fatal(err)
	}
	first, err := i.WriteMessage()
	if err != nil || !bytes.Equal(first, unhex(t, v.Message1)) {
		t.Fatalf("message 1 %x, %v", first, err)
	}
	if err := r.ReadMessage(first); err != nil {
		t.Fatal(err)
	}
	second, err := r.WriteMessage()
	if err != nil || !bytes.Equal(second, unhex(t, v.Message2)) {
		t.Fatalf("message 2 %x, %v", second, err)
	}
	if err := i.ReadMessage(second); err != nil {
		t.Fatal(err)
	}
	if !i.IsComplete() || !r.IsComplete() {
		t.Fatal("not complete")
	}
	sender, _ := i.Split()
	receiver, _ := r.Split()
	for _, m := range v.InitiatorToResponder {
		sealed, err := sender.Seal(unhex(t, m.Plaintext))
		if err != nil || !bytes.Equal(sealed, unhex(t, m.Ciphertext)) {
			t.Errorf("sealed %x, %v", sealed, err)
		}
		if opened, err := receiver.Open(sealed); err != nil || !bytes.Equal(opened, unhex(t, m.Plaintext)) {
			t.Errorf("opened %x, %v", opened, err)
		}
	}
	for _, m := range v.ResponderToInitiator {
		sealed, err := receiver.Seal(unhex(t, m.Plaintext))
		if err != nil || !bytes.Equal(sealed, unhex(t, m.Ciphertext)) {
			t.Errorf("sealed %x, %v", sealed, err)
		}
		if opened, err := sender.Open(sealed); err != nil || !bytes.Equal(opened, unhex(t, m.Plaintext)) {
			t.Errorf("opened %x, %v", opened, err)
		}
	}
}

func TestNoiseRoundTripsWithFreshKeys(t *testing.T) {
	a, b := connectedTransports(t)
	payload := make([]byte, 5000)
	for i := range payload {
		payload[i] = byte(i)
	}
	for _, c := range []struct {
		from, to *NoiseTransport
		p        []byte
	}{{a, b, payload}, {b, a, []byte{}}, {a, b, []byte{1, 2, 3}}} {
		sealed, err := c.from.Seal(c.p)
		if err != nil {
			t.Fatal(err)
		}
		if opened, err := c.to.Open(sealed); err != nil || !bytes.Equal(opened, c.p) {
			t.Errorf("opened %d octets, %v", len(opened), err)
		}
	}
}

func TestNoiseWrongPSKFailsHandshake(t *testing.T) {
	i, r := handshakes(t, repeat(8, 32), noisePrologue)
	first, _ := i.WriteMessage()
	if err := r.ReadMessage(first); !errors.Is(err, ErrHandshakeFailed) {
		t.Errorf("got %v", err)
	}
}

// The responder took message 1; an initiator with another code cannot open its reply.
func TestNoiseWrongPSKOnTheResponderSideIsRefusedByTheInitiator(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	i, _ := NewNoiseHandshake(true, noisePSK, noisePrologue, key)
	r, _ := NewNoiseHandshake(false, noisePSK, noisePrologue, nil)
	m1, _ := i.WriteMessage()
	if err := r.ReadMessage(m1); err != nil {
		t.Fatal(err)
	}
	wrong, _ := NewNoiseHandshake(true, repeat(9, 32), noisePrologue, key)
	if _, err := wrong.WriteMessage(); err != nil {
		t.Fatal(err)
	}
	second, _ := r.WriteMessage()
	if err := wrong.ReadMessage(second); !errors.Is(err, ErrHandshakeFailed) {
		t.Errorf("got %v", err)
	}
}

func TestNoiseDifferentPrologueFailsHandshake(t *testing.T) {
	i, r := handshakes(t, noisePSK, []byte("other"))
	first, _ := i.WriteMessage()
	if err := r.ReadMessage(first); !errors.Is(err, ErrHandshakeFailed) {
		t.Errorf("got %v", err)
	}
}

func TestNoisePSKOfTheWrongLengthIsMalformed(t *testing.T) {
	if _, err := NewNoiseHandshake(true, []byte{1, 2}, nil, nil); !errors.Is(err, ErrMalformed) {
		t.Errorf("got %v", err)
	}
}

func TestNoiseCallsOutOfTurnAreMalformed(t *testing.T) {
	i, r := handshakes(t, noisePSK, noisePrologue)
	if _, err := r.WriteMessage(); !errors.Is(err, ErrMalformed) {
		t.Errorf("responder first: %v", err)
	}
	if err := i.ReadMessage(make([]byte, 48)); !errors.Is(err, ErrMalformed) {
		t.Errorf("initiator reads first: %v", err)
	}
}

func TestNoiseAFailedHandshakeStaysFailed(t *testing.T) {
	i, r := handshakes(t, repeat(8, 32), noisePrologue)
	first, _ := i.WriteMessage()
	_ = r.ReadMessage(first)
	if _, err := r.WriteMessage(); !errors.Is(err, ErrMalformed) {
		t.Errorf("write after failure: %v", err)
	}
	if r.IsComplete() {
		t.Error("complete after failure")
	}
}

func TestNoiseSplitBeforeCompletionIsRefused(t *testing.T) {
	i, _ := handshakes(t, noisePSK, noisePrologue)
	if _, err := i.Split(); !errors.Is(err, ErrMalformed) {
		t.Errorf("got %v", err)
	}
}

func TestNoiseSplitSpendsTheHandshake(t *testing.T) {
	i, r := handshakes(t, noisePSK, noisePrologue)
	m1, _ := i.WriteMessage()
	_ = r.ReadMessage(m1)
	m2, _ := r.WriteMessage()
	_ = i.ReadMessage(m2)
	if _, err := i.Split(); err != nil {
		t.Fatal(err)
	}
	if _, err := i.Split(); !errors.Is(err, ErrMalformed) {
		t.Errorf("second split: %v", err)
	}
}

func TestNoiseAlteredTransportMessageIsRefused(t *testing.T) {
	a, b := connectedTransports(t)
	altered, _ := a.Seal([]byte("secret"))
	altered[0] ^= 1
	if _, err := b.Open(altered); !errors.Is(err, ErrHandshakeFailed) {
		t.Errorf("altered: %v", err)
	}
	valid, _ := a.Seal([]byte("next"))
	if _, err := b.Open(valid); !errors.Is(err, ErrHandshakeFailed) {
		t.Errorf("after altered: %v", err)
	}
	if _, err := b.Seal([]byte{1}); !errors.Is(err, ErrHandshakeFailed) {
		t.Errorf("seal after altered: %v", err)
	}
}

func TestNoiseAMessageAboveTheLimitIsRefused(t *testing.T) {
	a, _ := connectedTransports(t)
	if _, err := a.Seal(make([]byte, NoiseMaxMessage)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("got %v", err)
	}
	largest, err := a.Seal(make([]byte, NoiseMaxMessage-16))
	if err != nil || len(largest) != NoiseMaxMessage {
		t.Errorf("largest %d, %v", len(largest), err)
	}
}

func TestNoiseReadsArbitraryBytesWithoutCrashing(t *testing.T) {
	for round := range 2000 {
		// Half the inputs have the exact handshake length (so the key is parsed and the tag checked) or a valid
		// transport length (so the AEAD runs); the others are any length.
		exact := round%2 == 0
		hn := 48
		tn := 16 + mrand.IntN(185)
		if !exact {
			hn, tn = mrand.IntN(201), mrand.IntN(201)
		}
		hb, tb := make([]byte, hn), make([]byte, tn)
		_, _ = rand.Read(hb)
		_, _ = rand.Read(tb)
		r, _ := NewNoiseHandshake(false, noisePSK, noisePrologue, nil)
		_ = r.ReadMessage(hb)
		_, b := connectedTransports(t)
		_, _ = b.Open(tb)
	}
}
