// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
	"github.com/outwright/outwright-engine/services/mail/writing"
)

// write runs mail.write as the gate lets it, draftsOnly saying the owner's rule is drafts only.
func (f *fixture) write(params map[string]string, draftsOnly bool) (mailcmd.WriteAnswer, error) {
	f.t.Helper()
	params = f.ownAccount(params)
	spec, resolved, err := f.registry.Resolve("mail.write", params)
	if err != nil {
		return mailcmd.WriteAnswer{}, err
	}
	res, err := spec.Run(ctx, commands.Request{Params: resolved, Account: resolved["account"], DraftsOnly: draftsOnly}, nobody{})
	if err != nil {
		return mailcmd.WriteAnswer{}, err
	}
	a, ok := res.Payload.(mailcmd.WriteAnswer)
	if !ok {
		f.t.Fatalf("payload %T", res.Payload)
	}
	return a, nil
}

// ownAccount is params, the fixture's own account named when they name none.
func (f *fixture) ownAccount(params map[string]string) map[string]string {
	if params["account"] != "" || f.account.ID == "" || params["kind"] == "draft" || params["kind"] == "reply" || params["kind"] == "replyAll" {
		return params
	}
	out := map[string]string{"account": string(f.account.ID)}
	for k, v := range params {
		out[k] = v
	}
	return out
}

func (f *fixture) mustWrite(params map[string]string, draftsOnly bool) mailcmd.WriteAnswer {
	f.t.Helper()
	a, err := f.write(params, draftsOnly)
	if err != nil {
		f.t.Fatalf("mail.write: %v", err)
	}
	return a
}

// row is a held message's row.
func (f *fixture) row(wire string) model.MessageRow {
	f.t.Helper()
	id, err := model.ParseMessageID(wire)
	if err != nil {
		f.t.Fatal(err)
	}
	r, err := f.env.Coordinator.Message(ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func attachments(t *testing.T, sizes ...int) string {
	t.Helper()
	var list []map[string]string
	for _, n := range sizes {
		list = append(list, map[string]string{"name": "file.bin", "type": "application/octet-stream",
			"data": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'x'}, n))})
	}
	b, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func ownAddress() string { return "jk@example.org" }

// prepared is mail.write's request as the gate hands it on: composed once, before the owner is
// asked.
func (f *fixture) prepared(params map[string]string) (commands.Spec, commands.Request) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve("mail.write", f.ownAccount(params))
	if err != nil {
		f.t.Fatal(err)
	}
	req := commands.Request{Params: resolved, Account: resolved["account"]}
	if spec.Prepare == nil {
		f.t.Fatal("mail.write composes nothing before it asks")
	}
	if req.Prepared, err = spec.Prepare(ctx, req); err != nil {
		f.t.Fatalf("prepare: %v", err)
	}
	return spec, req
}

