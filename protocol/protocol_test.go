// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol_test

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"

	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/protocol"
)

type step struct {
	name string
	run  func(t *testing.T)
}

// scenario runs the steps in order and stops at the first that fails.
func scenario(t *testing.T, steps ...step) {
	t.Helper()
	for _, s := range steps {
		if !t.Run(s.name, s.run) {
			return
		}
	}
}

func text(s string) []acp.ContentBlock { return []acp.ContentBlock{acp.TextBlock(s)} }

func asMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTheWireFormat(t *testing.T) {
	scenario(t,
		step{"a frame decodes only with a protocol version it speaks and a job where it needs one", func(t *testing.T) {
			for _, c := range []struct {
				frame string
				want  error
			}{
				{`{"type":"progress","job_id":"j1"}`, protocol.ErrMissingField},
				{`{"protocol":2,"type":"progress","job_id":"j1"}`, protocol.ErrFutureProtocol},
				{`{"protocol":1,"type":"result"}`, protocol.ErrMissingField},
				{`{"protocol":1}`, protocol.ErrMissingField},
				{`{"protocol":1,"type":"mail"}`, nil},
				{`{"protocol":1,"type":"comet"}`, nil},
			} {
				if _, err := protocol.Decode([]byte(c.frame)); !errors.Is(err, c.want) {
					t.Errorf("%s: got %v, want %v", c.frame, err, c.want)
				}
			}
			if _, err := protocol.Decode([]byte(`{`)); err == nil {
				t.Error("a broken frame decoded")
			}
			e, err := protocol.Decode([]byte(`{"protocol":1,"type":"result","job_id":"j1","answer":"done","shiny":42}`))
			if err != nil || e.Answer != "done" || e.JobID != "j1" {
				t.Fatalf("unknown fields are ignored: %+v %v", e, err)
			}
			if c, err := protocol.Decode([]byte(`{"protocol":1,"type":"comet"}`)); err != nil || protocol.Known(c) {
				t.Errorf("an unknown type is kept and not known: %+v %v", c, err)
			}
		}},
		step{"broadcasts belong to no job and only a result or an error ends a stream", func(t *testing.T) {
			for _, typ := range []string{protocol.TypeMail, protocol.TypeCalendar, protocol.TypeContacts, protocol.TypeJob, protocol.TypePush, protocol.TypeFault} {
				e, err := protocol.Decode([]byte(`{"protocol":1,"type":"` + typ + `"}`))
				if err != nil || !protocol.IsBroadcast(e) || !protocol.Known(e) {
					t.Errorf("%s: %+v %v", typ, e, err)
				}
			}
			for typ, want := range map[string]bool{protocol.TypeResult: true, protocol.TypeError: true, protocol.TypeProgress: false, protocol.TypeAsk: false, protocol.TypeMail: false} {
				if protocol.Terminal(protocol.Event{Type: typ}) != want {
					t.Errorf("%s: terminal should be %v", typ, want)
				}
			}
		}},
		step{"a fault broadcast needs its kind and its detail is capped", func(t *testing.T) {
			f, err := protocol.DecodeFault([]byte(`{"kind":"push.relay.refused","detail":"403"}`))
			if err != nil || f.Kind != "push.relay.refused" || f.Detail != "403" {
				t.Fatalf("fault: %+v %v", f, err)
			}
			if _, err := protocol.DecodeFault([]byte(`{"detail":"403"}`)); !errors.Is(err, protocol.ErrMissingField) {
				t.Errorf("a fault without a kind decoded: %v", err)
			}
			long, _ := json.Marshal(protocol.Fault{Kind: "k", Detail: strings.Repeat("å", protocol.MaxFaultDetail)})
			if f, err := protocol.DecodeFault(long); err != nil || len(f.Detail) > protocol.MaxFaultDetail || !utf8.ValidString(f.Detail) {
				t.Errorf("a long detail is cut at a character: %d %v", len(f.Detail), err)
			}
		}},
		step{"an event is written under the protocol's names and the catalog leaves empty fields out", func(t *testing.T) {
			m := asMap(t, protocol.Event{Protocol: protocol.ProtocolVersion, Type: protocol.TypeAsk, JobID: "j1", AskID: "q1", Question: "Send?", AskKind: protocol.KindConfirm, Options: []string{"ok"}})
			for _, k := range []string{"protocol", "type", "job_id", "ask_id", "question", "ask_kind", "options"} {
				if _, ok := m[k]; !ok {
					t.Errorf("event has no %q: %v", k, m)
				}
			}
			m = asMap(t, protocol.Command{Name: "about", Class: protocol.ClassRead, Read: true, Available: true})
			for _, k := range []string{"cli_path", "summary", "params"} {
				if _, ok := m[k]; ok {
					t.Errorf("an empty %q is written", k)
				}
			}
			for _, k := range []string{"name", "class", "read", "available"} {
				if _, ok := m[k]; !ok {
					t.Errorf("%q is left out", k)
				}
			}
		}},
		step{"a command request needs one text block that names a command", func(t *testing.T) {
			r, err := protocol.DecodeCommandRequest(text(`{"command":"mail.read","params":{"id":"m1"},"cursor":"c","expect_owner":true}`))
			if err != nil || r.Command != "mail.read" || r.Params["id"] != "m1" || r.Cursor != "c" || !r.ExpectOwner {
				t.Fatalf("%+v %v", r, err)
			}
			for name, blocks := range map[string][]acp.ContentBlock{
				"two blocks": {acp.TextBlock(`{"command":"about"}`), acp.TextBlock(`{}`)},
				"no command": text(`{"params":{}}`),
				"no block":   nil,
				"not JSON":   text(`about`),
			} {
				if _, err := protocol.DecodeCommandRequest(blocks); err == nil {
					t.Errorf("%s was accepted", name)
				}
			}
		}},
		step{"a control request is told from a command and an unknown one is refused", func(t *testing.T) {
			c, isControl, err := protocol.DecodeControlRequest(text(`{"control":"settings","settings":{"operation":"settings.get"}}`))
			if err != nil || !isControl || c.Settings.Operation != protocol.SettingsGet {
				t.Fatalf("%+v %v %v", c, isControl, err)
			}
			if _, isControl, err := protocol.DecodeControlRequest(text(`{"command":"about"}`)); isControl || err != nil {
				t.Errorf("a command: %v %v", isControl, err)
			}
			for _, bad := range []string{`{"control":"reboot"}`, `{"control":"settings"}`, `{"control":"settings","settings":{"operation":"x"}}`} {
				if _, isControl, err := protocol.DecodeControlRequest(text(bad)); !isControl || err == nil {
					t.Errorf("%s: %v %v", bad, isControl, err)
				}
			}
		}},
		step{"versions are compatible or stale by major and minor, dev builds only with dev builds", func(t *testing.T) {
			for _, c := range []struct {
				client, daemon string
				check          bool
				compatible     bool
				stale          bool
			}{
				{"0.3.0", "0.3.0", true, true, false},
				{"0.3.0", "0.4.1", true, true, false},
				{"0.4.0", "0.3.9", true, false, true},
				{"1.0.0", "0.9.0", false, false, true},
				{"0.4.0", "0.3.0", false, true, true},
				{"v0.3.2", "0.3.0", true, true, false},
				{"dev-1", "dev-2", true, true, false},
				{"dev-1", "0.3.0", true, false, false},
				{"0.3.0", "dev-1", false, true, false},
				{"0.3.0", "nonsense", true, false, true},
			} {
				if got := protocol.Compatible(c.client, c.daemon, c.check); got != c.compatible {
					t.Errorf("Compatible(%q, %q, %v) = %v", c.client, c.daemon, c.check, got)
				}
				if got := protocol.Stale(c.client, c.daemon); got != c.stale {
					t.Errorf("Stale(%q, %q) = %v", c.client, c.daemon, got)
				}
			}
			if protocol.FailedCode("mail.send") != "mail.send_failed" || !protocol.IsDev("dev-3") || protocol.IsDev("0.3.0") {
				t.Error("failed code or dev")
			}
		}},
		step{"a secret leaves a text where it is long, and as the whole text where it is short", func(t *testing.T) {
			s := protocol.Secrets{"hunter2", "e", ""}
			for in, want := range map[string]string{
				"the password hunter2 was refused": "the password " + protocol.Hidden + " was refused",
				"e":                                protocol.Hidden,
				"every letter e":                   "every letter e",
				"":                                 "",
			} {
				if got := s.Text(in); got != want {
					t.Errorf("%q became %q", in, got)
				}
			}
		}},
		step{"a secret leaves JSON as given and as JSON escapes it, and the answer is JSON still", func(t *testing.T) {
			for _, secret := range []string{"hunter2", `pa"ss`, "tab\ttab", "p<a>ss", `abc\`, `\\\\`, `","b`} {
				in, _ := json.Marshal(map[string]any{"error": "login " + secret + " refused", "pw": secret, "list": []string{secret}})
				out := protocol.Secrets{secret}.JSON(in)
				var back map[string]any
				if err := json.Unmarshal(out, &back); err != nil {
					t.Errorf("%q: not JSON: %s", secret, out)
					continue
				}
				if back["pw"] != protocol.Hidden || strings.Contains(back["error"].(string), secret) || back["list"].([]any)[0] != protocol.Hidden {
					t.Errorf("%q: kept: %s", secret, out)
				}
			}
			var back map[string]string
			short := protocol.Secrets{"ab"}.JSON([]byte(`{"pw":"ab","text":"abc ab"}`))
			if err := json.Unmarshal(short, &back); err != nil || back["pw"] != protocol.Hidden || back["text"] != "abc ab" {
				t.Errorf("a short secret hides as a whole value only: %v %v", back, err)
			}
			if got := (protocol.Secrets{"abcd"}).JSON([]byte(`not json abcd`)); strings.Contains(string(got), "abcd") {
				t.Errorf("text that is no JSON kept it: %s", got)
			}
		}},
		step{"a secret is hidden as a key and as a number, and no value is dropped when keys hide alike", func(t *testing.T) {
			var back map[string]any
			num := protocol.Secrets{"482913"}.JSON([]byte(`{"code":482913,"other":7}`))
			if err := json.Unmarshal(num, &back); err != nil || back["code"] != protocol.Hidden || back["other"] != float64(7) {
				t.Errorf("number: %v %v", back, err)
			}
			out := protocol.Secrets{"hunter2", "swordfish"}.JSON([]byte(`{"hunter2":1,"swordfish":2}`))
			back = nil
			if err := json.Unmarshal(out, &back); err != nil || len(back) != 2 || strings.Contains(string(out), "hunter2") || strings.Contains(string(out), "swordfish") {
				t.Errorf("keys: %s %v", out, err)
			}
			deep := strings.Repeat("[", 200) + `"hunter2"` + strings.Repeat("]", 200)
			if out := (protocol.Secrets{"hunter2"}).JSON([]byte(deep)); strings.Contains(string(out), "hunter2") {
				t.Error("a deep value kept the secret")
			}
		}},
		step{"an event and a question lose the secret from every text and payload", func(t *testing.T) {
			e := protocol.Event{Protocol: 1, Type: protocol.TypeError, JobID: "j1", Msg: "bad hunter2", Answer: "hunter2", Note: "n hunter2", Payload: json.RawMessage(`{"pw":"hunter2"}`)}
			got := protocol.Secrets{"hunter2"}.Event(e)
			if b, _ := json.Marshal(got); strings.Contains(string(b), "hunter2") || got.JobID != "j1" || got.Type != protocol.TypeError {
				t.Errorf("event %s", b)
			}
			q := protocol.Ask{ID: "a1", Text: "use hunter2?", Report: json.RawMessage(`["hunter2"]`)}
			gq := protocol.Secrets{"hunter2"}.Ask(q)
			if strings.Contains(gq.Text, "hunter2") || strings.Contains(string(gq.Report), "hunter2") || gq.ID != "a1" || !json.Valid(gq.Report) {
				t.Errorf("question %+v", gq)
			}
			if protocol.Secrets(nil).Event(e).Msg != e.Msg || protocol.Secrets(nil).Ask(q).Text != q.Text {
				t.Error("no secrets changed something")
			}
		}},
		step{"the daemon's files are in its home, and the terminal text is one safe line", func(t *testing.T) {
			t.Setenv("OUTWRIGHT_HOME", "/tmp/ow-home")
			h, err := protocol.DefaultHome()
			if err != nil || h != "/tmp/ow-home" || filepath.Dir(protocol.SocketPath(h)) != h || filepath.Dir(protocol.LockPath(h)) != h || protocol.SocketPath(h) == protocol.LockPath(h) {
				t.Errorf("%q %v", h, err)
			}
			t.Setenv("OUTWRIGHT_HOME", "")
			if own, err := protocol.OwnersHome(); err == nil {
				if h, err := protocol.DefaultHome(); err != nil || h != own || filepath.Base(own) != "Outwright" {
					t.Errorf("default home %q %v", h, err)
				}
			}
			for _, r := range []rune{0, '\n', '\t', 0x1b, 0x7f, 0x85, 0x2028, 0x2029, 0x200e, 0x200f, 0x202a, 0x202e, 0x2066, 0x2069} {
				if !protocol.UnsafeToShow(r) {
					t.Errorf("U+%04X is shown", r)
				}
			}
			for _, r := range []rune{'a', ' ', 'ö', '…', 0x200d, 'א'} {
				if protocol.UnsafeToShow(r) {
					t.Errorf("U+%04X is removed", r)
				}
			}
			if got := protocol.OneLine("  a\nb‮c\xffd\t "); got != "a b c�d" {
				t.Errorf("one line: %q", got)
			}
		}},
		step{"a time is said in the zone given, with the year only when it is not this year's", func(t *testing.T) {
			sthlm, err := time.LoadLocation("Europe/Stockholm")
			if err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 11, 24, 15, 0, 0, 0, sthlm)
			start := time.Date(2026, 11, 27, 11, 0, 0, 0, time.UTC)
			if got := protocol.Span(start, start.Add(time.Hour), false, now, sthlm); got != "Fri 27 Nov 12:00–13:00" {
				t.Errorf("span: %q", got)
			}
			if got := protocol.Moment(start.AddDate(1, 0, 0), now, sthlm); !strings.Contains(got, "2027") {
				t.Errorf("moment of next year: %q", got)
			}
			night := protocol.Span(time.Date(2026, 11, 27, 22, 0, 0, 0, sthlm), time.Date(2026, 11, 28, 2, 0, 0, 0, sthlm), false, now, sthlm)
			if !strings.Contains(night, "27") || !strings.Contains(night, "28") {
				t.Errorf("over midnight: %q", night)
			}
			d := time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)
			if got := protocol.Span(d, d, true, now, sthlm); got != "Fri 27 Nov" {
				t.Errorf("all day: %q", got)
			}
			if got := protocol.Span(d, d.AddDate(0, 0, 2), true, now, sthlm); got != "Fri 27 Nov – Sun 29 Nov" {
				t.Errorf("all days: %q", got)
			}
		}},
		step{"the protocol document lists the open build's commands with their classes", func(t *testing.T) {
			doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "architecture", "protocol.md"))
			if errors.Is(err, fs.ErrNotExist) {
				t.Skip("the protocol document is not here")
			}
			if err != nil {
				t.Fatal(err)
			}
			rows := map[string]string{} // command -> class, "" outside the open build
			inTable, full := false, false
			for line := range strings.Lines(string(doc)) {
				line = strings.TrimSpace(line)
				switch {
				case strings.HasPrefix(line, "#"):
					full, inTable = strings.Contains(line, "(the full build"), false
				case !strings.HasPrefix(line, "|"):
					inTable = false
				default:
					cells := strings.Split(strings.Trim(line, "|"), "|")
					for i := range cells {
						cells[i] = strings.TrimSpace(cells[i])
					}
					if len(cells) >= 2 && cells[0] == "Command" && cells[1] == "Class" {
						inTable = true
					} else if name, ok := strings.CutPrefix(cells[0], "`"); ok && inTable && len(cells) >= 2 {
						class, _, _ := strings.Cut(cells[1], ",")
						if full {
							class = ""
						}
						rows[strings.TrimSuffix(name, "`")] = strings.TrimSpace(class)
					}
				}
			}
			cat := compose.Registry("", "open", nil, nil, nil, nil, nil, nil).Catalog("open")
			listed := map[string]bool{}
			for _, c := range cat.Commands {
				listed[c.Name] = true
				if class, ok := rows[c.Name]; !ok || class != string(c.Class) {
					t.Errorf("%s: the catalog says %s, the document %q (listed %v)", c.Name, c.Class, class, ok)
				}
			}
			for name, class := range rows {
				if class != "" && !listed[name] {
					t.Errorf("%s is in the document and not in the open catalog", name)
				}
			}
		}},
	)
}
