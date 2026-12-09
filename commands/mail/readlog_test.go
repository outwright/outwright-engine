// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"testing"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
)

// logFields is a command's log pairs by key.
func logFields(t *testing.T, pairs []any) map[string]any {
	t.Helper()
	if len(pairs)%2 != 0 {
		t.Fatalf("log pairs %v", pairs)
	}
	out := map[string]any{}
	for i := 0; i < len(pairs); i += 2 {
		key, ok := pairs[i].(string)
		if !ok {
			t.Fatalf("a key that is no string in %v", pairs)
		}
		out[key] = pairs[i+1]
	}
	return out
}

// mail.read's log line names the message's account (its id) and where the body came from: the
// server the first time, with how long that took, and held here after.
func TestAReadsLogNamesTheAccountAndWhereTheBodyCameFrom(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Lunch", body: "Shall we?"})
	f.connect()
	id := f.idOf("Lunch")

	_, first := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": id}, "")
	got := logFields(t, first.Log)
	if got["account"] != string(f.account.ID) || got["body"] != "fetched" {
		t.Fatalf("the first read's log %v", got)
	}
	if ms, ok := got["fetch_ms"].(int64); !ok || ms < 0 {
		t.Errorf("the fetch's time %v", got["fetch_ms"])
	}
	if ms, ok := got["wait_ms"].(int64); !ok || ms < 0 {
		t.Errorf("the wait for a connection %v", got["wait_ms"])
	}

	_, again := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": id}, "")
	got = logFields(t, again.Log)
	if got["account"] != string(f.account.ID) || got["body"] != "held" {
		t.Fatalf("a held message's read log %v", got)
	}
	if _, ok := got["fetch_ms"]; ok {
		t.Errorf("a held body has a fetch time: %v", got)
	}
	if _, ok := got["wait_ms"]; ok {
		t.Errorf("a held body has a wait: %v", got)
	}
	for key, v := range got {
		if s, ok := v.(string); ok && (s == "Lunch" || s == "Shall we?") {
			t.Errorf("%s logs the message's text", key)
		}
	}
}
