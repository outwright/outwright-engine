// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// The tests of Tests/OutwrightMIMETests/EntityTests.swift.

var fixtureSigned = crlf(`From: a@example.org
Content-Type: multipart/signed; boundary="s1"; protocol="application/pgp-signature"; micalg=pgp-sha256

--s1
Content-Type: text/plain; charset=utf-8
Content-Transfer-Encoding: quoted-printable

caf=C3=A9
--s1
Content-Type: application/pgp-signature; name="signature.asc"
Content-Transfer-Encoding: base64

c2ln
--s1--`)

func TestReadsTheRootTypeAndItsDirectParts(t *testing.T) {
	e, err := ParseEntity(fixtureSigned, DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, p := range e.Parts {
		types = append(types, p.Type)
	}
	if e.Type != "multipart/signed" || e.Params["protocol"] != "application/pgp-signature" ||
		!slices.Equal(types, []string{"text/plain", "application/pgp-signature"}) {
		t.Fatalf("got %s %v %v", e.Type, e.Params, types)
	}
	text := e.Parts[0]
	if string(text.Raw) != string(crlf("Content-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: quoted-printable\n\ncaf=C3=A9")) ||
		string(text.Body) != "café" || text.Params["charset"] != "utf-8" {
		t.Fatalf("text part %q %q", text.Raw, text.Body)
	}
	if last := e.Parts[1]; string(last.Body) != "sig" || len(last.Headers) != 2 {
		t.Fatalf("signature part %q %v", last.Body, last.Headers)
	}
}

func TestAPartIsReadWithoutPartsOfItsOwn(t *testing.T) {
	e, err := ParseEntity(fixtureMixed, DefaultLimits())
	if err != nil || e.Type != "multipart/mixed" {
		t.Fatalf("got %v", err)
	}
	first := e.Parts[0]
	if first.Type != "multipart/related" || len(first.Parts) != 0 {
		t.Fatalf("first %s %d", first.Type, len(first.Parts))
	}
	if again, err := ParseEntity(first.Raw, DefaultLimits()); err != nil || len(again.Parts) == 0 {
		t.Fatalf("re-read %v", err)
	}
}

func TestAMessageWithoutContentTypeIsPlainText(t *testing.T) {
	e, err := ParseEntity(crlf("From: a@example.org\n\nhello"), DefaultLimits())
	if err != nil || e.Type != "text/plain" || len(e.Parts) != 0 || string(e.Body) != "hello" {
		t.Fatalf("got %+v %v", e, err)
	}
}

func TestEntityIsBoundedLikeTheParser(t *testing.T) {
	if _, err := ParseEntity(make([]byte, 70<<20), DefaultLimits()); !errors.Is(err, ErrTooLarge) {
		t.Errorf("huge: %v", err)
	}
	if _, err := ParseEntity(nil, DefaultLimits()); !errors.Is(err, ErrNotAMessage) {
		t.Errorf("empty: %v", err)
	}
	raw := "From: a@example.org\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" + strings.Repeat("--b\r\n\r\nx\r\n", 20)
	l := DefaultLimits()
	l.Parts = 10
	if _, err := ParseEntity([]byte(raw), l); !errors.Is(err, ErrTooManyParts) {
		t.Errorf("parts: %v", err)
	}
}

func TestEntityNeverPanicsOnMutatedInput(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 0))
	for range 1000 {
		_, _ = ParseEntity(mutate(fixtureSigned, rng.IntN(5), rng), DefaultLimits())
	}
}

// Arbitrary bytes, alone and behind a multipart header, read or refused without panicking, and
// never into more parts than the limit.
func TestEntityOfArbitraryBytesNeverPanics(t *testing.T) {
	rng := rand.New(rand.NewPCG(11, 0))
	l := DefaultLimits()
	l.Parts = 50
	header := []byte("Content-Type: multipart/mixed; boundary=b\r\n\r\n")
	alphabet := []byte("-b\r\n:; =AZaz09")
	for round := range 2000 {
		b := make([]byte, rng.IntN(4097))
		for i := range b {
			if round%2 == 0 {
				b[i] = byte(rng.IntN(256))
			} else {
				b[i] = alphabet[rng.IntN(len(alphabet))]
			}
		}
		if round%3 == 0 {
			b = append(slices.Clone(header), b...)
		}
		if e, err := ParseEntity(b, l); err == nil && (len(e.Parts) > l.Parts || len(e.Raw) > len(b)) {
			t.Fatalf("%d parts, %d raw bytes of %d", len(e.Parts), len(e.Raw), len(b))
		}
	}
}
