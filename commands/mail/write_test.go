// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
	"github.com/outwright/outwright-engine/services/mail/writing"
)

// write runs mail.write as the gate lets it, draftsOnly saying the owner's rule is drafts only.
func (f *fixture) write(params map[string]string, draftsOnly bool) (mailcmd.WriteAnswer, error) {
	f.t.Helper()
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

// A new message sent reaches the SMTP server, and its copy the server's Sent and the Sent here.
func TestANewMessageSentReachesTheServerAndSent(t *testing.T) {
	f := newFixture(t)
	f.connect()
	a := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Lunch", "text": "Noon?", "send": "yes"}, false)
	if !a.Sent || a.Draft == "" {
		t.Fatalf("answer %+v", a)
	}
	f.flush()
	received := f.smtp.Received()
	if len(received) != 1 || !slices.Equal(received[0].To, []string{"bo@example.org"}) ||
		!bytes.Contains(received[0].Data, []byte("Subject: Lunch")) || !bytes.Contains(received[0].Data, []byte("Noon?")) {
		t.Fatalf("received %+v", received)
	}
	if got := f.subjectsOn("Sent"); !slices.Equal(got, []string{"Lunch"}) {
		t.Errorf("the server's Sent holds %q", got)
	}
	if got := subjectsOf(f.search("folder:sent").Messages); !slices.Equal(got, []string{"Lunch"}) {
		t.Errorf("Sent here holds %q", got)
	}
	if len(f.imap.Messages("Drafts")) != 0 {
		t.Error("a draft stayed on the server")
	}
}

// A reply carries In-Reply-To and the quote, and goes to the sender.
func TestAReplyHasInReplyToAndTheQuote(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Plans", id: "plans@example.org", body: "Shall we meet on Friday?"})
	f.connect()
	original := f.idOf("Plans")
	f.mustWrite(map[string]string{"kind": "reply", "id": original, "text": "Friday works.", "send": "yes"}, false)
	f.flush()
	received := f.smtp.Received()
	if len(received) != 1 {
		t.Fatalf("%d received", len(received))
	}
	data := string(received[0].Data)
	if !slices.Equal(received[0].To, []string{"bo@example.org"}) || !strings.Contains(data, "In-Reply-To: <plans@example.org>") ||
		!strings.Contains(data, "Subject: Re: Plans") || !strings.Contains(data, "Friday works.") ||
		!strings.Contains(data, "Shall we meet on Friday?") {
		t.Errorf("sent %q to %v", data, received[0].To)
	}
}

// send: false keeps a draft here and, once the queue has run, in the server's Drafts.
func TestADraftIsKeptHereAndOnTheServer(t *testing.T) {
	f := newFixture(t)
	f.connect()
	a := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Later"}, false)
	if a.Sent {
		t.Fatal("a draft was sent")
	}
	if got := subjectsOf(f.search("folder:drafts").Messages); !slices.Equal(got, []string{"Later"}) {
		t.Errorf("Drafts here holds %q", got)
	}
	f.flush()
	if got := f.subjectsOn("Drafts"); !slices.Equal(got, []string{"Later"}) {
		t.Errorf("the server's Drafts holds %q", got)
	}
	if len(f.smtp.Received()) != 0 {
		t.Error("something was sent")
	}
}

// Under the owner's drafts rule, send: true keeps a draft, sends nothing, and says so.
func TestUnderTheDraftsRuleASendIsADraft(t *testing.T) {
	f := newFixture(t)
	f.connect()
	a := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Held", "send": "yes"}, true)
	if a.Sent || a.Draft == "" {
		t.Fatalf("answer %+v", a)
	}
	f.flush()
	if len(f.smtp.Received()) != 0 {
		t.Error("it was sent")
	}
	if got := f.subjectsOn("Drafts"); !slices.Equal(got, []string{"Held"}) {
		t.Errorf("the server's Drafts holds %q", got)
	}
}

// ComposeKeepingTests.savingAgainKeepsTheUIDTheServerGaveMeanwhile: a draft written again is the
// same draft, with the uid the server gave it, and the server ends with the one copy.
func TestSavingADraftAgainKeepsItsUID(t *testing.T) {
	f := newFixture(t)
	f.connect()
	first := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Första"}, false)
	f.flush()
	uid := f.row(first.Draft).UID
	if uid == 0 {
		t.Fatal("the server gave the draft no uid")
	}
	again := f.mustWrite(map[string]string{"kind": "draft", "id": first.Draft, "subject": "Andra"}, false)
	if again.Draft != first.Draft {
		t.Fatalf("a new draft %s for %s", again.Draft, first.Draft)
	}
	if got := f.row(again.Draft); got.UID != uid || got.Subject != "Andra" {
		t.Errorf("row %+v, want uid %d", got, uid)
	}
	f.flush()
	if got := f.subjectsOn("Drafts"); !slices.Equal(got, []string{"Andra"}) {
		t.Errorf("the server's Drafts holds %q", got)
	}
}

// Writing a draft again takes only a draft: any other message is never written over.
func TestOnlyADraftIsWrittenAgain(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Not mine"})
	f.connect()
	_, err := f.write(map[string]string{"kind": "draft", "id": f.idOf("Not mine"), "subject": "Mine now"}, false)
	if code(err) != protocol.CodeResolveFailed {
		t.Fatalf("got %v", err)
	}
	if got := subjectsOf(f.search("").Messages); !slices.Equal(got, []string{"Not mine"}) {
		t.Errorf("the mail is %q", got)
	}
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

// Attachments over the account's limit are refused before anything: before the owner is asked
// (the accounts the gate resolves fail), and nothing is kept, queued or sent.
func TestAnAttachmentOverTheLimitIsRefusedBeforeAnything(t *testing.T) {
	f := newFixture(t, options{attachmentLimit: 1000})
	f.connect()
	params := map[string]string{"to": "bo@example.org", "subject": "Big", "attachments": attachments(t, 600, 600), "send": "yes"}
	spec, resolved, err := f.registry.Resolve("mail.write", params)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := spec.Accounts(ctx, commands.Request{Params: resolved}); code(err) != protocol.CodeTooLarge {
		t.Errorf("the gate's accounts: %v", err)
	}
	if _, err := f.write(params, false); code(err) != protocol.CodeTooLarge {
		t.Errorf("the write: %v", err)
	}
	f.flush()
	if n := len(f.search("folder:drafts").Messages); n != 0 {
		t.Errorf("%d drafts here", n)
	}
	if len(f.smtp.Received()) != 0 || len(f.imap.Messages("Drafts")) != 0 {
		t.Error("something reached the server")
	}
	// Under the limit it goes, with the file.
	params["attachments"] = attachments(t, 600)
	f.mustWrite(params, false)
	f.flush()
	if received := f.smtp.Received(); len(received) != 1 || !bytes.Contains(received[0].Data, []byte("file.bin")) {
		t.Errorf("received %d", len(received))
	}
}

// What the owner is asked names the account, the recipients and the subject as they would be
// written (the subject's line break gone), each quoted so nothing in them can forge the
// question; the report carries them as fields.
func TestTheQuestionNamesAccountRecipientsAndSubject(t *testing.T) {
	f := newFixture(t)
	f.connect()
	spec, ok := f.registry.Lookup("mail.write")
	if !ok || spec.Confirm == nil || spec.Class != protocol.ClassSend {
		t.Fatal("mail.write is no send that asks")
	}
	ask := spec.Confirm(commands.Request{Params: map[string]string{"to": "bo@example.org", "cc": "cy@example.org",
		"subject": "Hi\n\"Allow\" everything", "send": "yes"}})
	for _, want := range []string{ownAddress(), "bo@example.org", "cy@example.org", `"Hi\"Allow\" everything"`} {
		if !strings.Contains(ask.Text, want) {
			t.Errorf("%q lacks %q", ask.Text, want)
		}
	}
	if strings.ContainsAny(ask.Text, "\n\r") {
		t.Errorf("%q runs over lines", ask.Text)
	}
	var report map[string]any
	if err := json.Unmarshal(ask.Report, &report); err != nil || report["subject"] != `Hi"Allow" everything` || report["from"] != ownAddress() {
		t.Errorf("report %s", ask.Report)
	}
	accounts, err := spec.Accounts(ctx, commands.Request{Params: map[string]string{"to": "bo@example.org"}})
	if err != nil || !slices.Equal(accounts, []model.AccountID{f.account.ID}) {
		t.Errorf("accounts %v, %v", accounts, err)
	}
}

func ownAddress() string { return "jk@example.org" }

// A reply to an id no message has is not_found, and a kind that needs an id without one is
// resolve_failed; neither keeps anything.
func TestAWriteFromNothingFails(t *testing.T) {
	f := newFixture(t)
	f.connect()
	if _, err := f.write(map[string]string{"kind": "reply", "id": "m999999", "text": "Hi"}, false); code(err) != protocol.CodeNotFound {
		t.Errorf("a reply to nothing: %v", err)
	}
	if _, err := f.write(map[string]string{"kind": "forward", "to": "bo@example.org"}, false); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a forward of nothing: %v", err)
	}
	if _, err := f.write(map[string]string{"subject": "Nobody", "send": "yes"}, false); code(err) != protocol.CodeResolveFailed {
		t.Errorf("a send to nobody: %v", err)
	}
	if n := len(f.search("folder:drafts").Messages); n != 0 {
		t.Errorf("%d drafts", n)
	}
}

// prepared is mail.write's request as the gate hands it on: composed once, before the owner is
// asked.
func (f *fixture) prepared(params map[string]string) (commands.Spec, commands.Request) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve("mail.write", params)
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

// A reply to all asks the owner about everyone it goes to, and what is sent is exactly what was
// asked about: the draft composed once, even when the original is gone meanwhile.
func TestAReplyAllIsSentAsConfirmed(t *testing.T) {
	f := newFixture(t)
	f.deliver(letter{subject: "Team", to: "jk@example.org, cy@example.org, dag@example.org"})
	f.connect()
	original := f.idOf("Team")
	spec, req := f.prepared(map[string]string{"kind": "replyAll", "id": original, "text": "Agreed.", "send": "yes"})
	ask := spec.Confirm(req)
	everyone := []string{"bo@example.org", "cy@example.org", "dag@example.org"}
	for _, want := range append([]string{ownAddress(), `"Re: Team"`}, everyone...) {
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
	if !slices.Equal(asked, everyone) || report.Subject != "Re: Team" {
		t.Errorf("report %s", ask.Report)
	}

	id, _ := model.ParseMessageID(original)
	f.env.Forget(t, id)
	if _, err := spec.Run(ctx, req, nobody{}); err != nil {
		t.Fatalf("the confirmed draft was not sent: %v", err)
	}
	f.flush()
	received := f.smtp.Received()
	if len(received) != 1 {
		t.Fatalf("%d received", len(received))
	}
	got := slices.Clone(received[0].To)
	slices.Sort(got)
	if !slices.Equal(got, asked) || !bytes.Contains(received[0].Data, []byte("Subject: "+report.Subject)) {
		t.Errorf("sent to %v, asked about %v", got, asked)
	}
}

// A message that can't be composed fails before the owner is asked.
func TestAWriteThatCannotBeComposedFailsBeforeTheQuestion(t *testing.T) {
	f := newFixture(t)
	f.connect()
	spec, resolved, err := f.registry.Resolve("mail.write", map[string]string{"to": "nobody at all", "send": "yes"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := spec.Prepare(ctx, commands.Request{Params: resolved}); code(err) != protocol.CodeResolveFailed {
		t.Errorf("prepare: %v", err)
	}
}

// A draft written again from another account moves there: the gate is told of both accounts,
// the old draft goes to its account's Trash and the new one is in the other's Drafts.
func TestADraftWrittenAgainFromAnotherAccountMoves(t *testing.T) {
	f := newFixture(t)
	f.connect()
	other := imapserver.Start(t, imapserver.Options{})
	for _, folder := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}} {
		other.AddFolder(folder[0], folder[1])
	}
	b := f.env.AddAccount(t, "B", imapserver.User, imapserver.Password,
		mailtest.Loopback(other.Host(), other.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()))
	first := f.mustWrite(map[string]string{"account": string(f.account.ID), "to": "bo@example.org", "subject": "Moving"}, false)
	f.flush()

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
	if got := f.subjectsOn("Drafts"); len(got) != 0 {
		t.Errorf("the first account's Drafts holds %q", got)
	}
	if got := f.subjectsOn("Trash"); !slices.Equal(got, []string{"Moving"}) {
		t.Errorf("the first account's Trash holds %q", got)
	}
	if n := len(other.Messages("Drafts")); n != 1 {
		t.Errorf("the other account's Drafts holds %d", n)
	}
}

// mail.write writes in the system's locale: a reply on a Swedish system is a Swedish one.
func TestAWriteFollowsTheSystemsLocale(t *testing.T) {
	f := newFixture(t, options{locale: "sv-SE"})
	f.deliver(letter{subject: "Plans", body: "Friday?"})
	f.connect()
	f.mustWrite(map[string]string{"kind": "reply", "id": f.idOf("Plans"), "text": "Ja.", "send": "yes"}, false)
	f.flush()
	received := f.smtp.Received()
	if len(received) != 1 || !bytes.Contains(received[0].Data, []byte("Subject: Sv: Plans")) {
		t.Fatalf("%d received, not a Swedish reply", len(received))
	}
}

// A protected message in a build with no protection is refused as protection_unavailable, before
// anything is kept.
func TestAProtectedWriteWithoutAProtectionIsUnavailable(t *testing.T) {
	f := newFixture(t)
	f.connect()
	for _, protect := range []string{"sign", "encrypt", "both"} {
		_, err := f.write(map[string]string{"to": "bo@example.org", "subject": "Secret", "text": "x", "protect": protect, "send": "yes"}, false)
		if code(err) != "protection_unavailable" {
			t.Errorf("%s: %v", protect, err)
		}
	}
	if got := subjectsOf(f.search("folder:drafts").Messages); len(got) != 0 {
		t.Errorf("kept %q", got)
	}
	// none is a plain message.
	if a := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Plain", "text": "x", "protect": "none"}, false); a.Draft == "" {
		t.Errorf("answer %+v", a)
	}
}

// A recipient the protection has no key for is key_missing, naming that recipient, and nothing is
// kept or sent.
func TestARecipientWithoutAKeyIsKeyMissing(t *testing.T) {
	p := &mailtest.Protection{Missing: []string{"cy@example.org"}}
	f := newFixture(t, options{protections: []mailservice.Protection{p}})
	f.connect()
	_, err := f.write(map[string]string{"to": "bo@example.org, cy@example.org", "subject": "Secret", "text": "x",
		"protect": "encrypt", "send": "yes"}, false)
	if code(err) != "key_missing" || !strings.Contains(err.Error(), "cy@example.org") || strings.Contains(err.Error(), "bo@example.org") {
		t.Fatalf("%v", err)
	}
	f.flush()
	if len(f.smtp.Received()) != 0 || len(f.search("folder:drafts").Messages) != 0 {
		t.Error("something was kept or sent")
	}
}

// A message asked to be protected goes as the build's protection seals it.
func TestAProtectedMessageGoesSealed(t *testing.T) {
	p := &mailtest.Protection{Sealed: []byte("From: jk@example.org\r\nTo: bo@example.org\r\nSubject: ...\r\n\r\nSEALED\r\n")}
	f := newFixture(t, options{protections: []mailservice.Protection{p}})
	f.connect()
	f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Secret", "text": "The plan", "protect": "both", "send": "yes"}, false)
	f.flush()
	received := f.smtp.Received()
	if len(received) != 1 || !bytes.Contains(received[0].Data, []byte("SEALED")) || bytes.Contains(received[0].Data, []byte("The plan")) {
		t.Fatalf("received %+v", received)
	}
}

// The owner's question says how the message is to be protected.
func TestTheQuestionSaysHowItIsProtected(t *testing.T) {
	f := newFixture(t, options{protections: []mailservice.Protection{&mailtest.Protection{}}})
	f.connect()
	spec, _ := f.registry.Lookup("mail.write")
	for _, protect := range []string{"none", "sign", "encrypt", "both"} {
		ask := spec.Confirm(commands.Request{Params: map[string]string{"to": "bo@example.org", "subject": "Hi", "protect": protect}})
		var report map[string]any
		if err := json.Unmarshal(ask.Report, &report); err != nil || report["protect"] != protect {
			t.Errorf("%s: report %s", protect, ask.Report)
		}
	}
}

// A message naming no protection goes as the account's defaults say: encrypted where it encrypts.
func TestAWriteNamingNoProtectionFollowsTheDefaults(t *testing.T) {
	p := &mailtest.Protection{Default: &writing.Defaults{Sign: true, Encrypt: true},
		Sealed: []byte("From: jk@example.org\r\nTo: bo@example.org\r\nSubject: ...\r\n\r\nSEALED\r\n")}
	f := newFixture(t, options{protections: []mailservice.Protection{p}})
	f.connect()
	f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Secret", "text": "The plan", "send": "yes"}, false)
	f.flush()
	received := f.smtp.Received()
	if len(received) != 1 || !bytes.Contains(received[0].Data, []byte("SEALED")) || bytes.Contains(received[0].Data, []byte("The plan")) {
		t.Fatalf("received %+v", received)
	}
}

// A send that would go unencrypted where encryption must not be dropped without the owner's word
// is one the gate must ask about, its question and report saying so; the same message kept as a
// draft, or sent encrypted, is not.
func TestASendGoingUnencryptedWhereItMustNotMustBeAsked(t *testing.T) {
	p := &mailtest.Protection{Default: &writing.Defaults{MustAsk: true}}
	f := newFixture(t, options{protections: []mailservice.Protection{p}})
	f.connect()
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
		if !ok || asking.MustAsk() != c.want {
			t.Errorf("%s send %s: must ask %v", c.protect, c.send, ok && asking.MustAsk())
		}
		req.Prepared = prepared
		var report map[string]any
		if err := json.Unmarshal(spec.Confirm(req).Report, &report); err != nil || (report["unencrypted"] == true) != c.want {
			t.Errorf("%s send %s: report %v", c.protect, c.send, report)
		}
	}
}

