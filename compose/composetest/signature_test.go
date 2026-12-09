// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package composetest_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/outwright/outwright-engine/client"
	"github.com/outwright/outwright-engine/compose/composetest"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/protocol"
)

func signing(t *testing.T, allow bool) (*composetest.Daemon, *smtpserver.Server) {
	t.Helper()
	imap, smtp := imapserver.Start(t, imapserver.Options{}), smtpserver.Start(t, smtpserver.Options{})
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
		imap.AddFolder(folder[0], folder[1])
	}
	return composetest.Start(t, composetest.Options{IMAP: imap, SMTP: smtp, User: imapserver.User, Password: imapserver.Password,
		Allow: allow, DefaultSignature: true}), smtp
}

// sendAs sends a message through a client named name ("" none) and answers its end.
func sendAs(t *testing.T, d *composetest.Daemon, name string) protocol.Event {
	t.Helper()
	var opts []client.Option
	if name != "" {
		opts = append(opts, client.WithClientName(name))
	}
	c, err := client.Dial(context.Background(), d.Home, append(opts, client.NoStart())...)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	end, err := c.Run(context.Background(), protocol.CommandRequest{Command: "mail.write",
		Params: map[string]string{"to": "bo@example.org", "subject": "Hi", "text": "Hej", "send": "yes"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return end
}

func TestAnAgentsAndAPersonsMailCarryTheirWordings(t *testing.T) {
	for name, want := range map[string]string{protocol.ClientMCP: "Sent from Outwright for agents on macOS", "": "Sent from Outwright for macOS"} {
		d, smtp := signing(t, true)
		if end := sendAs(t, d, name); end.Type != protocol.TypeResult {
			t.Fatalf("%q: %+v", name, end)
		}
		d.Flush(t)
		sent := smtp.Received()
		if len(sent) != 1 || !bytes.Contains(sent[0].Data, []byte(want)) {
			t.Errorf("%q: sent %d, want %q", name, len(sent), want)
		}
	}
}

// The client's name chooses a signature and nothing else: an agent's send is asked as any other.
func TestTheClientNameGrantsNothing(t *testing.T) {
	d, smtp := signing(t, false)
	d.SetRule(t, "send", "ask")
	end := sendAs(t, d, protocol.ClientMCP)
	if n := len(d.Alert.Calls()); n != 1 || end.Code != protocol.CodeDeclined {
		t.Fatalf("asked %d times, end %+v", n, end)
	}
	d.Flush(t)
	if n := len(smtp.Received()); n != 0 {
		t.Fatalf("sent %d", n)
	}
}