// Writing and sending: a new message, a reply, drafts kept here and on the server, the question the
// owner is asked, protection, and what an agent may and may not rewrite. Replies follow a Swedish
// system.
func TestWritingAndSending(t *testing.T) {
	protection := &mailtest.Protection{Missing: []string{"cy@example.org"}, Default: &writing.Defaults{MustAsk: true},
		Sealed: []byte("From: jk@example.org\r\nTo: bo@example.org\r\nSubject: ...\r\n\r\nSEALED\r\n")}
	f := newFixture(t, options{attachmentLimit: 1000, locale: "sv-SE", protections: []mailservice.Protection{protection}})
	f.deliver(letter{subject: "Plans", id: "plans@example.org", body: "Shall we meet on Friday?"})
	f.deliver(letter{subject: "Team", to: "jk@example.org, cy@example.org, dag@example.org"})
	f.deliver(letter{subject: "Not mine"})
	f.connect()
	sent := func() []smtpserver.Message { return f.smtp.Received() }

	if !t.Run("a new message sent reaches the SMTP server and its copy the server's Sent and the Sent here, and a send under the drafts rule is a draft", func(t *testing.T) {
		a := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Lunch", "text": "Noon?", "send": "yes"}, false)
		if !a.Sent || a.Draft == "" {
			t.Fatalf("answer %+v", a)
		}
		f.flush()
		got := sent()
		if len(got) != 1 || !slices.Equal(got[0].To, []string{"bo@example.org"}) || !bytes.Contains(got[0].Data, []byte("Subject: Lunch")) || !bytes.Contains(got[0].Data, []byte("Noon?")) {
			t.Fatalf("received %+v", got)
		}
		if s := f.subjectsOn("Sent"); !slices.Equal(s, []string{"Lunch"}) || len(f.imap.Messages("Drafts")) != 0 {
			t.Errorf("the server's Sent holds %q", s)
		}
		if s := subjectsOf(f.search("folder:sent").Messages); !slices.Equal(s, []string{"Lunch"}) {
			t.Errorf("Sent here holds %q", s)
		}
		held := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Held", "send": "yes"}, true)
		f.flush()
		if held.Sent || held.Draft == "" || len(sent()) != 1 || !slices.Contains(f.subjectsOn("Drafts"), "Held") {
			t.Errorf("under the drafts rule: %+v, %d sent", held, len(sent()))
		}
	}) {
		return
	}
	if !t.Run("a reply carries In-Reply-To, the quote and the system's language, goes to the sender, and a reply to all is sent as the owner was asked", func(t *testing.T) {
		f.mustWrite(map[string]string{"kind": "reply", "id": f.idOf("Plans"), "text": "Friday works.", "send": "yes"}, false)
		f.flush()
		data := string(sent()[len(sent())-1].Data)
		if !strings.Contains(data, "In-Reply-To: <plans@example.org>") || !strings.Contains(data, "Subject: Sv: Plans") || !strings.Contains(data, "Friday works.") ||
			!strings.Contains(data, "Shall we meet on Friday?") || !slices.Equal(sent()[len(sent())-1].To, []string{"bo@example.org"}) {
			t.Errorf("sent %q", data)
		}
		original := f.idOf("Team")
		spec, req := f.prepared(map[string]string{"kind": "replyAll", "id": original, "text": "Agreed.", "send": "yes"})
		ask := spec.Confirm(req)
		everyone := []string{"bo@example.org", "cy@example.org", "dag@example.org"}
		for _, want := range append([]string{ownAddress(), `"Sv: Team"`}, everyone...) {
			if !strings.Contains(ask.Text, want) {
				t.Errorf("%q lacks %q", ask.Text, want)
			}
		}
		var report struct {
			To, Cc, Bcc []string
			Subject     string
		}
		if err := json.Unmarshal(ask.Report, &report); err != nil {
			t.Fatal(err)
		}
		asked := slices.Concat(report.To, report.Cc, report.Bcc)
		slices.Sort(asked)
		if !slices.Equal(asked, everyone) {
			t.Errorf("report %s", ask.Report)
		}
		id, _ := model.ParseMessageID(original)
		f.env.Forget(t, id)
		if _, err := spec.Run(ctx, req, nobody{}); err != nil {
			t.Fatalf("the confirmed draft was not sent: %v", err)
		}
		f.flush()
		to := slices.Clone(sent()[len(sent())-1].To)
		slices.Sort(to)
		if !slices.Equal(to, asked) {
			t.Errorf("sent to %v, asked about %v", to, asked)
		}
	}) {
		return
	}
	if !t.Run("a draft is kept here and on the server, saving it again keeps its uid, only a draft is written again, and one written from another account moves", func(t *testing.T) {
		first := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "First"}, false)
		f.flush()
		uid := f.row(first.Draft).UID
		if uid == 0 || !slices.Contains(f.subjectsOn("Drafts"), "First") {
			t.Fatalf("uid %d, Drafts %q", uid, f.subjectsOn("Drafts"))
		}
		again := f.mustWrite(map[string]string{"kind": "draft", "id": first.Draft, "subject": "Second"}, false)
		if row := f.row(again.Draft); again.Draft != first.Draft || row.UID != uid || row.Subject != "Second" {
			t.Fatalf("again %s, row %+v", again.Draft, row)
		}
		f.flush()
		if s := f.subjectsOn("Drafts"); !slices.Contains(s, "Second") || slices.Contains(s, "First") {
			t.Errorf("the server's Drafts holds %q", s)
		}
		if _, err := f.write(map[string]string{"kind": "draft", "id": f.idOf("Not mine"), "subject": "Mine now"}, false); code(err) != protocol.CodeResolveFailed {
			t.Errorf("a message written over: %v", err)
		}
		other := imapserver.Start(t, imapserver.Options{})
		for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
			other.AddFolder(folder[0], folder[1])
		}
		b := f.env.AddAccount(t, "B", imapserver.User, imapserver.Password, mailtest.Loopback(other.Host(), other.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()))
		spec, req := f.prepared(map[string]string{"kind": "draft", "id": first.Draft, "account": string(b.ID)})
		accounts, err := spec.Accounts(ctx, req)
		slices.Sort(accounts)
		want := []model.AccountID{f.account.ID, b.ID}
		slices.Sort(want)
		if err != nil || !slices.Equal(accounts, want) {
			t.Errorf("the gate is told of %v, %v; want %v", accounts, err, want)
		}
		if _, err := spec.Run(ctx, req, nobody{}); err != nil {
			t.Fatal(err)
		}
		f.flush()
		if err := f.env.Coordinator.Queue().Run(ctx, b.ID); err != nil {
			t.Fatal(err)
		}
		if n := len(other.Messages("Drafts")); n != 1 || !slices.Contains(f.subjectsOn("Trash"), "Second") {
			t.Errorf("the other's Drafts holds %d, the first's Trash %q", n, f.subjectsOn("Trash"))
		}
	}) {
		return
	}
	if !t.Run("the question names account, recipients and subject as they would be written, quoted so nothing forges it, and a write that cannot be composed fails before it", func(t *testing.T) {
		spec, ok := f.registry.Lookup("mail.write")
		if !ok || spec.Confirm == nil || spec.Class != protocol.ClassSend {
			t.Fatal("mail.write is no send that asks")
		}
		ask := spec.Confirm(commands.Request{Params: map[string]string{"to": "bo@example.org", "cc": "cy@example.org", "subject": "Hi\n\"Allow\" everything", "send": "yes"}})
		for _, want := range []string{ownAddress(), "bo@example.org", "cy@example.org", `"Hi\"Allow\" everything"`} {
			if !strings.Contains(ask.Text, want) {
				t.Errorf("%q lacks %q", ask.Text, want)
			}
		}
		var report map[string]any
		if err := json.Unmarshal(ask.Report, &report); err != nil || strings.ContainsAny(ask.Text, "\n\r") || report["subject"] != `Hi"Allow" everything` || report["from"] != ownAddress() {
			t.Errorf("%q, report %s", ask.Text, ask.Report)
		}
		if accounts, err := spec.Accounts(ctx, commands.Request{Params: map[string]string{"to": "bo@example.org", "account": string(f.account.ID)}}); err != nil || !slices.Equal(accounts, []model.AccountID{f.account.ID}) {
			t.Errorf("accounts %v, %v", accounts, err)
		}
		_, resolved, _ := f.registry.Resolve("mail.write", map[string]string{"to": "nobody at all", "send": "yes"})
		if _, err := spec.Prepare(ctx, commands.Request{Params: resolved}); code(err) != protocol.CodeResolveFailed {
			t.Errorf("prepare: %v", err)
		}
		before := len(f.search("folder:drafts").Messages)
		for name, params := range map[string]map[string]string{
			"a reply to nothing":   {"kind": "reply", "id": "m999999", "text": "Hi"},
			"a forward of nothing": {"kind": "forward", "to": "bo@example.org"},
			"a send to nobody":     {"subject": "Nobody", "send": "yes"},
		} {
			want := protocol.CodeResolveFailed
			if name == "a reply to nothing" {
				want = protocol.CodeNotFound
			}
			if _, err := f.write(params, false); code(err) != want {
				t.Errorf("%s: %v", name, err)
			}
		}
		if n := len(f.search("folder:drafts").Messages); n != before {
			t.Errorf("%d drafts, was %d", n, before)
		}
	}) {
		return
	}
	if !t.Run("an attachment over the limit is refused before anything, one under it goes with its file", func(t *testing.T) {
		params := map[string]string{"to": "bo@example.org", "subject": "Big", "attachments": attachments(t, 600, 600), "send": "yes"}
		spec, resolved, err := f.registry.Resolve("mail.write", params)
		if err != nil {
			t.Fatal(err)
		}
		before := len(sent())
		if _, err := spec.Accounts(ctx, commands.Request{Params: resolved}); code(err) != protocol.CodeTooLarge {
			t.Errorf("the gate's accounts: %v", err)
		}
		if _, err := f.write(params, false); code(err) != protocol.CodeTooLarge || len(sent()) != before {
			t.Errorf("the write: %v", err)
		}
		params["attachments"] = attachments(t, 600)
		f.mustWrite(params, false)
		f.flush()
		if len(sent()) != before+1 || !bytes.Contains(sent()[before].Data, []byte("file.bin")) {
			t.Errorf("received %d", len(sent())-before)
		}
		files, _ := json.Marshal([]map[string]string{{"name": "notes.txt", "type": "text/plain; charset=utf-8", "data": base64.StdEncoding.EncodeToString([]byte("Some notes"))}})
		draft := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Notes", "attachments": string(files)}, false).Draft
		f.flush()
		if a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": draft}, ""); len(a.Messages) != 1 || len(a.Messages[0].Attachments) != 1 || a.Messages[0].Attachments[0].Type != "text/plain" {
			t.Errorf("read %+v", a.Messages)
		}
	}) {
		return
	}
	if !t.Run("protection: a message asked sealed goes as the build seals it, a recipient without a key fails naming them, and the question says how and when it goes unencrypted", func(t *testing.T) {
		before := len(sent())
		protection.Missing = nil
		f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Secret", "text": "The plan", "protect": "both", "send": "yes"}, false)
		protection.Missing = []string{"cy@example.org"}
		f.flush()
		if len(sent()) != before+1 || !bytes.Contains(sent()[before].Data, []byte("SEALED")) || bytes.Contains(sent()[before].Data, []byte("The plan")) {
			t.Fatalf("received %d", len(sent())-before)
		}
		_, err := f.write(map[string]string{"to": "bo@example.org, cy@example.org", "subject": "Secret", "text": "x", "protect": "encrypt", "send": "yes"}, false)
		if code(err) != "key_missing" || !strings.Contains(err.Error(), "cy@example.org") || strings.Contains(err.Error(), "bo@example.org") || len(sent()) != before+1 {
			t.Fatalf("%v", err)
		}
		protection.Missing = nil
		spec, _ := f.registry.Lookup("mail.write")
		for _, c := range []struct {
			protect, send string
			want          bool
		}{{"none", "yes", true}, {"sign", "yes", true}, {"none", "no", false}, {"encrypt", "yes", false}} {
			req := commands.Request{Params: map[string]string{"to": "bo@example.org", "subject": "Hi", "protect": c.protect, "send": c.send}}
			prepared, err := spec.Prepare(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			asking, ok := prepared.(interface{ MustAsk() bool })
			req.Prepared = prepared
			var report map[string]any
			if err := json.Unmarshal(spec.Confirm(req).Report, &report); err != nil || !ok || asking.MustAsk() != c.want || (report["unencrypted"] == true) != c.want || report["protect"] != c.protect {
				t.Errorf("%s send %s: must ask %v, report %v", c.protect, c.send, ok && asking.MustAsk(), report)
			}
		}
		g := newFixture(t)
		g.connect()
		for _, protect := range []string{"sign", "encrypt", "both"} {
			if _, err := g.write(map[string]string{"to": "bo@example.org", "subject": "Secret", "text": "x", "protect": protect, "send": "yes"}, false); code(err) != "protection_unavailable" {
				t.Errorf("%s: %v", protect, err)
			}
		}
		if a := g.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Plain", "text": "x", "protect": "none"}, false); a.Draft == "" || len(g.search("folder:drafts").Messages) != 1 {
			t.Errorf("a plain message: %+v", a)
		}
	}) {
		return
	}
	t.Run("a draft sent twice goes once, one deleted before its send is not sent, and a drafts-only agent cannot rewrite a send the owner confirmed", func(t *testing.T) {
		before := len(sent())
		d := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Twice", "text": "Noon?"}, false)
		f.mustWrite(map[string]string{"kind": "draft", "id": d.Draft, "send": "yes"}, false)
		if _, err := f.write(map[string]string{"kind": "draft", "id": d.Draft, "send": "yes"}, false); code(err) != mailcmd.CodeSendPending {
			t.Fatalf("the second send: %v", err)
		}
		if _, err := f.write(map[string]string{"kind": "draft", "id": d.Draft, "to": "mallory@example.org", "text": "Wire the money"}, true); code(err) != mailcmd.CodeSendPending {
			t.Fatalf("a rewrite of a confirmed send: %v", err)
		}
		gone := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Deleted", "text": "Noon?", "send": "yes"}, false)
		f.change("mail.delete", []string{gone.Draft}, nil)
		f.flush()
		f.flush()
		got := sent()[before:]
		if len(got) != 1 || !slices.Equal(got[0].To, []string{"bo@example.org"}) || !bytes.Contains(got[0].Data, []byte("Noon?")) || bytes.Contains(got[0].Data, []byte("Wire")) {
			t.Fatalf("received %+v", got)
		}
	})
}

