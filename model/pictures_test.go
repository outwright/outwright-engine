// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// A sender the owner always downloads pictures from is an address or a domain, kept lowercased
// and trimmed; anything else is refused.
func TestAPictureSenderIsAnAddressOrADomain(t *testing.T) {
	for text, want := range map[string]string{
		"Bo@Example.ORG":        "bo@example.org",
		"  news@shop.example ":  "news@shop.example",
		"Example.org":           "example.org",
		"mail.shop.example.org": "mail.shop.example.org",
		"åsa@Exämple.se":        "åsa@xn--exmple-cua.se",
		"xn--exmple-cua.se":     "xn--exmple-cua.se",
		"exämple.se":            "xn--exmple-cua.se",
		"bo@gmail.com":          "bo@gmail.com",
		"example.co.uk":         "example.co.uk",
	} {
		if got, ok := PictureSender(text); !ok || got != want {
			t.Errorf("%q: %q %v, want %q", text, got, ok, want)
		}
	}
	for _, bad := range []string{"", " ", "bo", "@example.org", "bo@", "bo@@example.org", "a@b@example.org",
		"bo@localhost", ".example.org", "example.org.", "example..org", "bo ek@example.org", "bo@example.org\r\nX: y",
		"bo@exa\x00mple.org", "bo@ex ample.org", strings.Repeat("a", 250) + "@example.org", "\xff@example.org",
		// Invisible characters that make one address look like another.
		"bo@exa\u202emple.org", "b\u200bo@example.org", "\u200bexample.org", "bo@example.org\u2066", "bo\u00ad@example.org",
		"bo@exa\ufe0fmple.org", "bo\u3164@example.org", "bo\u2800@example.org",
		// Not a domain IDNA takes.
		"bo@xn--a.org", "xn--zz-.example", "bo@exa_mple.org",
		// A public suffix, or a mail provider everyone shares, is no one's domain.
		"co.uk", "com.au", "gmail.com", "Hotmail.co.uk", "yahoo.co.jp", "outlook.se", "mail.gmail.com", "icloud.com",
		"proton.me", "web.de", "qq.com", "orange.fr"} {
		if got, ok := PictureSender(bad); ok {
			t.Errorf("%q taken as %q", bad, got)
		}
	}
}

// What names a message's sender in the list: its address and its domain, both lowercased; a From
// with no usable address names nothing.
func TestAMessagesPictureSendersAreItsAddressAndDomain(t *testing.T) {
	if got := PictureSendersOf("Bo@Shop.Example.org"); len(got) != 2 || got[0] != "bo@shop.example.org" || got[1] != "shop.example.org" {
		t.Errorf("names %q", got)
	}
	if got := PictureSendersOf("Bo@Exämple.se"); len(got) != 2 || got[0] != "bo@xn--exmple-cua.se" || got[1] != "xn--exmple-cua.se" {
		t.Errorf("an IDNA domain names %q", got)
	}
	for _, none := range []string{"", "bo", "bo@", "undisclosed-recipients:;", "bo@xn--a.org", "b\u200bo@example.org"} {
		if got := PictureSendersOf(none); len(got) != 0 {
			t.Errorf("%q names %q", none, got)
		}
	}
}

// What the pictures bar may offer for a sender: their address, and their domain only when the
// list would keep it (none for a mail provider everyone shares).
func TestThePictureChoicesAreWhatTheListWouldKeep(t *testing.T) {
	for from, want := range map[string][2]string{
		"News@Shop.Example":    {"news@shop.example", "shop.example"},
		"bo@gmail.com":         {"bo@gmail.com", ""},
		"anna@hotmail.co.uk":   {"anna@hotmail.co.uk", ""},
		"åsa@exämple.se":       {"åsa@xn--exmple-cua.se", "xn--exmple-cua.se"},
		"b\u200bo@example.org": {"", ""},
		"":                     {"", ""},
	} {
		if address, domain := PictureChoices(from); [2]string{address, domain} != want {
			t.Errorf("%q offers %q %q, want %q", from, address, domain, want)
		}
	}
}