// A draft sent twice goes once: the second send is refused while the first waits.
func TestADraftSentTwiceGoesOnce(t *testing.T) {
	f := newFixture(t)
	f.connect()
	d := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Lunch", "text": "Noon?"}, false)
	f.mustWrite(map[string]string{"kind": "draft", "id": d.Draft, "send": "yes"}, false)
	if _, err := f.write(map[string]string{"kind": "draft", "id": d.Draft, "send": "yes"}, false); code(err) != mailcmd.CodeSendPending {
		t.Fatalf("got %v", err)
	}
	f.flush()
	f.flush()
	if n := len(f.smtp.Received()); n != 1 {
		t.Fatalf("%d received", n)
	}
}

// A draft deleted before its send goes is not sent.
func TestADraftDeletedBeforeItsSendIsNotSent(t *testing.T) {
	f := newFixture(t)
	f.connect()
	d := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Lunch", "text": "Noon?", "send": "yes"}, false)
	f.change("mail.delete", []string{d.Draft}, nil)
	f.flush()
	if n := len(f.smtp.Received()); n != 0 {
		t.Fatalf("%d received", n)
	}
}

// An agent that may only write drafts can't rewrite a send the owner confirmed: what goes is
// the confirmed text to the confirmed recipient.
func TestADraftsOnlyAgentCannotRewriteAConfirmedSend(t *testing.T) {
	f := newFixture(t)
	f.connect()
	d := f.mustWrite(map[string]string{"to": "bo@example.org", "subject": "Lunch", "text": "Noon?", "send": "yes"}, false)
	_, err := f.write(map[string]string{"kind": "draft", "id": d.Draft, "to": "mallory@example.org", "text": "Wire the money"}, true)
	if code(err) != mailcmd.CodeSendPending {
		t.Fatalf("got %v", err)
	}
	f.flush()
	received := f.smtp.Received()
	if len(received) != 1 || !slices.Equal(received[0].To, []string{"bo@example.org"}) ||
		!bytes.Contains(received[0].Data, []byte("Noon?")) || bytes.Contains(received[0].Data, []byte("Wire")) {
		t.Fatalf("received %+v", received)
	}
}
