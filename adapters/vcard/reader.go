// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package vcard

import (
	"bytes"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/adapters/textcodec"
)

// photoLineBytes is how long an unfolded PHOTO line may be: a photo at the cap, base64 encoded.
func photoLineBytes(limits Limits) int { return limits.MaxPhotoBytes/3*4 + 4096 }

// Read reads the cards of one resource.
func Read(data []byte) ([]Card, error) { return ReadWith(data, DefaultLimits()) }

// ReadWith reads the cards of one resource within limits.
func ReadWith(data []byte, limits Limits) ([]Card, error) {
	if len(data) > limits.MaxBytes {
		return nil, ErrTooLarge
	}
	lines, ok := ical.Unfold(data, limits.MaxLineBytes, func(line []byte) ical.Oversize {
		if !isImage(line) {
			return ical.OversizeRefuse
		}
		if len(line) > photoLineBytes(limits) {
			return ical.OversizeDrop
		}
		return ical.OversizeKeep
	})
	if !ok {
		return nil, ErrTooLarge
	}
	lines, ok = joinSoftBreaks(lines, limits.MaxLineBytes)
	if !ok {
		return nil, ErrTooLarge
	}
	a := assembler{limits: limits}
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

// joinSoftBreaks joins a quoted-printable value broken by vCard 2.1's soft break, an = at the
// line's end, with the line after it; false when a joined line passes the cap.
func joinSoftBreaks(lines [][]byte, maxLine int) ([][]byte, bool) {
	out := make([][]byte, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if !bytes.HasSuffix(line, []byte{'='}) || !isQuotedPrintable(line) {
			out = append(out, line)
			continue
		}
		joined := slices.Clone(line)
		for bytes.HasSuffix(joined, []byte{'='}) && i+1 < len(lines) {
			i++
			joined = append(joined[:len(joined)-1], lines[i]...)
			if len(joined) > maxLine {
				return nil, false
			}
		}
		out = append(out, joined)
	}
	return out, true
}

func isQuotedPrintable(line []byte) bool {
	parsed, ok := ical.ParseLine(line, true)
	return ok && slices.Contains(paramValues(namedParams(parsed.Params), "ENCODING"), "QUOTED-PRINTABLE")
}

// assembler collects properties between BEGIN:VCARD and END:VCARD.
type assembler struct {
	cards   []Card
	current []Property
	open    bool
	version string
	limits  Limits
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
		if len(a.cards) >= a.limits.MaxCards {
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
		if len(a.current) >= a.limits.MaxProperties {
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
	b := bytes.ReplaceAll(raw, []byte{0}, nil)
	if quotedPrintable {
		b = textcodec.QuotedPrintable(b, false)
	}
	decoded := textcodec.Latin1(b)
	if utf8Only {
		decoded = ical.Decode(b)
	}
	if binary || keepsFileForm(name) {
		return decoded
	}
	return ical.Unescape(decoded)
}
