// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"bytes"
	"context"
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
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/client/cli"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
	"github.com/outwright/outwright-engine/transport"
)

// lockedBuffer is a log file the daemon writes while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.buf.Bytes())
}

// decider is the owner's alert that declines while deny is set, recording every call on the alert
// it wraps.
type decider struct {
	*fake.Alert
	deny atomic.Bool
}

func (d *decider) Confirm(ctx context.Context, title, text string, report []string) (bool, error) {
	allowed, err := d.Alert.Confirm(ctx, title, text, report)
	if d.deny.Load() {
		return false, err
	}
	return allowed, err
}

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

// cliIn runs the CLI against the daemon in home, answering its exit code and what it said.
func cliIn(t *testing.T, home string, args ...string) (int, string) {
	t.Setenv("OUTWRIGHT_HOME", home)
	var out, errOut bytes.Buffer
	code := cli.Main(args, strings.NewReader(""), &out, &errOut)
	return code, out.String() + errOut.String()
}

// cliJSON runs the CLI with --json against the daemon in home: its exit code, what it printed and
// what it wrote to its standard error.
func cliJSON(t *testing.T, home string, args ...string) (int, string, string) {
	t.Helper()
	t.Setenv("OUTWRIGHT_HOME", home)
	var out, errOut bytes.Buffer
	code := cli.Main(append([]string{"--json"}, args...), strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
}

// listIDs is the message ids of a list's JSON.
func listIDs(t *testing.T, out string) []string {
	t.Helper()
	var page struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(out), &page); err != nil {
		t.Fatalf("not a list: %v\n%s", err, out)
	}
	var list []string
	for _, m := range page.Messages {
		list = append(list, m.ID)
	}
	return list
}

// idOf is the wire id of the one message a search finds.
func (d *daemonOnFakes) idOf(t *testing.T, query string) string {
	t.Helper()
	found := d.search(t, query)
	if len(found) != 1 {
		t.Fatalf("search %q found %d", query, len(found))
	}
	return found[0]
}

// search is the ids a search finds.
func (d *daemonOnFakes) search(t *testing.T, query string) []string {
	t.Helper()
	end := d.run(t, "mail.search", map[string]string{"query": query, "limit": "100"})
	var page struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &page) != nil {
		t.Fatalf("search %q: %+v", query, end)
	}
	var ids []string
	for _, m := range page.Messages {
		ids = append(ids, m.ID)
	}
	return ids
}

// A chunk count is what shows a file crossed the line in pieces: three of the transfer's pieces.
const threePieces = 3*protocol.TransferChunk - 1000

