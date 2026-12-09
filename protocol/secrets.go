// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Hidden takes the place of a secret wherever an answer would carry it.
const Hidden = "[secret]"

// minSecretInText is the shortest secret hidden inside a longer text. A shorter one ("e") is
// hidden only where it is a whole value: hidden in every word, it would wreck the answer while
// the daemon never puts a secret in a text anyway.
const minSecretInText = 4

// Secrets are the values of a request's secret params, which nothing answered may show.
type Secrets []string

// forms is a secret as given and as JSON writes it inside a string.
func forms(v string) []string {
	out := []string{v}
	if b, err := json.Marshal(v); err == nil && len(b) >= 2 {
		if quoted := string(b[1 : len(b)-1]); quoted != v {
			out = append(out, quoted)
		}
	}
	return out
}

func long(v string) bool { return utf8.RuneCountInString(v) >= minSecretInText }

// Text is a text with the secrets out of it: a long one wherever it is, a short one where it
// is the whole text.
func (s Secrets) Text(text string) string {
	for _, v := range s {
		switch {
		case v == "":
		case long(v):
			for _, f := range forms(v) {
				text = strings.ReplaceAll(text, f, Hidden)
			}
		case text == v:
			return Hidden
		}
	}
	return text
}

// JSON is JSON text with the secrets out of it: a long one wherever it is in a string, a short
// one where it is a whole string. The strings are scrubbed as decoded, so a secret JSON escapes
// (a quote, a backslash) is found and the answer is JSON still. Text that is not JSON is
// scrubbed as text.
func (s Secrets) JSON(b []byte) []byte {
	if !s.any() {
		return b
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil || d.More() {
		return []byte(s.Text(string(b)))
	}
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	if err := e.Encode(s.value(v, 0)); err != nil {
		return []byte(s.Text(string(b)))
	}
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}

// maxSecretDepth bounds the walk of a JSON value; deeper than this is hidden whole.
const maxSecretDepth = 64

// value is a decoded JSON value with the secrets out of its strings, keys and numbers: a number
// that holds a secret (a code of digits) becomes the hidden text, and keys that hide alike stay
// apart, so no value is dropped.
func (s Secrets) value(v any, depth int) any {
	if depth > maxSecretDepth {
		return Hidden
	}
	switch v := v.(type) {
	case string:
		return s.Text(v)
	case json.Number:
		if s.Text(string(v)) != string(v) {
			return Hidden
		}
		return v
	case []any:
		for i := range v {
			v[i] = s.value(v[i], depth+1)
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, x := range v {
			key := s.Text(k)
			for n := 2; ; n++ {
				if _, taken := out[key]; !taken {
					break
				}
				key = s.Text(k) + " " + strconv.Itoa(n)
			}
			out[key] = s.value(x, depth+1)
		}
		return out
	}
	return v
}

// any is whether there is a secret to take out.
func (s Secrets) any() bool {
	for _, v := range s {
		if v != "" {
			return true
		}
	}
	return false
}

// Event is an event with the secrets out of its text and payload.
func (s Secrets) Event(e Event) Event {
	if len(s) == 0 {
		return e
	}
	e.Msg, e.Answer, e.Note = s.Text(e.Msg), s.Text(e.Answer), s.Text(e.Note)
	if len(e.Payload) > 0 {
		e.Payload = s.JSON(e.Payload)
	}
	return e
}

// Ask is a question with the secrets out of its text and report.
func (s Secrets) Ask(q Ask) Ask {
	if len(s) == 0 {
		return q
	}
	q.Text = s.Text(q.Text)
	if len(q.Report) > 0 {
		q.Report = s.JSON(q.Report)
	}
	return q
}