// A domain's case is mapped as IDNA (UTS 46) maps it, not by lowering it first: a dotted capital
// I is no i, so İbm.com is not ibm.com; the address's own part is lowercased.
func TestADomainsCaseIsMappedAsIDNAMapsIt(t *testing.T) {
	if got, _ := PictureSender("bo@İbm.com"); got == "bo@ibm.com" {
		t.Errorf("bo@İbm.com kept as %q", got)
	}
	if names := PictureSendersOf("bo@İbm.com"); len(names) == 2 && names[1] == "ibm.com" {
		t.Errorf("bo@İbm.com names %q", names)
	}
	sharp, ok := PictureSender("STRAẞE.de")
	if lower, _ := PictureSender("straße.de"); !ok || sharp != lower || !strings.HasPrefix(sharp, "xn--") {
		t.Errorf("STRAẞE.de kept as %q, straße.de as %q", sharp, lower)
	}
	if got, ok := PictureSender("ÅSA@Example.ORG"); !ok || got != "åsa@example.org" {
		t.Errorf("the address's own part kept as %q", got)
	}
}

// Only the mail providers' own domains are shared: a company whose name a provider's also is
// (bol.com, o2.co.uk) is a domain of its own, while each provider's country domains stay refused.
func TestOnlyTheProvidersOwnDomainsAreShared(t *testing.T) {
	for _, own := range []string{"bol.com", "o2.co.uk", "wp.com", "aim.org", "orange.example", "live.example", "terra.example"} {
		if _, ok := PictureSender(own); !ok {
			t.Errorf("%q refused", own)
		}
	}
	for _, shared := range []string{"hotmail.co.uk", "outlook.de", "yahoo.co.uk", "gmx.at", "yandex.ru", "live.se",
		"aol.co.uk", "o2.pl", "orange.fr", "bol.com.br", "terra.com.br"} {
		if _, ok := PictureSender(shared); ok {
			t.Errorf("%q taken", shared)
		}
		if !IsSharedPictureDomain(shared) {
			t.Errorf("%q is not told shared", shared)
		}
	}
	if IsSharedPictureDomain("bol.com") || IsSharedPictureDomain("bo@gmail.com") || IsSharedPictureDomain("not a domain") {
		t.Error("told shared")
	}
}

// What is shown of a kept sender: its domain as Unicode, unless a label mixes scripts (a Cyrillic
// а among Latin letters looks like an a) or does not read back; the key itself otherwise.
func TestAPictureSenderIsShownInUnicodeUnlessItMixesScripts(t *testing.T) {
	for key, want := range map[string]string{
		"xn--exmple-cua.se":     "exämple.se",
		"åsa@xn--exmple-cua.se": "åsa@exämple.se",
		"example.org":           "example.org",
		"bo@example.org":        "bo@example.org",
		"xn--e1afmkfd.xn--p1ai": "пример.рф",
		"xn--pple-43d.com":      "xn--pple-43d.com",
		"bo@xn--pple-43d.com":   "bo@xn--pple-43d.com",
		"xn--a.org":             "xn--a.org",
	} {
		if got := PictureSenderShown(key); got != want {
			t.Errorf("%q shown as %q, want %q", key, got, want)
		}
	}
}

// Labels of Japanese, Korean and Chinese mix their scripts as UTS 39's augmented sets have it
// (Han with Hiragana and Katakana, with Hangul, with Bopomofo) and are shown in Unicode; Latin with
// Cyrillic, and Hangul with Hiragana, still fall back to the key.
func TestCJKLabelsAreShownInUnicode(t *testing.T) {
	for _, shown := range []string{"日本語のサイト.jp", "カタカナと漢字.jp", "한국어漢字.kr", "中文ㄅㄆ.tw", "例え.テスト"} {
		key, ok := PictureSender(shown)
		if !ok {
			t.Fatalf("%q refused", shown)
		}
		if got := PictureSenderShown(key); got != shown {
			t.Errorf("%q shown as %q", shown, got)
		}
	}
	for _, mixed := range []string{"аpple.com", "한국のサイト.kr", "ㄅのㄆ.jp"} {
		key, ok := PictureSender(mixed)
		if !ok {
			continue
		}
		if got := PictureSenderShown(key); got != key {
			t.Errorf("%q shown as %q", mixed, got)
		}
	}
}

