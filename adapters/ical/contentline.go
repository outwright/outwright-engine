// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package ical

import (
	"bytes"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/adapters/textcodec"
)

// The content-line syntax vCard (RFC 6350) and iCalendar (RFC 5545) share: folding, parameters,
// text escapes. The input is hostile; nothing is indexed unchecked.

// countWork is a cost test's count of the steps reading takes, by loop; nil, and so nothing,
// outside one.
var countWork func(loop string, n int)

func counted(loop string, n int) {
	if countWork != nil {
		countWork(loop, n)
	}
}

// appendCounted is append(dst, src...), its bytes copied counted toward loop.
func appendCounted(loop string, dst, src []byte) []byte {
	counted(loop, len(src))
	return append(dst, src...)
}

// Parameter is a parameter of a content line: NAME=v1,v2.
type Parameter struct {
	// Name is upper-cased.
	Name   string
	Values []string
}

// Oversize is what Unfold does with a line past its cap.
type Oversize int

// The ways of handling a line past the cap.
const (
	OversizeRefuse Oversize = iota
	OversizeDrop
	OversizeKeep
)

// Unfold splits on LF (dropping a CR before it) and joins continuation lines. A line longer than
// limit is handed to oversize (nil refuses every one); false when one is refused.
func Unfold(b []byte, limit int, oversize func([]byte) Oversize) ([][]byte, bool) {
	var lines [][]byte
	var current []byte
	flush := func() bool {
		defer func() { current = nil }()
		if len(current) == 0 {
			return true
		}
		if len(current) > limit {
			decision := OversizeRefuse
			if oversize != nil {
				decision = oversize(current)
			}
			switch decision {
			case OversizeDrop:
				return true
			case OversizeKeep:
			default:
				return false
			}
		}
		lines = append(lines, current)
		return true
	}
	for len(b) > 0 {
		line, next := b, []byte(nil)
		if end := bytes.IndexByte(b, '\n'); end >= 0 {
			line, next = b[:end], b[end+1:]
		}
		if n := len(line); n > 0 && line[n-1] == '\r' {
			line = line[:n-1]
		}
		if len(line) > 0 && (line[0] == ' ' || line[0] == '\t') {
			current = appendCounted("unfold", current, line[1:])
		} else {
			if !flush() {
				return nil, false
			}
			current = appendCounted("unfold", current, line)
		}
		b = next
	}
	if !flush() {
		return nil, false
	}
	return lines, true
}

// IsNameByte reports a byte of a property or group name: letters, digits, "-" and "_".
func IsNameByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '-' || c == '_'
}

// Line is a parsed group.NAME;PARAM=v:value line; the value is still bytes and still escaped.
type Line struct {
	Group string
	// Name is upper-cased.
	Name   string
	Params []Parameter
	Value  []byte
}

// ParseLine reads group.NAME;PARAM=v,v:value; false for a line that is not a property. A bare
// parameter (vCard 2.1's TEL;CELL:) is TYPE=CELL when bareAsType, else a parameter without
// values.
func ParseLine(line []byte, bareAsType bool) (Line, bool) {
	return ParseLineWithin(line, bareAsType, MaxLineParameters)
}

// ParseLineWithin is ParseLine leaving out a line of more than maxParameters parameter values.
func ParseLineWithin(line []byte, bareAsType bool, maxParameters int) (Line, bool) {
	i := 0
	for i < len(line) && line[i] != ':' && line[i] != ';' {
		i++
	}
	counted("line", i)
	nameBytes := line[:i]
	var out Line
	if dot := bytes.LastIndexByte(nameBytes, '.'); dot >= 0 {
		group := nameBytes[:dot]
		if len(group) == 0 || !allNameBytes(group) {
			return Line{}, false
		}
		out.Group = string(group)
		nameBytes = nameBytes[dot+1:]
	}
	if len(nameBytes) == 0 || !allNameBytes(nameBytes) {
		return Line{}, false
	}
	out.Name = strings.ToUpper(string(nameBytes))
	params, ok := parseParameters(line, &i, bareAsType, maxParameters)
	if !ok || i >= len(line) || line[i] != ':' {
		return Line{}, false
	}
	out.Params = params
	out.Value = line[i+1:]
	return out, true
}

func allNameBytes(b []byte) bool {
	for _, c := range b {
		if !IsNameByte(c) {
			return false
		}
	}
	return true
}

// parseParameters reads ;NAME=v,"v" runs from i; false when a quote is left open, or past
// MaxLineParameters values.
func parseParameters(line []byte, i *int, bareAsType bool, maxParameters int) ([]Parameter, bool) {
	var params []Parameter
	count := 0
	for *i < len(line) && line[*i] == ';' {
		if count++; count > maxParameters {
			return nil, false
		}
		*i++
		start := *i
		for *i < len(line) && line[*i] != '=' && line[*i] != ';' && line[*i] != ':' {
			*i++
		}
		counted("line", 1+*i-start)
		name := strings.ToUpper(Decode(line[start:*i]))
		if *i >= len(line) || line[*i] != '=' {
			if name != "" {
				if bareAsType {
					params = append(params, Parameter{Name: "TYPE", Values: []string{name}})
				} else {
					params = append(params, Parameter{Name: name})
				}
			}
			continue
		}
		*i++
		var values []string
		for {
			v, ok := parseParameterValue(line, i)
			if !ok {
				return nil, false
			}
			values = append(values, CaretDecode(v))
			if *i < len(line) && line[*i] == ',' {
				if count++; count > maxParameters {
					return nil, false
				}
				*i++
				continue
			}
			break
		}
		if name != "" {
			params = append(params, Parameter{Name: name, Values: values})
		}
	}
	return slices.Clone(params), true
}

