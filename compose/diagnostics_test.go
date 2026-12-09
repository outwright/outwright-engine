// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/protocol"
)

// The open daemon answers the diagnostics export, of its own accounts, naming none by address or
// server, and the journal, read without asking the owner.
func TestTheDaemonAnswersItsDiagnostics(t *testing.T) {
	d := newDaemonOnFakes(t, false)
	end := d.run(t, "diagnostics.export", nil)
	var answer struct {
		Archive string `json:"archive"`
	}
	if end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &answer) != nil {
		t.Fatalf("export: %+v", end)
	}
	data, err := base64.StdEncoding.DecodeString(answer.Archive)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "Accounts: 1") || !strings.Contains(text, "Version: "+Version) {
		t.Errorf("the export:\n%s", text)
	}
	if strings.Contains(text, imapserver.User) || strings.Contains(text, d.imap.Host()) {
		t.Errorf("the export names the account:\n%s", text)
	}
	if end := d.run(t, "diagnostics.journal", nil); end.Type != protocol.TypeResult {
		t.Fatalf("journal: %+v", end)
	}
}
