// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// phoneWrittenPassphrase opens testdata/swift-written.outwright-setup, a file the phone made.
const phoneWrittenPassphrase = "abacus-abdomen-abdominal-abide-abiding-ability"

var small = Argon2Parameters{Passes: 1, Lanes: 1, MemoryExponent: 10}

func testBundle(version int, parts map[string]Part) Bundle {
	if parts == nil {
		parts = map[string]Part{
			"accounts": {Version: 1, Content: []byte(`{"a":1}`)},
			"keys":     {Version: 1, Content: []byte(`{"k":2}`)},
		}
	}
	return Bundle{Version: version, Created: time.Unix(1_800_000_000, 0).UTC(), Device: "Test phone", Parts: parts}
}

func generated(t testing.TB) Passphrase {
	t.Helper()
	p, err := GeneratePassphrase()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func typed(t testing.TB, s string) Passphrase {
	t.Helper()
	p, err := ParsePassphrase(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// sealedPlain is plain sealed as a file by a writer that checks nothing.
func sealedPlain(t testing.TB, plain []byte, pass Passphrase) []byte {
	t.Helper()
	file, err := SealMessage(plain, []byte(pass.Display()), small)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

func TestBundleRoundTripsThroughTheFile(t *testing.T) {
	pass := generated(t)
	original := testBundle(1, nil)
	file, err := WriteBundleWith(original, pass, small)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := ReadBundle(file, pass)
	if err != nil || !reflect.DeepEqual(opened, original) {
		t.Errorf("opened %+v, %v", opened, err)
	}
	if _, err := ReadBundle(file, generated(t)); !errors.Is(err, ErrWrongPassphrase) {
		t.Errorf("other passphrase: %v", err)
	}
}

// The file says the cost it was written at.
func TestTheFileSaysItsCost(t *testing.T) {
	pass := generated(t)
	file, err := WriteBundleWith(testBundle(1, nil), pass, WriterParameters)
	if err != nil {
		t.Fatal(err)
	}
	// Packet header (2), version, count, cipher, AEAD, S2K length, S2K type and 16 octets of salt: then t, p, m.
	if got := (Argon2Parameters{file[24], file[25], file[26]}); got != WriterParameters {
		t.Errorf("cost %v", got)
	}
	if _, err := ReadBundle(file, pass); err != nil {
		t.Error(err)
	}
}

// A wrong passphrase, or a file cut short, gives nothing of the bundle: the caller has nothing to add.
func TestAWrongPassphraseAddsNothing(t *testing.T) {
	pass := generated(t)
	file, err := WriteBundleWith(testBundle(1, nil), pass, small)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadBundle(file, generated(t))
	if !errors.Is(err, ErrWrongPassphrase) || !reflect.DeepEqual(got, Bundle{}) {
		t.Errorf("wrong passphrase: %+v, %v", got, err)
	}
	for _, n := range []int{0, 1, len(file) / 2, len(file) - 1} {
		got, err := ReadBundle(file[:n], pass)
		if err == nil || !reflect.DeepEqual(got, Bundle{}) {
			t.Errorf("cut to %d: %+v, %v", n, got, err)
		}
	}
}

// A file over the largest is refused before it is decrypted.
func TestAnOversizedFileIsRefused(t *testing.T) {
	got, err := ReadBundle(make([]byte, MaxMessageSize+1), generated(t))
	if !errors.Is(err, ErrTooLarge) || !reflect.DeepEqual(got, Bundle{}) {
		t.Errorf("got %+v, %v", got, err)
	}
}

// The device a bundle names is hostile: shown without control and format characters, cut, possibly empty.
func TestTheDeviceIsShownCleanedAndCut(t *testing.T) {
	held := testBundle(1, nil)
	held.Device = "Pat‮s\u0007 phone"
	if held.ShownDevice() != "Pats phone" {
		t.Errorf("%q", held.ShownDevice())
	}
	held.Device = strings.Repeat("é", 500)
	if shown := held.ShownDevice(); len(shown) > MaxTitle || shown == "" {
		t.Errorf("%d octets", len(shown))
	}
	held.Device = "​\u0000"
	if held.ShownDevice() != "" {
		t.Errorf("%q", held.ShownDevice())
	}
}

func TestOpenedRefusesNewerVersion(t *testing.T) {
	pass := generated(t)
	file, err := WriteBundleWith(testBundle(2, nil), pass, small)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadBundle(file, pass); !errors.Is(err, ErrUnsupported) {
		t.Errorf("got %v", err)
	}
}

// bundleJSON encodes without the writer's checks, with the same date format.
func bundleJSON(t testing.TB, parts map[string]Part) []byte {
	t.Helper()
	raw := map[string]any{"version": 1, "created": "2027-01-15T08:00:00Z", "device": "x", "parts": map[string]any{}}
	ps := raw["parts"].(map[string]any)
	for name, p := range parts {
		ps[name] = map[string]any{"version": p.Version, "content": p.Content}
	}
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestOpenedRefusesTooManyParts(t *testing.T) {
	pass := generated(t)
	parts := map[string]Part{}
	for i := range 65 {
		parts[fmt.Sprintf("p%d", i)] = Part{Version: 1, Content: []byte{}}
	}
	if _, err := WriteBundleWith(testBundle(1, parts), pass, small); !errors.Is(err, ErrTooLarge) {
		t.Errorf("write: %v", err)
	}
	// Sealed by a writer that did not check: the reader still refuses.
	if _, err := ReadBundle(sealedPlain(t, bundleJSON(t, parts), pass), pass); !errors.Is(err, ErrTooLarge) {
		t.Errorf("read: %v", err)
	}
}

func TestOpenedRefusesAPartOverTheCap(t *testing.T) {
	pass := generated(t)
	parts := map[string]Part{"big": {Version: 1, Content: make([]byte, MaxPartSize+1)}}
	if _, err := WriteBundleWith(testBundle(1, parts), pass, small); !errors.Is(err, ErrTooLarge) {
		t.Errorf("write: %v", err)
	}
	if _, err := ReadBundle(sealedPlain(t, bundleJSON(t, parts), pass), pass); !errors.Is(err, ErrTooLarge) {
		t.Errorf("read: %v", err)
	}
}

func TestUnknownPartsSurvive(t *testing.T) {
	pass := generated(t)
	b := testBundle(1, nil)
	b.Parts["future"] = Part{Version: 9, Content: []byte("{}")}
	file, _ := WriteBundleWith(b, pass, small)
	opened, err := ReadBundle(file, pass)
	if err != nil || opened.Parts["future"].Version != 9 {
		t.Errorf("%+v, %v", opened.Parts["future"], err)
	}
}

func TestNotJSONIsMalformed(t *testing.T) {
	pass := generated(t)
	if _, err := ReadBundle(sealedPlain(t, []byte{1, 2, 3}, pass), pass); !errors.Is(err, ErrMalformed) {
		t.Errorf("got %v", err)
	}
}

func TestOpenedOnlyFailsWithASetupErrorOrGivesABundle(t *testing.T) {
	pass := generated(t)
	const head = `{"version":1,"created":"2027-01-15T08:00:00Z","device":"x","parts":`
	documents := []string{
		"", "null", "[]", "42", `"x"`, "{}",
		`{"version":"1","created":"2027-01-15T08:00:00Z","device":"x","parts":{}}`,
		`{"version":99999999999999999999,"created":"2027-01-15T08:00:00Z","device":"x","parts":{}}`,
		`{"version":-5,"created":"2027-01-15T08:00:00Z","device":"x","parts":{}}`,
		`{"version":1,"created":"yesterday","device":"x","parts":{}}`,
		head + `[]}`,
		head + `{"a":{"version":1,"content":"!!!not base64"}}}`,
		head + `{"a":{"version":1}}}`,
		head + `{"a":null}}`,
		strings.Repeat("[", 5000), strings.Repeat(`{"a":`, 5000),
		head + `{"a":{"version":1,"content":"AAAA"}}}`,
	}
	inputs := make([][]byte, 0, len(documents)+40)
	for _, d := range documents {
		inputs = append(inputs, []byte(d))
	}
	for range 40 {
		b := make([]byte, mrand.IntN(200))
		for i := range b {
			b[i] = byte(mrand.Uint32())
		}
		inputs = append(inputs, b)
	}
	for _, plain := range inputs {
		b, err := ReadBundle(sealedPlain(t, plain, pass), pass)
		if err != nil {
			if !isSetupError(err) {
				t.Errorf("%.40q: not a setup error: %v", plain, err)
			}
			continue
		}
		if b.Version < 1 || b.Version > BundleVersion {
			t.Errorf("%.40q: version %d", plain, b.Version)
		}
	}
	// Only the last document is a bundle.
	if b, err := ReadBundle(sealedPlain(t, []byte(documents[len(documents)-1]), pass), pass); err != nil ||
		!bytes.Equal(b.Parts["a"].Content, []byte{0, 0, 0}) {
		t.Errorf("valid document: %+v, %v", b, err)
	}
	for range 40 {
		junk := make([]byte, mrand.IntN(300))
		for i := range junk {
			junk[i] = byte(mrand.Uint32())
		}
		if _, err := ReadBundle(junk, pass); err != nil && !isSetupError(err) {
			t.Errorf("junk: %v", err)
		}
	}
}

// A writer that keeps fractional seconds or an offset is read.
func TestCreatedIsReadWithFractionalSecondsAndOffsets(t *testing.T) {
	pass := generated(t)
	for text, want := range map[string]time.Time{
		"2027-01-15T08:00:00Z":           time.Unix(1_800_000_000, 0),
		"2027-01-15T08:00:00.5Z":         time.Unix(1_800_000_000, 500_000_000),
		"2027-01-15T08:00:00.123456789Z": time.Unix(1_800_000_000, 123_456_789),
		"2027-01-15T09:00:00+01:00":      time.Unix(1_800_000_000, 0),
	} {
		doc := fmt.Sprintf(`{"version":1,"created":%q,"device":"x","parts":{}}`, text)
		b, err := ReadBundle(sealedPlain(t, []byte(doc), pass), pass)
		if err != nil || !b.Created.Equal(want) {
			t.Errorf("%s: %v, %v", text, b.Created, err)
		}
	}
	long := fmt.Sprintf(`{"version":1,"created":"2027-01-15T08:00:00.%sZ","device":"x","parts":{}}`, strings.Repeat("1", 60))
	if _, err := ReadBundle(sealedPlain(t, []byte(long), pass), pass); !errors.Is(err, ErrMalformed) {
		t.Errorf("a date of more than 64 octets: %v", err)
	}
}

func TestCreatedIsWrittenInWholeSecondsInUTC(t *testing.T) {
	pass := generated(t)
	b := testBundle(1, nil)
	b.Created = time.Unix(1_800_000_000, 750_000_000).In(time.FixedZone("CET", 3600))
	file, _ := WriteBundleWith(b, pass, small)
	plain, err := OpenMessage(file, []byte(pass.Display()))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(plain, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["created"] != "2027-01-15T08:00:00Z" {
		t.Errorf("created %v", doc["created"])
	}
}

// The JSON is written with sorted keys, as SETUP_FILE.md says, and a part without a title has none.
func TestTheBundleIsWrittenWithSortedKeys(t *testing.T) {
	b := testBundle(1, map[string]Part{"b": {Version: 1, Title: "B", Content: []byte("{}")}, "a": {Version: 2, Content: []byte("[]")}})
	got, err := b.Encode()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"created":"2027-01-15T08:00:00Z","device":"Test phone","parts":{"a":{"content":"W10=","version":2},` +
		`"b":{"content":"e30=","title":"B","version":1}},"version":1}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// A part's title travels beside its version, for a reader that does not know the part.
func TestAPartsTitleRoundTrips(t *testing.T) {
	pass := generated(t)
	file, _ := WriteBundleWith(testBundle(1, map[string]Part{"future": {Version: 1, Title: "Future things", Content: []byte("{}")}}), pass, small)
	opened, err := ReadBundle(file, pass)
	if err != nil || opened.Parts["future"].Title != "Future things" {
		t.Fatalf("%+v, %v", opened, err)
	}
	if label, ok := opened.Label("future"); !ok || label != "Future things" {
		t.Errorf("label %q %v", label, ok)
	}
}

// A title that is missing, empty, too long or holds control characters reads as the part's name.
func TestAHostileTitleReadsAsTheName(t *testing.T) {
	for _, title := range []string{"", "\u0007bell", strings.Repeat("x", MaxTitle+1)} {
		held := testBundle(1, map[string]Part{"future": {Version: 1, Title: title}})
		if label, ok := held.Label("future"); !ok || label != "future" {
			t.Errorf("%.20q: %q %v", title, label, ok)
		}
	}
	long := strings.Repeat("n", 10_000)
	named := testBundle(1, map[string]Part{long: {Version: 1}})
	if label, ok := named.Label(long); !ok || len(label) > MaxTitle {
		t.Errorf("%d octets, %v", len(label), ok)
	}
}

// A few characters carrying thousands of combining marks are capped by their bytes.
func TestATitleIsCappedByItsBytes(t *testing.T) {
	heavy := strings.Repeat("a"+strings.Repeat("́", 1000), 4)
	held := testBundle(1, map[string]Part{"future": {Version: 1, Title: heavy}})
	if label, ok := held.Label("future"); !ok || label != "future" {
		t.Errorf("%q %v", label, ok)
	}
	named := testBundle(1, map[string]Part{heavy: {Version: 1}})
	// Not one of its characters fits: there is nothing to show of it.
	if label, ok := named.Label(heavy); ok {
		t.Errorf("label %d octets", len(label))
	}
}

// A name with control or format characters is never shown: there is no label, and the screens show their own
// placeholder.
func TestAHostileNameReadsAsThePlaceholder(t *testing.T) {
	for _, name := range []string{"bell\u0007", "rtl‮gpj", ""} {
		named := testBundle(1, map[string]Part{name: {Version: 1, Title: "​"}})
		if label, ok := named.Label(name); ok {
			t.Errorf("%q: %q", name, label)
		}
	}
}

// A file the phone wrote (SetupBundle.swift) opens here, with its parts as the phone wrote them.
func TestAFileThePhoneWroteOpens(t *testing.T) {
	file, err := os.ReadFile("testdata/swift-written.outwright-setup")
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadBundle(file, typed(t, phoneWrittenPassphrase))
	if err != nil {
		t.Fatal(err)
	}
	want := Bundle{Version: 1, Created: time.Unix(1_800_000_000, 0).UTC(), Device: "Pat’s iPhone", Parts: map[string]Part{
		"accounts": {Version: 1, Title: "Accounts", Content: []byte(`{"accounts":[]}`)},
		"future":   {Version: 3, Content: []byte(`{"x":[1,2,3]}`)},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

// isSetupError is true for an error of this package: a reader fails with nothing else.
func isSetupError(err error) bool {
	var e Error
	return errors.As(err, &e)
}

// goWrittenBundle is a bundle as the engine writes one, a seed of the fuzz test.
func goWrittenBundle() Bundle {
	return Bundle{Version: 1, Created: time.Date(2026, 11, 19, 8, 0, 0, 0, time.UTC), Device: "Outwright on a Mac",
		Parts: map[string]Part{
			"accounts":      {Version: 1, Title: "Accounts", Content: []byte(`{"accounts":[]}`)},
			"subscriptions": {Version: 1, Title: "Subscriptions", Content: []byte(`{"calendars":[]}`)},
			"future":        {Version: 7, Content: []byte(`{"x":true}`)},
		}}
}
