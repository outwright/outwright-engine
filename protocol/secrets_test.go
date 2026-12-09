// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// A long secret goes wherever it stands in a text; a short one only where it is the whole text.
func TestSecretsLeaveNoSecretInAText(t *testing.T) {
	s := Secrets{"hunter2", "e", ""}
	if got := s.Text("the password hunter2 was refused"); strings.Contains(got, "hunter2") || !strings.Contains(got, Hidden) {
		t.Errorf("long secret kept: %q", got)
	}
	if got := s.Text("e"); got != Hidden {
		t.Errorf("a short secret that is the whole text: %q", got)
	}
	if got := s.Text("every letter e"); got != "every letter e" {
		t.Errorf("a short secret inside a text changed it: %q", got)
	}
	if got := s.Text(""); got != "" {
		t.Errorf("an empty secret matched: %q", got)
	}
}

// A secret is out of JSON in both its forms, as given and as JSON escapes it, and short ones only
// as whole string values; the answer is JSON still.
func TestSecretsLeaveNoSecretInJSON(t *testing.T) {
	cases := []struct {
		secret string
		value  any
	}{
		{"hunter2", map[string]any{"error": "login hunter2 refused", "pw": "hunter2"}},
		{`pa"ss`, map[string]any{"pw": `pa"ss`}},
		{`tab	tab`, map[string]any{"pw": "tab\ttab"}},
		{`p<a>ss`, map[string]any{"pw": "p<a>ss"}},
		{`abc\`, map[string]any{"pw": `abc\`, "other": "x"}},
		{`\\\\`, map[string]any{"pw": `\\\\`}},
		{`","b`, map[string]any{"a": "x", "b": "y", "pw": `","b`}},
	}
	for _, c := range cases {
		in, err := json.Marshal(c.value)
		if err != nil {
			t.Fatal(err)
		}
		out := Secrets{c.secret}.JSON(in)
		if !json.Valid(out) {
			t.Errorf("%q: not JSON any more: %s", c.secret, out)
			continue
		}
		var back map[string]any
		if err := json.Unmarshal(out, &back); err != nil {
			t.Fatal(err)
		}
		for k, v := range back {
			if str, ok := v.(string); ok && strings.Contains(str, c.secret) {
				t.Errorf("%q: kept in %q: %q", c.secret, k, str)
			}
		}
		if back["pw"] != Hidden {
			t.Errorf("%q: pw is %v", c.secret, back["pw"])
		}
	}
	// Short: only a whole string value.
	in := []byte(`{"pw":"ab","text":"abc ab"}`)
	var back map[string]string
	if err := json.Unmarshal(Secrets{"ab"}.JSON(in), &back); err != nil {
		t.Fatal(err)
	}
	if back["pw"] != Hidden || back["text"] != "abc ab" {
		t.Errorf("short secret: %v", back)
	}
}

// An event and a question lose the secret from every text and payload; with no secrets they are
// as they were.
func TestSecretsLeaveNoSecretInAnEventOrQuestion(t *testing.T) {
	e := Event{Protocol: 1, Type: TypeError, JobID: "j1", Msg: "bad hunter2", Answer: "hunter2", Note: "n hunter2",
		Payload: json.RawMessage(`{"pw":"hunter2"}`)}
	got := Secrets{"hunter2"}.Event(e)
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("hunter2")) || got.JobID != "j1" || got.Type != TypeError {
		t.Errorf("event %s", b)
	}
	if again := Secrets(nil).Event(e); again.Msg != e.Msg || !bytes.Equal(again.Payload, e.Payload) {
		t.Errorf("no secrets changed the event: %+v", again)
	}
	q := Ask{ID: "a1", Text: "use hunter2?", Report: json.RawMessage(`["hunter2"]`)}
	gotQ := Secrets{"hunter2"}.Ask(q)
	if strings.Contains(gotQ.Text, "hunter2") || bytes.Contains(gotQ.Report, []byte("hunter2")) || gotQ.ID != "a1" {
		t.Errorf("question %+v", gotQ)
	}
	if !json.Valid(gotQ.Report) {
		t.Errorf("report not JSON: %s", gotQ.Report)
	}
	if again := Secrets(nil).Ask(q); again.Text != q.Text {
		t.Errorf("no secrets changed the question: %+v", again)
	}
}

// A secret in a JSON value, as a key or as a number (a trailing backslash, a quote, one letter,
// digits beside a NUL): what comes out is JSON, and no string in it holds a long secret.
func TestSecretsJSONHidesTrickySecrets(t *testing.T) {
	for _, c := range [][2]string{{"hunter2", "x hunter2 y"}, {`abc\`, `abc\`}, {`","b`, "y"}, {"e", "e"}, {"0000", "\x00"}} {
		checkSecretsJSON(t, c[0], c[1])
	}
}

func checkSecretsJSON(t *testing.T, secret, value string) {
	t.Helper()
	if !utf8.ValidString(secret) || !utf8.ValidString(value) {
		return
	}
	// The secret also as an object key and, where it is digits, as a number.
	keyed, err := json.Marshal(map[string]string{secret: value, "k": secret})
	if err != nil {
		return
	}
	keyedOut := Secrets{secret}.JSON(keyed)
	var keyedBack map[string]string
	if err := json.Unmarshal(keyedOut, &keyedBack); err != nil || len(keyedBack) != len(map[string]string{secret: "", "k": ""}) {
		t.Fatalf("keyed: %s %v", keyedOut, err)
	}
	for k, v := range keyedBack {
		if long(secret) && (strings.Contains(k, secret) || strings.Contains(v, secret)) {
			t.Fatalf("keyed: %s", keyedOut)
		}
	}
	if n, err := strconv.ParseUint(secret, 10, 64); err == nil {
		numbered := []byte(`{"code":` + strconv.FormatUint(n, 10) + `}`)
		if out := (Secrets{strconv.FormatUint(n, 10)}).JSON(numbered); strings.Contains(string(out), strconv.FormatUint(n, 10)) {
			t.Fatalf("numbered: %s", out)
		}
	}
	in, err := json.Marshal([]string{value, secret, "plain"})
	if err != nil {
		return
	}
	out := Secrets{secret}.JSON(in)
	if !json.Valid(out) {
		t.Fatalf("not JSON: %s", out)
	}
	var back []string
	if err := json.Unmarshal(out, &back); err != nil || len(back) != 3 {
		t.Fatalf("%v %v", back, err)
	}
	if secret != "" && back[1] != Hidden {
		t.Fatalf("the secret's own value kept: %q", back[1])
	}
	if long(secret) {
		for k, v := range back {
			if strings.Contains(v, secret) {
				t.Fatalf("kept in %d: %q", k, v)
			}
		}
	}
}

// The daemon's files are in its home.
func TestHomePaths(t *testing.T) {
	t.Setenv("OUTWRIGHT_HOME", "/tmp/ow-home")
	h, err := DefaultHome()
	if err != nil || h != "/tmp/ow-home" {
		t.Fatalf("home %q %v", h, err)
	}
	if SocketPath(h) == LockPath(h) || !strings.HasPrefix(SocketPath(h), h) || !strings.HasPrefix(LockPath(h), h) {
		t.Errorf("paths %q %q", SocketPath(h), LockPath(h))
	}
	t.Setenv("OUTWRIGHT_HOME", "")
	if h, err := DefaultHome(); err == nil && h == "" {
		t.Error("no home and no error")
	}
}

// Only a result or an error ends a job's stream.
func TestTerminal(t *testing.T) {
	for typ, want := range map[string]bool{TypeResult: true, TypeError: true, TypeProgress: false, TypeAsk: false, TypeMail: false} {
		if Terminal(Event{Type: typ}) != want {
			t.Errorf("%s: want %v", typ, want)
		}
	}
}

func TestSecretsJSONHidesASecretWrittenAsANumber(t *testing.T) {
	out := Secrets{"482913"}.JSON([]byte(`{"code":482913,"other":7}`))
	var back map[string]any
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("not JSON: %s", out)
	}
	if back["code"] != Hidden {
		t.Fatalf("the number kept: %v", back["code"])
	}
	if back["other"] != float64(7) {
		t.Fatalf("another number changed: %v", back["other"])
	}
}

func TestSecretsJSONKeepsEveryValueWhenKeysHideAlike(t *testing.T) {
	out := Secrets{"hunter2", "swordfish"}.JSON([]byte(`{"hunter2":1,"swordfish":2}`))
	var back map[string]any
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("not JSON: %s", out)
	}
	if len(back) != 2 {
		t.Fatalf("a value dropped: %s", out)
	}
	if strings.Contains(string(out), "hunter2") || strings.Contains(string(out), "swordfish") {
		t.Fatalf("a secret kept: %s", out)
	}
}
