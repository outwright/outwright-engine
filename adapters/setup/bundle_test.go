// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestBundleFile is the setup file from the owner's side: a bundle written and read, what it refuses,
// how hostile text in it is shown, and the passphrases that seal it.
func TestBundleFile(t *testing.T) {
	pass := generated(t)
	original := testBundle(1, nil)
	file, err := WriteBundleWith(original, pass, small)
	if err != nil {
		t.Fatal(err)
	}
	read := func(plain string) (Bundle, error) { return ReadBundle(sealedPlain(t, []byte(plain), pass), pass) }
	const head = `{"version":1,"created":"2027-01-15T08:00:00Z","device":"x","parts":`

	if !t.Run("a bundle round trips and a wrong passphrase or a cut file adds nothing", func(t *testing.T) {
		got, err := ReadBundle(file, pass)
		if err != nil || !reflect.DeepEqual(got, original) {
			t.Fatalf("opened %+v, %v", got, err)
		}
		got, err = ReadBundle(file, generated(t))
		if !errors.Is(err, ErrWrongPassphrase) || !reflect.DeepEqual(got, Bundle{}) {
			t.Errorf("wrong passphrase: %+v, %v", got, err)
		}
		for _, n := range []int{0, 1, len(file) / 2, len(file) - 1} {
			if got, err := ReadBundle(file[:n], pass); err == nil || !reflect.DeepEqual(got, Bundle{}) {
				t.Errorf("cut to %d: %+v, %v", n, got, err)
			}
		}
	}) {
		return
	}

	if !t.Run("the file says its cost", func(t *testing.T) {
		costly, err := WriteBundleWith(original, pass, Argon2Parameters{Passes: 2, Lanes: 1, MemoryExponent: 9})
		if err != nil {
			t.Fatal(err)
		}
		// Packet header (2), version, count, cipher, AEAD, S2K length, S2K type and 16 octets of salt: then t, p, m.
		if got := (Argon2Parameters{Passes: costly[24], Lanes: costly[25], MemoryExponent: costly[26]}); got.Passes != 2 || got.MemoryExponent != 9 {
			t.Errorf("cost %v", got)
		}
		if _, err := ReadBundle(costly, pass); err != nil {
			t.Error(err)
		}
	}) {
		return
	}

	if !t.Run("an oversized file or part is refused, by writer and reader", func(t *testing.T) {
		limits := bundleLimits{file: 4096, part: 4}
		got, err := readBundle(make([]byte, limits.file+1), pass, limits)
		if !errors.Is(err, ErrTooLarge) || !reflect.DeepEqual(got, Bundle{}) {
			t.Errorf("a file over the limit: %+v, %v", got, err)
		}
		parts := map[string]Part{"big": {Version: 1, Content: make([]byte, limits.part+1)}}
		if _, err := testBundle(1, parts).encode(limits); !errors.Is(err, ErrTooLarge) {
			t.Errorf("write: %v", err)
		}
		// Sealed by a writer that checks nothing: the reader still refuses.
		if _, err := readBundle(sealedPlain(t, bundleJSON(t, parts), pass), pass, limits); !errors.Is(err, ErrTooLarge) {
			t.Errorf("read: %v", err)
		}
		if _, err := readBundle(sealedPlain(t, bundleJSON(t, parts), pass), pass, bundleLimits{}); err != nil {
			t.Errorf("the same part under the real limits: %v", err)
		}
	}) {
		return
	}

	if !t.Run("a newer version and too many parts are refused, unknown parts survive", func(t *testing.T) {
		newer, _ := WriteBundleWith(testBundle(2, nil), pass, small)
		if _, err := ReadBundle(newer, pass); !errors.Is(err, ErrUnsupported) {
			t.Errorf("newer: %v", err)
		}
		parts := map[string]Part{}
		for i := range MaxParts + 1 {
			parts[fmt.Sprintf("p%d", i)] = Part{Version: 1, Content: []byte{}}
		}
		if _, err := WriteBundleWith(testBundle(1, parts), pass, small); !errors.Is(err, ErrTooLarge) {
			t.Errorf("write: %v", err)
		}
		if _, err := ReadBundle(sealedPlain(t, bundleJSON(t, parts), pass), pass); !errors.Is(err, ErrTooLarge) {
			t.Errorf("read: %v", err)
		}
		withFuture := testBundle(1, nil)
		withFuture.Parts["future"] = Part{Version: 9, Content: []byte("{}")}
		again, _ := WriteBundleWith(withFuture, pass, small)
		if got, err := ReadBundle(again, pass); err != nil || got.Parts["future"].Version != 9 {
			t.Errorf("%+v, %v", got.Parts["future"], err)
		}
	}) {
		return
	}

	if !t.Run("a document that is not a bundle fails with a setup error", func(t *testing.T) {
		for _, doc := range []string{"", "null", "[]", "42", "{}", "\x01\x02\x03",
			`{"version":"1","created":"2027-01-15T08:00:00Z","device":"x","parts":{}}`,
			`{"version":99999999999999999999,"created":"2027-01-15T08:00:00Z","device":"x","parts":{}}`,
			`{"version":-5,"created":"2027-01-15T08:00:00Z","device":"x","parts":{}}`,
			`{"version":1,"created":"yesterday","device":"x","parts":{}}`,
			head + `[]}`, head + `{"a":{"version":1,"content":"!!!not base64"}}}`, head + `{"a":{"version":1}}}`,
			head + `{"a":null}}`, strings.Repeat("[", 3000), strings.Repeat(`{"a":`, 3000)} {
			if _, err := read(doc); err == nil || !isSetupError(err) {
				t.Errorf("%.30q: %v", doc, err)
			}
		}
		if b, err := read(head + `{"a":{"version":1,"content":"AAAA"}}}`); err != nil || !bytes.Equal(b.Parts["a"].Content, []byte{0, 0, 0}) {
			t.Errorf("a valid document: %+v, %v", b, err)
		}
	}) {
		return
	}

	if !t.Run("created is read with fractions and offsets, written in whole seconds in UTC, keys sorted", func(t *testing.T) {
		for text, want := range map[string]time.Time{
			"2027-01-15T08:00:00Z":           time.Unix(1_800_000_000, 0),
			"2027-01-15T08:00:00.5Z":         time.Unix(1_800_000_000, 500_000_000),
			"2027-01-15T08:00:00.123456789Z": time.Unix(1_800_000_000, 123_456_789),
			"2027-01-15T09:00:00+01:00":      time.Unix(1_800_000_000, 0),
		} {
			b, err := read(fmt.Sprintf(`{"version":1,"created":%q,"device":"x","parts":{}}`, text))
			if err != nil || !b.Created.Equal(want) {
				t.Errorf("%s: %v, %v", text, b.Created, err)
			}
		}
		long := fmt.Sprintf(`{"version":1,"created":"2027-01-15T08:00:00.%sZ","device":"x","parts":{}}`, strings.Repeat("1", 60))
		if _, err := read(long); !errors.Is(err, ErrMalformed) {
			t.Errorf("a date over 64 octets: %v", err)
		}
		b := testBundle(1, map[string]Part{"b": {Version: 1, Title: "B", Content: []byte("{}")}, "a": {Version: 2, Content: []byte("[]")}})
		b.Created = time.Unix(1_800_000_000, 750_000_000).In(time.FixedZone("CET", 3600))
		doc, err := b.Encode()
		if err != nil {
			t.Fatal(err)
		}
		want := `{"created":"2027-01-15T08:00:00Z","device":"Test phone","parts":{"a":{"content":"W10=","version":2},` +
			`"b":{"content":"e30=","title":"B","version":1}},"version":1}`
		if string(doc) != want {
			t.Errorf("got  %s\nwant %s", doc, want)
		}
		if !json.Valid(doc) {
			t.Error("not JSON")
		}
	}) {
		return
	}

	if !t.Run("what the bundle names is shown cleaned, cut and never as hostile text", func(t *testing.T) {
		held := testBundle(1, nil)
		for device, want := range map[string]string{"Pat‮s\u0007 phone": "Pats phone", "​\u0000": ""} {
			held.Device = device
			if held.ShownDevice() != want {
				t.Errorf("%q shown %q", device, held.ShownDevice())
			}
		}
		held.Device = strings.Repeat("é", MaxTitle)
		if shown := held.ShownDevice(); len(shown) > MaxTitle || shown == "" {
			t.Errorf("%d octets", len(shown))
		}
		titled := testBundle(1, map[string]Part{"future": {Version: 1, Title: "Future things"}})
		if label, ok := titled.Label("future"); !ok || label != "Future things" {
			t.Errorf("label %q %v", label, ok)
		}
		for _, title := range []string{"", "\u0007bell", strings.Repeat("x", MaxTitle+1)} {
			b := testBundle(1, map[string]Part{"future": {Version: 1, Title: title}})
			if label, ok := b.Label("future"); !ok || label != "future" {
				t.Errorf("%.20q reads as %q %v", title, label, ok)
			}
		}
		long := strings.Repeat("n", MaxTitle+1)
		if label, ok := testBundle(1, map[string]Part{long: {Version: 1}}).Label(long); !ok || len(label) > MaxTitle {
			t.Errorf("a long name: %d octets, %v", len(label), ok)
		}
		heavy := strings.Repeat("a"+strings.Repeat("\u0301", 130), 2)
		if label, ok := testBundle(1, map[string]Part{"future": {Version: 1, Title: heavy}}).Label("future"); !ok || label != "future" {
			t.Errorf("a title of many marks: %q %v", label, ok)
		}
		if label, ok := testBundle(1, map[string]Part{heavy: {Version: 1}}).Label(heavy); ok {
			t.Errorf("a name none of whose characters fit: %d octets", len(label))
		}
		for _, name := range []string{"bell\u0007", "rtl‮gpj", ""} {
			if label, ok := testBundle(1, map[string]Part{name: {Version: 1, Title: "​"}}).Label(name); ok {
				t.Errorf("%q shown as %q", name, label)
			}
		}
	}) {
		return
	}

	if !t.Run("a file the phone wrote opens, an old one with its six words typed any way", func(t *testing.T) {
		phoneFile, err := os.ReadFile("testdata/swift-written.outwright-setup")
		if err != nil {
			t.Fatal(err)
		}
		got, err := ReadBundle(phoneFile, typed(t, phoneWrittenPassphrase))
		want := Bundle{Version: 1, Created: time.Unix(1_800_000_000, 0).UTC(), Device: "Pat’s iPhone", Parts: map[string]Part{
			"accounts": {Version: 1, Title: "Accounts", Content: []byte(`{"accounts":[]}`)},
			"future":   {Version: 3, Content: []byte(`{"x":[1,2,3]}`)},
		}}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, %v", got, err)
		}
		messy := typed(t, "  Abacus abdomen - ABDOMINAL abide   abiding-ability ")
		if len(messy.Words()) != 6 {
			t.Errorf("%d words", len(messy.Words()))
		}
		if _, err := ReadBundle(phoneFile, messy); err != nil {
			t.Error(err)
		}
	}) {
		return
	}

	t.Run("passphrases: the list, its words typed, the owner's own, weak ones", func(t *testing.T) {
		words, err := WordList()
		if err != nil {
			t.Fatal(err)
		}
		unique := map[string]bool{}
		for _, w := range words {
			unique[w] = true
		}
		if len(words) != 7776 || len(unique) != 7776 {
			t.Errorf("%d words, %d unique", len(words), len(unique))
		}
		made := generated(t)
		if len(made.Words()) != PassphraseWords || made.Equal(generated(t)) {
			t.Errorf("%d words, or two alike", len(made.Words()))
		}
		for range 100 {
			p := generated(t)
			for _, w := range p.Words() {
				if strings.Contains(w, "-") || !slices.Contains(words, w) {
					t.Fatalf("%q", w)
				}
			}
			if back, err := ParsePassphrase(p.Display()); err != nil || !back.Equal(p) {
				t.Fatalf("typed back: %v", err)
			}
		}
		upper := make([]string, 0, PassphraseWords)
		for _, w := range made.Words() {
			upper = append(upper, strings.ToUpper(w))
		}
		if got, err := ParsePassphrase("  " + strings.Join(upper, " -  ") + " "); err != nil || !got.Equal(made) {
			t.Errorf("typed messily: %v", err)
		}
		for _, shown := range []string{fmt.Sprintf("%v %+v %#v %s", made, made, made, made), fmt.Sprintf("%v %#v", &made, &made)} {
			tokens := strings.FieldsFunc(strings.ToLower(shown), func(r rune) bool { return r < 'a' || r > 'z' })
			for _, w := range made.Words() {
				if slices.Contains(tokens, w) {
					t.Errorf("printing shows %q", w)
				}
			}
		}
		composed, decomposed := "Blåbärssoppa på söndag", "Blåbärssoppa på söndag"
		a, errA := ParsePassphrase(" " + composed + " ")
		b, errB := ParsePassphrase(decomposed)
		if errA != nil || errB != nil || !a.Equal(b) {
			t.Fatalf("the owner's own: %v %v", errA, errB)
		}
		sealed, _ := SealMessage([]byte("plain"), []byte(a.Display()), small)
		if plain, err := OpenMessage(sealed, []byte(b.Display())); err != nil || string(plain) != "plain" {
			t.Errorf("%q %v", plain, err)
		}
		for _, text := range []string{"", "  \t\n", strings.Repeat("a", 1025), "\xff\xfe"} {
			if _, err := ParsePassphrase(text); !errors.Is(err, ErrMalformed) {
				t.Errorf("%.20q: %v", text, err)
			}
		}
		// The floor is a sentence of the owner's own: ordinary sentences of seven words or more pass,
		// short phrases, a word and a year, and eight letters of any kind do not.
		for _, weak := range []string{"hunter2", "password123", "letmein", "12345678", "aaaaaaaaaaaa", "abcdefgh12345",
			"qwertyuiop123", "Password1!", "one two", "abacus abacus abacus abacus abacus abacus", "correct horse battery",
			"correct horse battery staple", "summer2024", "Stockholm 1987", "Kv7#pQ2x", "k3Jp9xQmzV", "stRong de!io 54kQp",
			"the cat sat on the mat", "I love you so much darling", "abacus abdomen abdominal abide abiding ability",
			"my dog Bruno chases cars", "blåbärssoppa på söndag"} {
			if err := typed(t, weak).CheckStrength(); !errors.Is(err, ErrWeakPassphrase) {
				t.Errorf("%q passes: %v", weak, err)
			}
		}
		for _, fine := range []string{"I am flying on the moon in a car at 7 o'clock", "my sister bakes bread every sunday in Lund",
			"the old red bicycle sleeps under our kitchen window", "we ate pancakes on the roof when it rained",
			"Grandma keeps three cats and a parrot named Olle", "jag cyklar till jobbet varje tisdag med min hund",
			"my dog Bruno chases cars on sundays", "my dog Bruno chases red cars every morning",
			"jag cyklar till jobbet varje tisdag morgon", "min katt sover alltid i fönstret på kvällen",
			"mormor bakar bullar varje lördag i Lund"} {
			if err := typed(t, fine).CheckStrength(); err != nil {
				t.Errorf("%q: %v", fine, err)
			}
			if share := StrengthShare(fine); share != 100 {
				t.Errorf("%q is %d%% of the way", fine, share)
			}
		}
		// As it is typed, a passphrase gets further toward the floor with each word, and is all the
		// way only once it passes.
		for _, weak := range []string{"hunter2", "correct horse battery staple", "the cat sat on the mat"} {
			if share := StrengthShare(weak); share >= 100 {
				t.Errorf("%q is all the way", weak)
			}
		}
		if share := StrengthShare(""); share != 0 {
			t.Errorf("nothing typed is %d%% of the way", share)
		}
		growing := []string{"my", "my sister bakes", "my sister bakes bread every", "my sister bakes bread every sunday in Lund"}
		for i := 1; i < len(growing); i++ {
			if StrengthShare(growing[i]) <= StrengthShare(growing[i-1]) {
				t.Errorf("%q is no further than %q", growing[i], growing[i-1])
			}
		}
	})
}
