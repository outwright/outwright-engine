// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/client/cli"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/protocol"
)

// noise is n random octets.
func noise(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// withAttachment is a message carrying file as its one attachment, its base64 in lines.
func withAttachment(subject string, file []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "From: bo@example.org\r\nTo: %s\r\nSubject: %s\r\nDate: Mon, 02 Nov 2026 10:00:00 +0000\r\n"+
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"b1\"\r\n\r\n"+
		"--b1\r\nContent-Type: text/plain\r\n\r\nThe figures.\r\n"+
		"--b1\r\nContent-Type: application/octet-stream; name=\"figures.bin\"\r\n"+
		"Content-Disposition: attachment; filename=\"figures.bin\"\r\nContent-Transfer-Encoding: base64\r\n\r\n",
		imapserver.User, subject)
	text := base64.StdEncoding.EncodeToString(file)
	for len(text) > 76 {
		b.WriteString(text[:76] + "\r\n")
		text = text[76:]
	}
	b.WriteString(text + "\r\n--b1--\r\n")
	return b.Bytes()
}

// cliIn runs the CLI against the daemon in home, answering its exit code and what it said.
func cliIn(t *testing.T, home string, args ...string) (int, string) {
	t.Setenv("OUTWRIGHT_HOME", home)
	var out, errOut bytes.Buffer
	code := cli.Main(args, strings.NewReader(""), &out, &errOut)
	return code, out.String() + errOut.String()
}

// A 20 MB attachment comes through the CLI to a file, whole, in pieces: no message near the
// line a connection takes, so the connection is never dropped.
func TestALargeAttachmentComesThroughTheCLI(t *testing.T) {
	file := noise(t, 20<<20)
	d := newDaemonOnFakes(t, true)
	d.imap.Deliver(withAttachment("Large figures", file), "INBOX")
	d.env.Sync(t)
	id := d.idOf(t, "subject:\"Large figures\"")
	path := filepath.Join(t.TempDir(), "figures.bin")
	if code, said := cliIn(t, d.home, "mail", "attachment", id, "1", "--out", path); code != 0 {
		t.Fatalf("exit %d: %s", code, said)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, file) {
		t.Fatalf("the file holds %d octets of %d: %v", len(got), len(file), err)
	}
	// The connection the CLI used is not the only one that lives: the test's own still answers.
	if end := d.run(t, "about", nil); end.Type != protocol.TypeResult {
		t.Errorf("the daemon: %+v", end)
	}
}

// A 20 MB file sent with mail.write through the CLI goes up in pieces and reaches the SMTP server
// intact.
func TestALargeAttachmentIsSentThroughTheCLI(t *testing.T) {
	file := noise(t, 20<<20)
	path := filepath.Join(t.TempDir(), "figures.bin")
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	d := newDaemonOnFakes(t, true)
	if code, said := cliIn(t, d.home, "mail", "write", "--to", "eva@example.org", "--subject", "Figures", "--text", "Here.",
		"--attach", path, "--send"); code != 0 {
		t.Fatalf("exit %d: %s", code, said)
	}
	d.env.SendChanges(t)
	sent := d.smtp.Received()
	if len(sent) != 1 {
		t.Fatalf("%d messages sent", len(sent))
	}
	got, err := attachmentOf(sent[0].Data)
	if err != nil || !bytes.Equal(got, file) {
		t.Fatalf("the attachment holds %d octets of %d: %v", len(got), len(file), err)
	}
}

// attachmentOf is the bytes of a message's first attachment.
func attachmentOf(message []byte) ([]byte, error) {
	m, err := mail.ReadMessage(bytes.NewReader(message))
	if err != nil {
		return nil, err
	}
	_, params, err := mime.ParseMediaType(m.Header.Get("Content-Type"))
	if err != nil {
		return nil, err
	}
	r := multipart.NewReader(m.Body, params["boundary"])
	for {
		p, err := r.NextPart()
		if err != nil {
			return nil, err
		}
		if p.FileName() == "" {
			continue
		}
		return io.ReadAll(base64.NewDecoder(base64.StdEncoding, p))
	}
}

// idOf is the wire id of the one message a search finds.
func (d *daemonOnFakes) idOf(t *testing.T, query string) string {
	t.Helper()
	end := d.run(t, "mail.search", map[string]string{"query": query})
	var page struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &page) != nil || len(page.Messages) != 1 {
		t.Fatalf("search %q: %+v", query, end)
	}
	return page.Messages[0].ID
}