func parseParameterValue(line []byte, i *int) (string, bool) {
	if *i < len(line) && line[*i] == '"' {
		*i++
		start := *i
		for *i < len(line) && line[*i] != '"' {
			*i++
		}
		counted("line", 1+*i-start)
		if *i >= len(line) {
			return "", false
		}
		*i++
		return Decode(line[start : *i-1]), true
	}
	start := *i
	for *i < len(line) && line[*i] != ',' && line[*i] != ';' && line[*i] != ':' {
		*i++
	}
	counted("line", 1+*i-start)
	return Decode(line[start:*i]), true
}

// CaretDecode undoes RFC 6868: ^n newline, ^^ caret, ^' double quote.
func CaretDecode(text string) string {
	if !strings.Contains(text, "^") {
		return text
	}
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '^' || i+1 >= len(text) {
			b.WriteByte(text[i])
			continue
		}
		switch text[i+1] {
		case 'n':
			b.WriteByte('\n')
		case '^':
			b.WriteByte('^')
		case '\'':
			b.WriteByte('"')
		default:
			b.WriteByte('^')
			continue
		}
		i++
	}
	return b.String()
}

// Decode reads bytes as UTF-8, else as ISO-8859-1.
func Decode(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	return textcodec.Latin1(b)
}

// Unescape resolves TEXT escapes: \n and \N a line break, \\ \, \; \: themselves.
func Unescape(text string) string {
	if !strings.Contains(text, "\\") {
		return text
	}
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '\\' || i+1 >= len(text) {
			b.WriteByte(text[i])
			continue
		}
		switch next := text[i+1]; next {
		case 'n', 'N':
			b.WriteByte('\n')
		case '\\', ',', ';', ':':
			b.WriteByte(next)
		default:
			b.WriteByte('\\')
			continue
		}
		i++
	}
	return b.String()
}

// Clean makes every line break LF and drops NUL.
func Clean(text string) string {
	if !strings.ContainsAny(text, "\r\x00") {
		return text
	}
	var b strings.Builder
	previousWasCR := false
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '\r' {
			b.WriteByte('\n')
			previousWasCR = true
			continue
		}
		wasCR := previousWasCR
		previousWasCR = false
		if c == 0 || (c == '\n' && wasCR) {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// Escape writes text as a TEXT value: \\, \n, \, and \; escaped, line breaks made LF first.
func Escape(text string) string {
	text = Clean(text)
	if !strings.ContainsAny(text, "\\\n,;") {
		return text
	}
	return textEscaper.Replace(text)
}

// The replacers the writers share; a Replacer is safe for concurrent use.
var (
	textEscaper  = strings.NewReplacer("\\", "\\\\", "\n", "\\n", ",", "\\,", ";", "\\;")
	caretEscaper = strings.NewReplacer("^", "^^", "\n", "^n", "\"", "^'")
)

// AppendLine appends text and CRLF, folded at 75 octets on character boundaries.
func AppendLine(out []byte, text string) []byte {
	width, limit := 0, 75
	for i := 0; i < len(text); {
		_, size := utf8.DecodeRuneInString(text[i:])
		if width+size > limit {
			out = append(out, '\r', '\n', ' ')
			width, limit = 0, 74
		}
		out = append(out, text[i:i+size]...)
		width += size
		i += size
	}
	return append(out, '\r', '\n')
}

// Token keeps only name characters.
func Token(text string) string {
	return strings.Map(func(r rune) rune {
		if r < utf8.RuneSelf && IsNameByte(byte(r)) {
			return r
		}
		return -1
	}, text)
}

// ParamValue writes a parameter value: RFC 6868 caret escapes, and quotes when the value holds a
// delimiter.
func ParamValue(value string) string {
	out := Clean(value)
	if strings.ContainsAny(out, "^\n\"") {
		out = caretEscaper.Replace(out)
	}
	if strings.ContainsAny(out, ";:,") {
		return "\"" + out + "\""
	}
	return out
}

// ParamText is ;NAME=v,v for each parameter that has a usable name and a value; ;NAME for one
// without values when bareWhenEmpty.
func ParamText(params []Parameter, bareWhenEmpty bool) string {
	var b strings.Builder
	for _, p := range params {
		name := Token(p.Name)
		if name == "" {
			continue
		}
		if len(p.Values) == 0 {
			if bareWhenEmpty {
				b.WriteString(";" + name)
			}
			continue
		}
		b.WriteString(";" + name + "=")
		for i, v := range p.Values {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(ParamValue(v))
		}
	}
	return b.String()
}
