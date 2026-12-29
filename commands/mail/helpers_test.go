// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/model"
)

// folderCmd runs a folder command and answers the folder's row.
func (f *fixture) folderCmd(name string, params map[string]string) mailcmd.FolderRow {
	f.t.Helper()
	row, _ := answer[mailcmd.FolderRow](f, name, params, "")
	return row
}

// folderRows is the account's folders.
func (f *fixture) folderRows() []mailcmd.FolderRow {
	f.t.Helper()
	got, _ := answer[mailcmd.FoldersAnswer](f, "mail.folders", map[string]string{"account": string(f.account.ID)}, "")
	return got.Folders
}

// serverHas is whether the server holds a folder at path.
func (f *fixture) serverHas(path string) bool {
	f.t.Helper()
	return slices.Contains(f.imap.Folders(), path)
}

// flagsOf is the server's flags of the message with subject in path.
func (f *fixture) flagsOf(path, subject string) []string {
	f.t.Helper()
	for _, m := range f.imap.Messages(path) {
		if strings.Contains(string(m.Data), "Subject: "+subject+"\r\n") {
			return m.Flags
		}
	}
	f.t.Fatalf("%s is not in %s", subject, path)
	return nil
}

func containsAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

// told records the mail broadcasts.
type told struct {
	mu      sync.Mutex
	changed map[model.FolderID][]model.MessageID
}

func (t *told) Mail(_ model.AccountID, folder model.FolderID, _, changed, _, _ []model.MessageID, _ int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.changed == nil {
		t.changed = map[model.FolderID][]model.MessageID{}
	}
	t.changed[folder] = append(t.changed[folder], changed...)
}
func (*told) Folders(model.AccountID, []model.FolderID, []model.FolderID, []model.FolderID)        {}
func (*told) Sync(model.AccountID, string, int, time.Time)                                         {}
func (*told) MailAhead(model.AccountID, model.FolderID, []model.MessageID, []model.MessageID, int) {}
func (*told) Gone(model.AccountID)                                                                 {}
func (*told) Blocked(model.AccountID)                                                              {}

// changedIn is how many changes the lists were told of in the folder.
func (t *told) changedIn(folder model.FolderID) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.changed[folder])
}

// tellings counts the accounts push was told of.
type tellings struct {
	mu   sync.Mutex
	told []model.AccountID
}

func (t *tellings) TellAlerts(account model.AccountID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.told = append(t.told, account)
}

func (t *tellings) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.told)
}

// listHeaders are a list message's headers: the owner's server's DKIM pass over a signature that
// signs both unsubscribe headers, and the unsubscribe fields given.
func (f *fixture) listHeaders(fields ...string) []string {
	return append([]string{
		"Authentication-Results: " + f.imap.Host() + "; dkim=pass header.d=lists.example.org; dmarc=pass header.from=example.org",
		"DKIM-Signature: v=1; d=lists.example.org; s=s1; h=from:list-unsubscribe:list-unsubscribe-post; b=abcdefgh1234",
		`List-Id: "Weekly News" <news.example.org>`,
	}, fields...)
}

// vouched is the top of a message the owner's own server (the account's IMAP host) delivered with
// its From domain passing DMARC, in the order Stalwart writes it: Delivered-To, X-Spam-Status, its
// own Received line, its Authentication-Results, Received-SPF, then the earlier hop's Received.
func (f *fixture) vouched(domain string) []string {
	return []string{"Delivered-To: jk@example.org", "X-Spam-Status: No, score=0.1",
		"Received: from mx." + domain + " (mx." + domain + " [192.0.2.1])\r\n\tby " + f.imap.Host() +
			" (Stalwart) with ESMTPS id 1; Mon, 2 Nov 2026 09:00:00 +0000",
		"Authentication-Results: " + f.imap.Host() + "; spf=pass smtp.mailfrom=" + domain +
			"; dmarc=pass (p=reject) header.from=" + domain,
		"Received-SPF: pass (" + f.imap.Host() + ": domain of " + domain + " designates 192.0.2.1 as permitted sender)",
		"Received: from sender.local by mx." + domain + " with ESMTP; Mon, 2 Nov 2026 08:59:00 +0000"}
}

// readOne is mail.read's one message with this subject, and its answer as JSON.
func (f *fixture) readOne(subject string) (mailcmd.Message, string) {
	f.t.Helper()
	a, _ := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": f.idOf(subject)}, "")
	if len(a.Messages) != 1 {
		f.t.Fatalf("read %d messages", len(a.Messages))
	}
	return a.Messages[0], mustJSON(f.t, a.Messages[0])
}

// searchAll is every page of mail.search with these params, each next page asked with its cursor
// alone: the subjects, in the order found.
func (f *fixture) searchAll(params map[string]string) []string {
	f.t.Helper()
	var out []string
	a, res := answer[mailcmd.SearchAnswer](f, "mail.search", params, "")
	for range 100 {
		out = append(out, subjectsOf(a.Messages)...)
		if res.Next == "" {
			return out
		}
		a, res = answer[mailcmd.SearchAnswer](f, "mail.search", nil, res.Next)
	}
	f.t.Fatal("the search never ended")
	return nil
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// forwardWithMessage is a message forwarding another as an attachment, which carries a file and a
// message of its own; the forwarded message's subject is subject.
func forwardWithMessage(subject string) []byte {
	inner := strings.Join([]string{"From: carl@example.org", "To: bo@example.org", "Subject: The first word",
		"Date: Mon, 02 Nov 2026 09:00:00 +0000", "Content-Type: text/plain; charset=utf-8", "", "Where it began.", ""}, "\r\n")
	attached := strings.Join([]string{"From: Bo Ek <bo@example.org>", "To: anna@example.org", "Subject: " + subject,
		"Date: Tue, 01 Dec 2026 10:00:00 +0000", "MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="i1"`, "",
		"--i1", "Content-Type: text/plain; charset=utf-8", "", "The calendar is here.",
		"--i1", `Content-Type: text/csv; name="days.csv"`, "", "a,b",
		"--i1", "Content-Type: message/rfc822", "", inner,
		"--i1--", ""}, "\r\n")
	return []byte(strings.Join([]string{"From: sven@example.org", "To: jk@example.org", "Subject: Fwd: calendar",
		"Date: Tue, 08 Dec 2026 10:00:00 +0000", "MIME-Version: 1.0", `Content-Type: multipart/mixed; boundary="o1"`, "",
		"--o1", "Content-Type: text/plain; charset=utf-8", "", "See the attached.",
		"--o1", "Content-Type: message/rfc822", `Content-Disposition: attachment; filename="calendar.eml"`, "", attached,
		"--o1", `Content-Type: application/pdf; name="a.pdf"`, "Content-Transfer-Encoding: base64", "", "JVBERi0xLjQ=",
		"--o1--", ""}, "\r\n"))
}