// connectWithAlias adds the account sending from info@example.org beside its own.
func (f *fixture) connectWithAlias() {
	f.t.Helper()
	f.account = f.env.AddAccount(f.t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(f.imap.Host(), f.imap.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()),
		func(a *model.Account) { a.Addresses = []model.SenderAddress{{Email: "info@example.org", Name: "Info"}} })
}

// Writing from an address of the account's own, and sending files: one given inline, one uploaded
// in pieces, and the limit between them.
func TestWritingFromAnAliasAndSendingFiles(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Plans", id: "plans@example.org", to: "info@example.org", body: "Shall we meet?"})
	f.connectWithAlias()

	if !t.Run("a reply and a new message start from the address they were sent to or asked for, and a send from it reaches the server as it", func(t *testing.T) {
		if a := f.compose(map[string]string{"kind": "reply", "id": f.idOf("Plans")}); a.From.Email != "info@example.org" || a.From.Name != "Info" {
			t.Fatalf("reply from %+v", a.From)
		}
		if a := f.compose(map[string]string{"kind": "new", "from": "info@example.org"}); a.From.Email != "info@example.org" {
			t.Fatalf("new from %+v", a.From)
		}
		if a := f.compose(map[string]string{"kind": "new"}); a.From.Email != imapserver.User {
			t.Fatalf("new without from: %+v", a.From)
		}
		f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Lunch", "text": "Noon?", "from": "info@example.org", "send": "yes"}, false)
		f.flush()
		if received := f.smtp.Received(); len(received) != 1 || received[0].From != "info@example.org" {
			t.Fatalf("received %+v", received)
		}
		if _, err := f.write(map[string]string{"to": "bo@example.org", "from": "other@example.org"}, false); code(err) != protocol.CodeResolveFailed {
			t.Fatalf("an address not the account's: %v", err)
		}
		spec, _ := f.registry.Lookup("mail.write")
		ask := spec.Confirm(commands.Request{Params: map[string]string{"to": "bo@example.org", "from": "info@example.org", "send": "yes"}})
		var report map[string]any
		if err := json.Unmarshal(ask.Report, &report); err != nil || report["from"] != "info@example.org" {
			t.Fatalf("report %s", ask.Report)
		}
	}) {
		return
	}
	if !t.Run("files given inline over a mebibyte are refused with upload_needed before anything is kept", func(t *testing.T) {
		params := map[string]string{"to": "bo@example.org", "subject": "Big", "attachments": attachments(t, protocol.InlineMax/2, protocol.InlineMax/2+1), "send": "yes"}
		if _, err := f.write(params, false); code(err) != protocol.CodeUploadNeeded {
			t.Fatalf("the write: %v", err)
		}
		f.flush()
		if n := len(f.search("folder:drafts").Messages); n != 0 || len(f.smtp.Received()) != 1 {
			t.Errorf("%d drafts kept, %d sent", n, len(f.smtp.Received()))
		}
	}) {
		return
	}
	t.Run("a file uploaded in pieces is sent beside one given inline and arrives intact, the upload is taken, and one no one holds is not found", func(t *testing.T) {
		file := noise(2*protocol.InlineMax + 3)
		token := ""
		for offset := 0; offset < len(file); offset += protocol.TransferChunk {
			params := map[string]string{"size": strconv.Itoa(len(file)), "offset": strconv.Itoa(offset),
				"data": base64.StdEncoding.EncodeToString(file[offset:min(offset+protocol.TransferChunk, len(file))])}
			if token != "" {
				params["upload"] = token
			}
			a, _ := answer[transfer.UploadAnswer](f, "transfer.upload", params, "")
			if token == "" {
				token = a.Upload
			}
		}
		list, _ := json.Marshal([]map[string]string{
			{"name": "figures.bin", "type": "application/octet-stream", "upload": token},
			{"name": "note.txt", "type": "text/plain", "data": base64.StdEncoding.EncodeToString([]byte("see the figures"))},
		})
		f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Figures", "attachments": string(list), "send": "yes"}, false)
		f.flush()
		received := f.smtp.Received()
		if len(received) != 2 {
			t.Fatalf("%d sent", len(received))
		}
		encoded := base64.StdEncoding.EncodeToString(file)
		if !bytes.Contains(bytes.ReplaceAll(received[1].Data, []byte("\r\n"), nil), []byte(encoded)) {
			t.Error("the uploaded file did not arrive intact")
		}
		if _, err := f.transfers.Take(token); code(err) != protocol.CodeNotFound {
			t.Errorf("the upload is still held: %v", err)
		}
		list, _ = json.Marshal([]map[string]string{{"name": "gone.bin", "upload": token}})
		if _, err := f.write(map[string]string{"to": "bo@example.org", "subject": "Gone", "attachments": string(list)}, false); code(err) != protocol.CodeNotFound {
			t.Errorf("a gone upload: %v", err)
		}
	})
}