// The open daemon over fake servers, as a person and an agent use it: what a sync changed is
// broadcast, the command line walks the mail, files go through it in pieces, the owner is asked
// once for a delete and never for what cannot be composed, and a never rule holds.
func TestTheDaemonOnFakes(t *testing.T) {
	rules := &rulesOf{}
	var first, second model.AccountID
	alert := &decider{Alert: &fake.Alert{Allow: true}}
	d := newDaemonOnFakesAs(t, alert.Alert, alert, func(cfg *transport.Config, env *mailtest.Env) {
		cfg.Rules = rules
		list, err := env.Coordinator.Accounts(context.Background())
		if err != nil || len(list) != 1 {
			t.Fatalf("accounts %v, %v", list, err)
		}
		first = list[0].ID
		other := imapserver.Start(t, imapserver.Options{})
		other.AddFolder("Drafts", `\Drafts`)
		other.AddFolder("Trash", `\Trash`)
		smtp := smtpserver.Start(t, smtpserver.Options{})
		second = env.AddAccount(t, "B", imapserver.User, imapserver.Password,
			mailtest.Loopback(other.Host(), other.Port()), mailtest.Loopback(smtp.Host(), smtp.Port())).ID
	})
	d.imap.AddFolder("Drafts", `\Drafts`)
	_ = rules.SetRule(string(first), "send", "always")
	_ = rules.SetRule(string(second), "send", "always")
	d.env.Sync(t)

	if !t.Run("what a calendar or contacts sync changed is broadcast as ids, a long list cut and saying so", func(t *testing.T) {
		b := &caught{}
		e := davEvents{to: b}
		e.Calendar("a1", []model.EventID{3}, nil, []model.EventID{4, 5}, []model.CalendarID{1, 2})
		e.Calendar("", nil, []model.EventID{9}, nil, []model.CalendarID{7})
		e.Contacts("a1", nil, []model.ContactID{12}, nil)
		if len(b.events) != 3 || len(b.sticky) != 0 {
			t.Fatalf("%d broadcasts, %d kept", len(b.events), len(b.sticky))
		}
		want := []struct {
			kind    string
			payload map[string]any
		}{
			{"calendar", map[string]any{"account": "a1", "added": []any{"e3"}, "changed": []any{}, "removed": []any{"e4", "e5"},
				"calendars": []any{"k1", "k2"}}},
			{"calendar", map[string]any{"added": []any{}, "changed": []any{"e9"}, "removed": []any{}, "calendars": []any{"k7"}}},
			{"contacts", map[string]any{"account": "a1", "added": []any{}, "changed": []any{"c12"}, "removed": []any{}}},
		}
		for i, w := range want {
			var got map[string]any
			if b.events[i].Type != w.kind || json.Unmarshal(b.events[i].Payload, &got) != nil || !reflect.DeepEqual(got, w.payload) {
				t.Errorf("%d: %s %s, want %s %v", i, b.events[i].Type, b.events[i].Payload, w.kind, w.payload)
			}
		}
		long := &caught{}
		ids := make([]model.EventID, maxBroadcastIDs+1)
		for i := range ids {
			ids[i] = model.EventID(i + 1)
		}
		davEvents{to: long}.Calendar("a1", ids, nil, nil, nil)
		var got struct {
			Added []string `json:"added"`
			More  bool     `json:"more"`
		}
		if json.Unmarshal(long.events[0].Payload, &got) != nil || len(got.Added) != maxBroadcastIDs || !got.More {
			t.Errorf("%d ids, more %v", len(got.Added), got.More)
		}
	}) {
		return
	}

	if !t.Run("it answers the diagnostics export without naming an account or a server, and the journal without asking", func(t *testing.T) {
		before := len(d.alert.Calls())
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
		if !strings.Contains(text, "Accounts: 2") || !strings.Contains(text, "Version: "+Version) {
			t.Errorf("the export:\n%s", text)
		}
		if strings.Contains(text, imapserver.User) || strings.Contains(text, d.imap.Host()) {
			t.Errorf("the export names the account:\n%s", text)
		}
		if end := d.run(t, "diagnostics.journal", nil); end.Type != protocol.TypeResult {
			t.Fatalf("journal: %+v", end)
		}
		if n := len(d.alert.Calls()) - before; n != 0 {
			t.Errorf("the owner was asked %d times to read the diagnostics", n)
		}
	}) {
		return
	}

	if !t.Run("the person's walk through the command line: search, read, mark, a folder made and moved to, the Inbox whole or capped, a refusal with the command to use", func(t *testing.T) {
		home := d.home
		code, out, errOut := cliJSON(t, home, "mail", "search", `subject:"Message 3"`)
		found := listIDs(t, out)
		if code != 0 || len(found) != 1 {
			t.Fatalf("search: exit %d, %v: %s", code, found, errOut)
		}
		id := found[0]
		if code, said := cliIn(t, home, "mail", "read", id); code != 0 {
			t.Fatalf("read: exit %d: %s", code, said)
		}
		if code, said := cliIn(t, home, "mail", "mark", id, "--flag"); code != 0 {
			t.Fatalf("mark: exit %d: %s", code, said)
		}
		if code, out, errOut := cliJSON(t, home, "mail", "search", "is:flagged"); code != 0 || !slices.Equal(listIDs(t, out), []string{id}) {
			t.Fatalf("flagged: exit %d, %s %s", code, out, errOut)
		}
		if code, said := cliIn(t, home, "mail", "folders", "add", "Receipts", "--account", string(first)); code != 0 {
			t.Fatalf("folders add: exit %d: %s", code, said)
		}
		if code, said := cliIn(t, home, "mail", "move", id, "--to", "receipts"); code != 0 {
			t.Fatalf("move: exit %d: %s", code, said)
		}
		if code, out, errOut := cliJSON(t, home, "mail", "search", "folder:Receipts"); code != 0 || !slices.Equal(listIDs(t, out), []string{id}) {
			t.Fatalf("in Receipts: exit %d, %s %s", code, out, errOut)
		}
		code, capped, errOut := cliJSON(t, home, "mail", "--since", "all", "--limit", "3")
		if code != 0 || len(listIDs(t, capped)) != 3 {
			t.Fatalf("mail --limit 3: exit %d, %s %s", code, capped, errOut)
		}
		code, whole, errOut := cliJSON(t, home, "mail", "--since", "all")
		all := listIDs(t, whole)
		if code != 0 || len(all) <= 3 || len(slices.Compact(slices.Sorted(slices.Values(all)))) != len(all) {
			t.Fatalf("mail: exit %d, %v %s", code, all, errOut)
		}
		code, _, errOut = cliJSON(t, home, "mail", "move", all[0], "--to", "Trash")
		var refused struct{ Code, Use string }
		if code != 1 || json.Unmarshal([]byte(errOut), &refused) != nil || refused.Use != "mail.delete" {
			t.Fatalf("move to Trash: exit %d, %s", code, errOut)
		}
		if code, said := cliIn(t, home, "mail", "read", "m999999"); code != 1 {
			t.Fatalf("read of no message: exit %d: %s", code, said)
		}
		if code, said := cliIn(t, home, "mail", "mark", id, "--no-such-option"); code != 2 {
			t.Fatalf("an unknown option: exit %d: %s", code, said)
		}
	}) {
		return
	}

	if !t.Run("a file of several pieces comes through the command line to a file whole and goes out whole", func(t *testing.T) {
		file := noise(t, threePieces)
		d.imap.Deliver(withAttachment("Large figures", file), "INBOX")
		d.env.Sync(t)
		path := filepath.Join(t.TempDir(), "figures.bin")
		if code, said := cliIn(t, d.home, "mail", "attachment", d.idOf(t, `subject:"Large figures"`), "1", "--out", path); code != 0 {
			t.Fatalf("exit %d: %s", code, said)
		}
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, file) {
			t.Fatalf("the file holds %d octets of %d: %v", len(got), len(file), err)
		}
		if end := d.run(t, "about", nil); end.Type != protocol.TypeResult {
			t.Errorf("the daemon: %+v", end)
		}
		// And the other way: sent in pieces, it reaches the SMTP server intact.
		up := filepath.Join(t.TempDir(), "up.bin")
		if err := os.WriteFile(up, file, 0o600); err != nil {
			t.Fatal(err)
		}
		before := len(d.smtp.Received())
		if code, said := cliIn(t, d.home, "mail", "write", "--to", "eva@example.org", "--subject", "Figures", "--text", "Here.",
			"--attach", up, "--send", "--account", string(first)); code != 0 {
			t.Fatalf("exit %d: %s", code, said)
		}
		d.env.SendChanges(t)
		sent := d.smtp.Received()
		if len(sent) != before+1 {
			t.Fatalf("%d messages sent, want %d", len(sent), before+1)
		}
		if got, err := attachmentOf(sent[before].Data); err != nil || !bytes.Equal(got, file) {
			t.Fatalf("the attachment holds %d octets of %d: %v", len(got), len(file), err)
		}
	}) {
		return
	}

	if !t.Run("a write that cannot be composed asks nothing; a never rule on the account a draft leaves refuses it", func(t *testing.T) {
		before := len(d.alert.Calls())
		end := d.run(t, "mail.write", map[string]string{"to": "nobody at all", "subject": "Hi", "send": "yes"})
		if end.Code != protocol.CodeResolveFailed || len(d.alert.Calls()) != before {
			t.Fatalf("got %+v, %d alerts", end, len(d.alert.Calls())-before)
		}
		end = d.run(t, "mail.write", map[string]string{"account": string(first), "to": "bo@example.org", "subject": "Stays"})
		var kept struct {
			Draft string `json:"draft"`
		}
		if end.Type != protocol.TypeResult || json.Unmarshal(end.Payload, &kept) != nil {
			t.Fatalf("the draft: %+v", end)
		}
		_ = rules.SetRule(string(first), "send", "never")
		end = d.run(t, "mail.write", map[string]string{"kind": "draft", "id": kept.Draft, "account": string(second)})
		if end.Code != protocol.CodeRefused {
			t.Fatalf("got %+v", end)
		}
		drafts := d.search(t, "folder:drafts subject:Stays")
		if !slices.Equal(drafts, []string{kept.Draft}) {
			t.Errorf("drafts %v, want only %s", drafts, kept.Draft)
		}
		_ = rules.SetRule(string(first), "send", "always")
	}) {
		return
	}

	t.Run("mail.delete asks the owner once for the whole call: a no deletes nothing, a yes deletes every one", func(t *testing.T) {
		ids := d.search(t, "folder:inbox")
		if len(ids) < 10 {
			t.Fatalf("%d messages", len(ids))
		}
		call := strings.Join(ids, ",")
		before := len(d.alert.Calls())
		alert.deny.Store(true)
		end := d.run(t, "mail.delete", map[string]string{"ids": call})
		alert.deny.Store(false)
		if n := len(d.alert.Calls()) - before; n != 1 || end.Code != protocol.CodeDeclined || len(d.search(t, "folder:inbox")) != len(ids) {
			t.Errorf("declined: %+v, asked %d times, %d left", end, n, len(d.search(t, "folder:inbox")))
		}
		before = len(d.alert.Calls())
		end = d.run(t, "mail.delete", map[string]string{"ids": call})
		if n := len(d.alert.Calls()) - before; n != 1 || end.Type != protocol.TypeResult || len(d.search(t, "folder:inbox")) != 0 {
			t.Errorf("allowed: %+v, asked %d times, %d left", end, n, len(d.search(t, "folder:inbox")))
		}
	})
}
