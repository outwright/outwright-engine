// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package protocol

import (
	"encoding/json"
	"errors"
	"testing"

	acp "github.com/coder/acp-go-sdk"
)

func TestDecodeRejectsMissingProtocol(t *testing.T) {
	_, err := Decode([]byte(`{"type":"progress","job_id":"j1","note":"x"}`))
	if !errors.Is(err, ErrMissingField) {
		t.Fatalf("got %v, want ErrMissingField", err)
	}
}

func TestDecodeRejectsNewerProtocol(t *testing.T) {
	_, err := Decode([]byte(`{"protocol":2,"type":"progress","job_id":"j1"}`))
	if !errors.Is(err, ErrFutureProtocol) {
		t.Fatalf("got %v, want ErrFutureProtocol", err)
	}
}

func TestDecodeRejectsJobEventWithoutJobID(t *testing.T) {
	_, err := Decode([]byte(`{"protocol":1,"type":"result"}`))
	if !errors.Is(err, ErrMissingField) {
		t.Fatalf("got %v, want ErrMissingField", err)
	}
}

func TestDecodeAcceptsBroadcastWithoutJobID(t *testing.T) {
	e, err := Decode([]byte(`{"protocol":1,"type":"mail","payload":{"account":"a1"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !IsBroadcast(e) {
		t.Fatal("a mail event is a broadcast")
	}
}

// The calendar and contacts broadcasts are known broadcasts: a client acts on them without a job.
func TestCalendarAndContactsAreKnownBroadcasts(t *testing.T) {
	for _, kind := range []string{"calendar", "contacts"} {
		e, err := Decode([]byte(`{"protocol":1,"type":"` + kind + `","payload":{"account":"a1"}}`))
		if err != nil {
			t.Fatal(err)
		}
		if !Known(e) || !IsBroadcast(e) {
			t.Errorf("%s: known %v, broadcast %v", kind, Known(e), IsBroadcast(e))
		}
	}
}

func TestDecodeIgnoresUnknownFields(t *testing.T) {
	e, err := Decode([]byte(`{"protocol":1,"type":"result","job_id":"j1","answer":"done","shiny":42}`))
	if err != nil {
		t.Fatal(err)
	}
	if e.Answer != "done" || e.JobID != "j1" {
		t.Fatalf("decoded %+v", e)
	}
}

func TestDecodeKeepsUnknownType(t *testing.T) {
	e, err := Decode([]byte(`{"protocol":1,"type":"comet"}`))
	if err != nil {
		t.Fatalf("an unknown type decodes, the receiver ignores it: %v", err)
	}
	if Known(e) {
		t.Fatal("comet is not a known type")
	}
}

func TestEventRoundTripsUnderProtocolNames(t *testing.T) {
	e := Event{Protocol: ProtocolVersion, Type: TypeAsk, JobID: "j1", AskID: "q1", Question: "Send?", AskKind: KindConfirm, Options: []string{"ok", "cancel"}}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"protocol", "type", "job_id", "ask_id", "question", "ask_kind", "options"} {
		if _, ok := m[k]; !ok {
			t.Errorf("missing %q in %s", k, b)
		}
	}
}

func TestCommandRequestRefusesTwoBlocks(t *testing.T) {
	_, err := DecodeCommandRequest([]acp.ContentBlock{acp.TextBlock(`{"command":"about"}`), acp.TextBlock(`{}`)})
	if err == nil {
		t.Fatal("two blocks must be refused")
	}
}

func TestCommandRequestNeedsACommand(t *testing.T) {
	_, err := DecodeCommandRequest([]acp.ContentBlock{acp.TextBlock(`{"params":{}}`)})
	if err == nil {
		t.Fatal("a request without a command must be refused")
	}
}

func TestCommandRequestDecodes(t *testing.T) {
	r, err := DecodeCommandRequest([]acp.ContentBlock{acp.TextBlock(`{"command":"mail.read","params":{"id":"m1"},"cursor":"c","expect_owner":true}`)})
	if err != nil {
		t.Fatal(err)
	}
	if r.Command != "mail.read" || r.Params["id"] != "m1" || r.Cursor != "c" || !r.ExpectOwner {
		t.Fatalf("decoded %+v", r)
	}
}

func TestControlRequestIsRecognised(t *testing.T) {
	c, isControl, err := DecodeControlRequest([]acp.ContentBlock{acp.TextBlock(`{"control":"settings","settings":{"operation":"settings.get"}}`)})
	if err != nil || !isControl || c.Settings == nil || c.Settings.Operation != SettingsGet {
		t.Fatalf("got %+v %v %v", c, isControl, err)
	}
	_, isControl, err = DecodeControlRequest([]acp.ContentBlock{acp.TextBlock(`{"command":"about"}`)})
	if err != nil || isControl {
		t.Fatalf("a command is not a control: %v %v", isControl, err)
	}
	_, isControl, err = DecodeControlRequest([]acp.ContentBlock{acp.TextBlock(`{"control":"reboot"}`)})
	if err == nil || !isControl {
		t.Fatalf("an unknown control is refused: %v %v", isControl, err)
	}
}

func TestCatalogOmitsEmptyFields(t *testing.T) {
	b, err := json.Marshal(Command{Name: "about", Title: "About", Group: "Daemon", Class: ClassRead, Read: true, Available: true})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"cli_path", "summary", "params"} {
		if _, ok := m[k]; ok {
			t.Errorf("%q should be omitted when empty: %s", k, b)
		}
	}
	for _, k := range []string{"name", "class", "read", "available"} {
		if _, ok := m[k]; !ok {
			t.Errorf("%q missing: %s", k, b)
		}
	}
}

func TestCompatible(t *testing.T) {
	for _, c := range []struct {
		client, daemon string
		checkMinor     bool
		want           bool
	}{
		{"0.3.0", "0.3.0", true, true}, {"0.3.0", "0.4.1", true, true}, {"0.4.0", "0.3.9", true, false},
		{"1.0.0", "0.9.0", false, false}, {"0.4.0", "0.3.0", false, true},
		{"dev-20261118", "dev-20261119", true, true}, {"dev-20261118", "0.3.0", true, false},
		{"0.3.0", "dev-20261118", false, true},
		{"0.3.0", "nonsense", true, false}, {"v0.3.2", "0.3.0", true, true},
	} {
		if got := Compatible(c.client, c.daemon, c.checkMinor); got != c.want {
			t.Errorf("Compatible(%q, %q, %v) = %v, want %v", c.client, c.daemon, c.checkMinor, got, c.want)
		}
	}
}

func TestFailedCodeNamesTheCommand(t *testing.T) {
	if got := FailedCode("mail.send"); got != "mail.send_failed" {
		t.Fatalf("got %q", got)
	}
}

func TestStale(t *testing.T) {
	for _, c := range []struct {
		client, daemon string
		want           bool
	}{
		{"0.3.0", "0.2.9", true}, {"1.0.0", "0.9.0", true}, {"0.3.0", "0.3.0", false},
		{"0.2.0", "0.3.0", false}, {"0.9.0", "1.0.0", false},
		{"dev-20261119", "0.3.0", false}, {"0.3.0", "dev-20261119", false}, {"dev-1", "dev-2", false},
		{"0.3.0", "nonsense", true},
	} {
		if got := Stale(c.client, c.daemon); got != c.want {
			t.Errorf("Stale(%q, %q) = %v, want %v", c.client, c.daemon, got, c.want)
		}
	}
}
