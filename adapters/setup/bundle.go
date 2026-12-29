// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"encoding/json"
	"time"
	"unicode"
)

const (
	// BundleVersion is the bundle's format version this build writes and the newest it reads.
	BundleVersion = 1
	// MaxParts is the most parts a bundle holds.
	MaxParts = 64
	// MaxPartSize is the largest part's content, before base64.
	MaxPartSize = 8 * 1024 * 1024
	// MaxTitle is the longest part title, part name or device name shown, in UTF-8 octets.
	MaxTitle = 256
	// maxDate is the longest created date read, in octets.
	maxDate = 64
)

// Bundle is what a setup file carries once opened, and what a move carries in its bundle record:
// named parts, each the JSON of one piece of the setup (the setup file's format, "The bundle").
type Bundle struct {
	Version int
	// Created is when the bundle was made; it is written in whole seconds in UTC.
	Created time.Time
	// Device is the name of the device that made it. Hostile: shown through ShownDevice.
	Device string
	Parts  map[string]Part
}

// Part is one piece of a setup.
type Part struct {
	// Version is the part's own format version.
	Version int
	// Title is the part's name for the owner in the language of the device that wrote it, empty
	// for none: shown by a reader that does not know the part. Hostile: shown through Label.
	Title string
	// Content is the part's own JSON.
	Content []byte
}

// WriteBundleWith is b as a setup file, encrypted with pass at cost p.
func WriteBundleWith(b Bundle, pass Passphrase, p Argon2Parameters) ([]byte, error) {
	if pass.IsZero() {
		return nil, ErrMalformed
	}
	plain, err := b.Encode()
	if err != nil {
		return nil, err
	}
	return SealMessage(plain, []byte(pass.Display()), p)
}

// ReadBundle opens a setup file with pass. Any failure gives the zero Bundle: a file with the
// wrong passphrase, cut short or over the limits gives nothing to add.
func ReadBundle(file []byte, pass Passphrase) (Bundle, error) {
	return readBundle(file, pass, bundleLimits{})
}

// bundleLimits are the sizes a bundle is held to; a zero field is the constant (MaxMessageSize,
// MaxPartSize), and a test sets a small one to cross it with little data.
type bundleLimits struct {
	file, part int
}

func (l bundleLimits) fileLimit() int {
	if l.file > 0 {
		return l.file
	}
	return MaxMessageSize
}

func (l bundleLimits) partLimit() int {
	if l.part > 0 {
		return l.part
	}
	return MaxPartSize
}

func readBundle(file []byte, pass Passphrase, limits bundleLimits) (Bundle, error) {
	if len(file) > limits.fileLimit() {
		return Bundle{}, ErrTooLarge
	}
	plain, err := OpenMessage(file, []byte(pass.Display()))
	if err != nil {
		return Bundle{}, err
	}
	return decodeBundle(plain, limits)
}

// The JSON of a bundle and a part, with their keys in sorted order: encoding/json writes a
// struct's fields in order and a map's keys sorted, so the document's keys are sorted as
// the setup file's format says.
type bundleDocument struct {
	Created string                  `json:"created"`
	Device  string                  `json:"device"`
	Parts   map[string]partDocument `json:"parts"`
	Version int                     `json:"version"`
}

type partDocument struct {
	Content []byte `json:"content"`
	Title   string `json:"title,omitempty"`
	Version int    `json:"version"`
}

// Encode is the bundle's JSON, as a setup file or a move carries it.
func (b Bundle) Encode() ([]byte, error) { return b.encode(bundleLimits{}) }

func (b Bundle) encode(limits bundleLimits) ([]byte, error) {
	if err := checkLimits(b.Parts, limits); err != nil {
		return nil, err
	}
	doc := bundleDocument{Created: b.Created.UTC().Truncate(time.Second).Format(time.RFC3339), Device: b.Device,
		Parts: make(map[string]partDocument, len(b.Parts)), Version: b.Version}
	for name, p := range b.Parts {
		content := p.Content
		if content == nil {
			content = []byte{}
		}
		doc.Parts[name] = partDocument{Content: content, Title: p.Title, Version: p.Version}
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, ErrMalformed
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n")), nil
}

func checkLimits(parts map[string]Part, limits bundleLimits) error {
	if len(parts) > MaxParts {
		return ErrTooLarge
	}
	for _, p := range parts {
		if len(p.Content) > limits.partLimit() {
			return ErrTooLarge
		}
	}
	return nil
}

// The JSON read: every field is a pointer, so one that is missing or null is told from one that
// is there, as the phone's decoder requires.
type bundleRead struct {
	Created *string               `json:"created"`
	Device  *string               `json:"device"`
	Parts   *map[string]*partRead `json:"parts"`
	Version *int                  `json:"version"`
}

type partRead struct {
	Content *[]byte `json:"content"`
	Title   *string `json:"title"`
	Version *int    `json:"version"`
}

// DecodeBundle is a bundle from its JSON, which is hostile: the fields, the version and the limits
// are checked. A newer version is ErrUnsupported.
func DecodeBundle(doc []byte) (Bundle, error) { return decodeBundle(doc, bundleLimits{}) }

func decodeBundle(doc []byte, limits bundleLimits) (Bundle, error) {
	var read bundleRead
	if err := json.Unmarshal(doc, &read); err != nil {
		return Bundle{}, ErrMalformed
	}
	if read.Created == nil || read.Device == nil || read.Parts == nil || read.Version == nil {
		return Bundle{}, ErrMalformed
	}
	created, err := parseCreated(*read.Created)
	if err != nil {
		return Bundle{}, err
	}
	b := Bundle{Version: *read.Version, Created: created, Device: *read.Device,
		Parts: make(map[string]Part, len(*read.Parts))}
	for name, p := range *read.Parts {
		if p == nil || p.Content == nil || p.Version == nil {
			return Bundle{}, ErrMalformed
		}
		part := Part{Version: *p.Version, Content: *p.Content}
		if p.Title != nil {
			part.Title = *p.Title
		}
		b.Parts[name] = part
	}
	if b.Version < 1 {
		return Bundle{}, ErrMalformed
	}
	if b.Version > BundleVersion {
		return Bundle{}, ErrUnsupported
	}
	if err := checkLimits(b.Parts, limits); err != nil {
		return Bundle{}, err
	}
	return b, nil
}

// parseCreated reads an RFC 3339 date, with or without fractional seconds and with Z or an
// offset (another writer may keep them), in UTC.
func parseCreated(text string) (time.Time, error) {
	if len(text) > maxDate {
		return time.Time{}, ErrMalformed
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}, ErrMalformed
	}
	return t.UTC(), nil
}

// ShownDevice is the name of the device that made the bundle as the owner may be shown it: without
// control and format characters, cut to MaxTitle octets at a character. Possibly empty, for which
// a screen shows its own word.
func (b Bundle) ShownDevice() string { return cutText(cleanText(b.Device), MaxTitle) }

// Label is what the owner is shown for the part name: its title when that is a sane one, else the
// name cut to MaxTitle octets; ok is false when neither may be shown (a screen shows its own
// placeholder). A title or name that is empty or holds a control or format character is never
// shown.
func (b Bundle) Label(name string) (label string, ok bool) {
	if p, held := b.Parts[name]; held && showable(p.Title) && len(p.Title) <= MaxTitle {
		return p.Title, true
	}
	if !showable(name) {
		return "", false
	}
	cut := cutText(name, MaxTitle)
	return cut, cut != ""
}

func showable(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if unicode.In(r, unicode.Cc, unicode.Cf) || r == '�' {
			return false
		}
	}
	return true
}
