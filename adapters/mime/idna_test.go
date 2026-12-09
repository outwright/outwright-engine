// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mime

import (
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

// The tests of Tests/OutwrightMIMETests/IDNATests.swift.

func TestANonASCIIDomainBecomesItsALabels(t *testing.T) {
	for in, want := range map[string]string{
		"bücher.example": "xn--bcher-kva.example", "münchen.de": "xn--mnchen-3ya.de",
		"räksmörgås.se": "xn--rksmrgs-5wao1o.se", "例え.テスト": "xn--r8jz45g.xn--zckzah",
	} {
		if got, ok := ASCIIDomain(in); !ok || got != want {
			t.Errorf("%s: %q %v", in, got, ok)
		}
	}
}

func TestAnASCIIDomainStaysAsItIs(t *testing.T) {
	if got, ok := ASCIIDomain("Mail.Example.org"); !ok || got != "Mail.Example.org" {
		t.Fatalf("got %q", got)
	}
}

func TestUpperCaseAndDecomposedLettersAreNormalisedFirst(t *testing.T) {
	for _, in := range []string{"BÜCHER.example", "bücher.example"} {
		if got, _ := ASCIIDomain(in); got != "xn--bcher-kva.example" {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestALabelTooLongForDNSHasNoASCIIForm(t *testing.T) {
	if _, ok := ASCIIDomain(strings.Repeat("ö", 70) + ".example"); ok {
		t.Fatal("a 70-letter label")
	}
}

func TestAnAddressKeepsItsLocalPartAndGetsAnASCIIDomain(t *testing.T) {
	for in, want := range map[string]string{"göran@räksmörgås.se": "göran@xn--rksmrgs-5wao1o.se", "bo@example.org": "bo@example.org", "no-domain": "no-domain"} {
		if got, ok := ASCIIAddress(in); !ok || got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
}

func TestArbitraryTextNeverPanics(t *testing.T) {
	rng := rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 0))
	for range 2000 {
		var b strings.Builder
		for range rng.IntN(80) {
			b.WriteRune(rune(rng.IntN(0x110000)))
		}
		text := b.String()
		if rng.IntN(2) == 0 {
			text = "a@" + text
		}
		ASCIIAddress(text)
		ASCIIDomain(text)
	}
}

func TestAWrittenHeaderCarriesTheASCIIDomain(t *testing.T) {
	m := Outgoing{From: Address{Email: "j@example.org"}, To: []Address{{Name: "Bo", Email: "bo@räksmörgås.se"}},
		Subject: "Hi", TextBody: "Hello", Date: time.Unix(1_800_000_000, 0), MessageID: "out1@example.org"}
	if !strings.Contains(string(write(t, m, false)), "To: Bo <bo@xn--rksmrgs-5wao1o.se>\r\n") {
		t.Fatal("the domain was not written in A-labels")
	}
}

func TestAQuotedLocalPartStaysAsItIsAndOnlyTheDomainIsEncoded(t *testing.T) {
	for in, want := range map[string]string{
		`"a b"@räksmörgås.se`: `"a b"@xn--rksmrgs-5wao1o.se`,
		`"a@ö"@example.org`:   `"a@ö"@example.org`,
		`"a@ö"`:               `"a@ö"`,
	} {
		if got, ok := ASCIIAddress(in); !ok || got != want {
			t.Errorf("%s: %q %v", in, got, ok)
		}
	}
}