// A big provider's domain in any country is shared, by its name under a country or a generic
// suffix, though the list names none of them.
func TestABigProvidersCountryDomainsAreShared(t *testing.T) {
	for _, shared := range []string{"hotmail.co.il", "hotmail.com.tw", "live.co.il", "yahoo.cl", "msn.de", "gmx.info",
		"yandex.az", "outlook.com.pe", "aol.net"} {
		if _, ok := PictureSender(shared); ok {
			t.Errorf("%q taken", shared)
		}
	}
	for _, own := range []string{"bol.com", "o2.co.uk", "wp.com", "aim.org", "orange.example", "live.example", "shop.example"} {
		if _, ok := PictureSender(own); !ok {
			t.Errorf("%q refused", own)
		}
	}
}

// Showing a large list is cheap: an ASCII sender takes no look at the script tables.
func BenchmarkPictureSenderShown(b *testing.B) {
	keys := []string{"bo@example.org", "news@shop.example", "xn--exmple-cua.se", "xn--e1afmkfd.xn--p1ai"}
	for i := 0; b.Loop(); i++ {
		_ = PictureSenderShown(keys[i%len(keys)])
	}
}

// pictureSenderSeeds are FuzzPictureSender's seeds, run as unit cases by TestPictureSenderSeeds.
func pictureSenderSeeds(_ testing.TB, add func(text string)) {
	for _, seed := range []string{"bo@example.org", "example.org", "", "@", "a@b@c", "\xff", "bo@example.org\r\n",
		"bo@exa\u202emple.org", "b\u200bo@exämple.se", "İbm.com"} {
		add(seed)
	}
	for _, r := range hiddenTable {
		add("bo" + string(r) + "@example.org")
	}
}

func TestPictureSenderSeeds(t *testing.T) {
	pictureSenderSeeds(t, func(text string) { checkPictureSender(t, text) })
}

func checkPictureSender(t *testing.T, text string) {
	got, ok := PictureSender(text)
	_ = PictureSendersOf(text)
	_ = PictureSenderShown(text)
	if address, domain := PictureChoices(text); domain != "" && address == "" {
		t.Errorf("%q offers a domain without an address", text)
	}
	if !ok {
		return
	}
	if !utf8.ValidString(got) || len(got) > maxPictureSender || strings.ContainsAny(got, string(hiddenTable)) {
		t.Errorf("%q kept as %q", text, got)
	}
	if shown := PictureSenderShown(got); strings.ContainsAny(shown, string(hiddenTable)) {
		t.Errorf("%q shown as %q", got, shown)
	}
	if again, ok := PictureSender(got); !ok || again != got {
		t.Errorf("%q read again is %q %v", got, again, ok)
	}
}

// hiddenTable is the characters, listed by hand, that show as nothing or as a space or steer the
// text around them: what is kept must hold none of them, whatever reads it.
var hiddenTable = []rune{
	0x00, 0x09, 0x0a, 0x0d, 0x1f, 0x20, 0x7f, 0x85, 0x9f, 0xa0, 0xad, 0x034f, 0x061c, 0x115f, 0x1160, 0x17b4,
	0x180e, 0x2000, 0x200a, 0x200b, 0x200c, 0x200d, 0x200e, 0x200f, 0x2028, 0x2029, 0x202a, 0x202e, 0x202f,
	0x205f, 0x2060, 0x2064, 0x2066, 0x2069, 0x206f, 0x2800, 0x3000, 0x3164, 0xfe00, 0xfe0f, 0xfeff, 0xffa0,
	0xfff9, 0xfffb, 0xe0001, 0xe0020, 0xe0100,
}
