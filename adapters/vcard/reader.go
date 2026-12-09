// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"bytes"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/ical"
)

// photoLineBytes is how long an unfolded PHOTO line may be: a photo at the cap, base64 encoded.
const photoLineBytes = MaxPhotoBytes/3*4 + 4096

// Read reads the cards of one resource.
func Read(data []byte) ([]Card, error) {
	if len(data) > MaxBytes {
		return nil, ErrTooLarge
	}
	lines, ok := ical.Unfold(data, MaxLineBytes, func(line []byte) ical.Oversize {
		if !isImage(line) {
			return ical.OversizeRefuse
		}
		if len(line) > photoLineBytes {
			return ical.OversizeDrop
		}
		return ical.OversizeKeep
	})
	if !ok {
		return nil, ErrTooLarge
	}
	var a assembler
	for _, line := range lines {
		parsed, ok := ical.ParseLine(line, true)
		if !ok {
			continue
		}
		if err := a.accept(property(parsed)); err != nil {
			return nil, err
		}
	}
	return a.finish()
}

// assembler collects properties between BEGIN:VCARD and END:VCARD.
type assembler struct {
	cards   []Card
	current []Property
	open    bool
	version string
}

func (a *assembler) accept(p Property) error {
	value := strings.ToUpper(p.Value)
	switch {
	case p.Name == "BEGIN" && value == "VCARD":
		if a.open {
			return ErrMalformed
		}
		a.open, a.current, a.version = true, nil, "3.0"
	case p.Name == "END" && value == "VCARD":
		if !a.open {
			return ErrMalformed
		}
		if len(a.cards) >= MaxCards {
			return ErrTooLarge
		}
		a.cards = append(a.cards, Card{Version: a.version, Properties: a.current})
		a.open, a.current = false, nil
	case p.Name == "BEGIN" || p.Name == "END":
	default:
		if !a.open {
			return nil
		}
		if p.Name == "VERSION" {
			a.version = "3.0"
			if strings.HasPrefix(p.Value, "4") {
				a.version = "4.0"
			}
			return nil
		}
		if len(a.current) >= MaxProperties {
			return ErrTooLarge
		}
		a.current = append(a.current, p)
	}
	return nil
}

func (a *assembler) finish() ([]Card, error) {
	if a.open || len(a.cards) == 0 {
		return nil, ErrMalformed
	}
	return a.cards, nil
}

func isImage(line []byte) bool {
	head := append(slices.Clone(line[:min(len(line), 128)]), ':')
	p, ok := ical.ParseLine(head, true)
	return ok && (p.Name == "PHOTO" || p.Name == "LOGO")
}

func property(line ical.Line) Property {
	params := namedParams(line.Params)
	return Property{Group: line.Group, Name: line.Name, Params: decodedParams(params),
		Value: decodeValue(line.Name, params, line.Value)}
}

// namedParams is the parameters by the names the writer gives them (name characters only), and
// none without one, so a card written back reads the same.
func namedParams(params []ical.Parameter) []ical.Parameter {
	var out []ical.Parameter
	for _, p := range params {
		if name := ical.Token(p.Name); name != "" {
			out = append(out, ical.Parameter{Name: name, Values: p.Values})
		}
	}
	return out
}

// decodedParams drops the parameters that described the value's encoding, since the value is
// stored decoded.
func decodedParams(params []ical.Parameter) []ical.Parameter {
	var out []ical.Parameter
	for _, p := range params {
		switch p.Name {
		case "CHARSET":
			continue
		case "ENCODING":
			kept := slices.DeleteFunc(slices.Clone(p.Values), func(v string) bool { return paramWord(v) == "QUOTED-PRINTABLE" })
			if len(kept) == 0 {
				continue
			}
			p = ical.Parameter{Name: p.Name, Values: kept}
		}
		out = append(out, p)
	}
	return out
}

// paramValues is the values of every parameter called name, as paramWord reads them.
func paramValues(params []ical.Parameter, name string) []string {
	var out []string
	for _, p := range params {
		if p.Name == name {
			for _, v := range p.Values {
				out = append(out, paramWord(v))
			}
		}
	}
	return out
}

// paramWord is a parameter value upper-cased and as the writer cleans it (NUL dropped), so a
// card written back reads with the same encoding.
func paramWord(v string) string { return strings.ToUpper(ical.Clean(v)) }

func decodeValue(name string, params []ical.Parameter, raw []byte) string {
	encodings := paramValues(params, "ENCODING")
	quotedPrintable := slices.Contains(encodings, "QUOTED-PRINTABLE")
	binary := slices.Contains(encodings, "B") || slices.Contains(encodings, "BASE64")
	utf8Only := !slices.ContainsFunc(paramValues(params, "CHARSET"), func(v string) bool { return v != "UTF-8" && v != "UTF8" })
	var b []byte
	if quotedPrintable {
		b = decodeQuotedPrintable(raw)
	} else {
		b = bytes.ReplaceAll(raw, []byte{0}, nil)
	}
	decoded := ical.Latin1(b)
	if utf8Only {
		decoded = ical.Decode(b)
	}
	if binary || keepsFileForm(name) {
		return decoded
	}
	return ical.Unescape(decoded)
}

func hexValue(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	}
	return 0, false
}

func decodeQuotedPrintable(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); {
		c := b[i]
		if c == '=' {
			if i+2 < len(b) {
				high, ok1 := hexValue(b[i+1])
				low, ok2 := hexValue(b[i+2])
				if ok1 && ok2 {
					out = append(out, high<<4|low)
					i += 3
					continue
				}
			}
			i++
			continue
		}
		if c != 0 {
			out = append(out, c)
		}
		i++
	}
	return out
}
