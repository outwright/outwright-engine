// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail_test

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	mailservice "github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

func noise(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// paneLetter is an HTML message showing a picture of its own by cid:, with a file and an
// invitation's calendar part.
func paneLetter() []byte {
	picture := base64.StdEncoding.EncodeToString([]byte{0x89, 'P', 'N', 'G'})
	calendar := "BEGIN:VCALENDAR\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:m1@example.org\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	return []byte("From: Bo Ek <bo@example.org>\r\nTo: jk@example.org\r\nSubject: Planning\r\n" +
		"Date: Mon, 02 Nov 2026 09:00:00 +0000\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"m\"\r\n\r\n" +
		"--m\r\nContent-Type: multipart/related; boundary=\"r\"\r\n\r\n" +
		"--r\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Hej <img src=\"cid:logo@example.org\"></p>\r\n" +
		"--r\r\nContent-Type: image/png\r\nContent-ID: <logo@example.org>\r\nContent-Disposition: inline\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + picture + "\r\n--r--\r\n" +
		"--m\r\nContent-Type: text/calendar; method=REQUEST; charset=utf-8\r\n\r\n" + calendar +
		"--m\r\nContent-Type: application/pdf; name=\"plan.pdf\"\r\nContent-Disposition: attachment; filename=\"plan.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\nJVBERi0xLjQ=\r\n--m--\r\n")
}

// sealedLetter is an encrypted message the test's protection opens.
func sealedLetter(subject string) []byte {
	return []byte("From: Bo Ek <bo@example.org>\r\nTo: jk@example.org\r\nSubject: " + subject + "\r\nDate: Mon, 02 Nov 2026 09:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=\"e\"\r\n\r\n" +
		"--e\r\nContent-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n--e\r\nContent-Type: application/octet-stream\r\n\r\n" +
		"-----BEGIN PGP MESSAGE-----\r\nxx\r\n-----END PGP MESSAGE-----\r\n--e--\r\n")
}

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

// What a message carries beyond its words: the HTML and the parts it names, what opened it, an
// attached message, a large file, the log of a read, phishing, a list's way out, and searching for
// the people in it.
func TestWhatAMessageCarries(t *testing.T) {
	const marker = "The calendar"
	protection := &mailtest.Protection{
		Inner: []byte("From: Bo Ek <bo@example.org>\r\nTo: jk@example.org\r\nSubject: Budget\r\nMIME-Version: 1.0\r\n" +
			"Content-Type: text/html; charset=utf-8\r\n\r\n<img src=\"https://img.example.org/a.png\">\r\n"),
		Facts: &model.ProtectionFacts{Decryption: model.Decrypted, Protection: "openpgp"}}
	f := newFixture(t, options{protections: []mailservice.Protection{protection}})
	f.imap.AddFolder("Junk", `\Junk`)
	f.imap.Deliver(paneLetter(), "INBOX")
	f.deliver(letter{subject: "Plain"})
	f.imap.Deliver(sealedLetter("Sealed one"), "INBOX")
	f.imap.Deliver(forwardWithMessage(marker), "INBOX")
	largeData := noise(3*protocol.TransferChunk + 5)
	f.deliver(letter{subject: "Large", attachment: "large.bin", file: largeData})
	f.deliver(letter{subject: "Small", attachment: "small.bin", file: noise(protocol.TransferChunk)})
	f.deliver(letter{subject: "Lunch", body: "Shall we?"})
	f.deliver(letter{subject: "Marked", from: "eva@example.org", headers: f.vouched("example.org"), flags: []string{"$Phishing"}})
	f.deliver(letter{subject: "Unmarked", from: "eva@example.org", headers: f.vouched("example.org")})
	f.deliver(letter{subject: "Page", from: "news@example.org", headers: f.listHeaders("List-Unsubscribe: <https://example.org/leave>")})
	f.deliver(letter{subject: "Click", from: "news@example.org", headers: f.listHeaders(
		"List-Unsubscribe: <https://lists.example.org/u/1>", "List-Unsubscribe-Post: List-Unsubscribe=One-Click")})
	f.deliver(letter{subject: "From Cy", from: "Cy Ek <cy@example.org>", attachment: "report.pdf"})
	f.deliver(letter{subject: "From Cy at work", from: "Cy Ek <cy.ek@work.example.org>"})
	f.deliver(letter{subject: "From Anna", from: "Anna <anna@example.org>", attachment: "other.pdf"})
	f.deliver(letter{subject: "To Cy", from: "Anna <anna@example.org>", to: "Cy <cy@example.org>"})
	long := time.Now().AddDate(-2, 0, 0)
	f.deliver(letter{subject: "From Cy long ago", from: "Cy Ek <cy@example.org>", at: long})
	f.deliver(letter{subject: "From Cy at work long ago", from: "Cy Ek <cy.ek@work.example.org>", at: long.Add(time.Hour)})
	f.deliver(letter{subject: "From Eva long ago", from: "Eva <eva@example.org>", at: long.Add(2 * time.Hour)})
	f.deliver(letter{subject: "Quarterly report", at: base.AddDate(0, 0, -10)})
	f.deliver(letter{subject: "Report draft", flags: []string{`\Seen`, `\Flagged`}, attachment: "draft.pdf"})
	f.deliver(letter{subject: "Old lunch", flags: []string{`\Seen`}, at: base.AddDate(0, 0, -20)})
	f.deliver(letter{subject: "Meeting at 10:30"})
	f.deliverTo("Archive", letter{subject: "Old report", at: base.AddDate(0, 0, -30)})
	f.connect()
	f.env.Sync(t)

	if !t.Run("a read gives the HTML as the sender wrote it, the parts it names and the calendar part, and plain text has no HTML", func(t *testing.T) {
		m, _ := f.readOne("Planning")
		if !strings.Contains(m.HTML, `<img src="cid:logo@example.org">`) || strings.TrimSpace(m.Text) != "Hej" {
			t.Errorf("html %q, text %q", m.HTML, m.Text)
		}
		var picture, calendar, file *mailcmd.AttachmentInfo
		for i := range m.Attachments {
			switch p := &m.Attachments[i]; {
			case p.Type == "image/png":
				picture = p
			case strings.HasPrefix(p.Type, "text/calendar"):
				calendar = p
			case p.Name == "plan.pdf":
				file = p
			}
		}
		if picture == nil || picture.ContentID != "logo@example.org" || picture.Calendar {
			t.Errorf("picture %+v", picture)
		}
		if calendar == nil || !calendar.Calendar {
			t.Errorf("calendar part %+v of %+v", calendar, m.Attachments)
		}
		if file == nil || file.ContentID != "" || file.Calendar {
			t.Errorf("file %+v", file)
		}
		if plain, _ := f.readOne("Plain"); plain.HTML != "" {
			t.Errorf("html %q", plain.HTML)
		}
	}) {
		return
	}
	if !t.Run("a message a protection opened names it, and its pictures are fetched only once its integrity is vouched for", func(t *testing.T) {
		if _, err := f.run("mail.allow_pictures", map[string]string{"sender": "bo@example.org"}, ""); err != nil {
			t.Fatal(err)
		}
		if m, _ := f.readOne("Sealed one"); m.Protection != "openpgp" || m.PicturesAllowed {
			t.Errorf("changed on the way: protection %q, pictures allowed %v", m.Protection, m.PicturesAllowed)
		}
		protection.Facts.ContentIntegrity = true
		f.imap.Deliver(sealedLetter("Sealed two"), "INBOX")
		f.env.Sync(t)
		if m, _ := f.readOne("Sealed two"); !m.PicturesAllowed {
			t.Errorf("vouched for: pictures allowed %v", m.PicturesAllowed)
		}
	}) {
		return
	}
	if !t.Run("an attached message is read by its own id, its files and messages in turn, and its text is never trusted", func(t *testing.T) {
		id := f.idOf("Fwd: calendar")
		a, _ := answer[mailcmd.ReadAnswer](f, "mail.attached", map[string]string{"id": id, "index": "0"}, "")
		if len(a.Messages) != 1 {
			t.Fatalf("answer %+v", a)
		}
		m := a.Messages[0]
		if m.ID != id+".0" || m.Subject != marker || m.From.Email != "bo@example.org" || !strings.Contains(m.Text, "The calendar is here.") ||
			len(m.Attachments) != 2 || m.Attachments[0].Name != "days.csv" {
			t.Fatalf("message %+v", m)
		}
		file, _ := answer[mailcmd.AttachmentAnswer](f, "mail.attachment", map[string]string{"id": m.ID, "index": "0"}, "")
		if data, err := base64.StdEncoding.DecodeString(file.Data); err != nil || string(data) != "a,b" || file.ID != m.ID {
			t.Errorf("its file %+v %q", file, data)
		}
		inner, _ := answer[mailcmd.ReadAnswer](f, "mail.attached", map[string]string{"id": m.ID, "index": "1"}, "")
		if len(inner.Messages) != 1 || inner.Messages[0].ID != id+".0.1" || inner.Messages[0].Subject != "The first word" {
			t.Errorf("the message attached to it %+v", inner)
		}
		for _, c := range []struct {
			params map[string]string
			want   string
		}{
			{map[string]string{"id": id, "index": "1"}, protocol.CodeResolveFailed},
			{map[string]string{"id": id, "index": "7"}, protocol.CodeNotFound},
			{map[string]string{"id": id + ".x", "index": "0"}, protocol.CodeResolveFailed},
			{map[string]string{"id": id + ".0.0", "index": "0"}, protocol.CodeResolveFailed},
		} {
			if _, err := f.run("mail.attached", c.params, ""); code(err) != c.want {
				t.Errorf("%v: %v, want %s", c.params, err, c.want)
			}
		}
		spec, _ := f.registry.Lookup("mail.attached")
		res, err := f.run("mail.attached", map[string]string{"id": id, "index": "0"}, "")
		if err != nil {
			t.Fatal(err)
		}
		var payload any
		_ = json.Unmarshal([]byte(mustJSON(t, res.Payload)), &payload)
		found := 0
		walkStrings(payload, false, spec.Trusted, func(s string, trusted bool) {
			if strings.Contains(s, marker) {
				found++
				if trusted {
					t.Errorf("%q is in a field marked trusted", s)
				}
			}
		})
		if found == 0 {
			t.Error("the subject is not in the answer")
		}
	}) {
		return
	}
	if !t.Run("an attachment larger than a piece comes as a download that joins up to it, and one that fits a piece comes inline", func(t *testing.T) {
		a, res := answer[mailcmd.AttachmentAnswer](f, "mail.attachment", map[string]string{"id": f.idOf("Large"), "index": "0"}, "")
		if a.Download == "" || a.Data != "" || a.Size != len(largeData) {
			t.Fatalf("answer %+v", a)
		}
		if len(mustJSON(t, res.Payload)) >= 1<<20 {
			t.Errorf("the answer is too large")
		}
		var got []byte
		for len(got) < a.Size {
			piece, _ := answer[transfer.DownloadAnswer](f, "transfer.download", map[string]string{"download": a.Download, "offset": strconv.Itoa(len(got))}, "")
			data, err := base64.StdEncoding.DecodeString(piece.Data)
			if err != nil || len(data) == 0 {
				t.Fatalf("a piece: %v", err)
			}
			got = append(got, data...)
		}
		if !bytes.Equal(got, largeData) {
			t.Error("the download did not arrive whole")
		}
		small, _ := answer[mailcmd.AttachmentAnswer](f, "mail.attachment", map[string]string{"id": f.idOf("Small"), "index": "0"}, "")
		if small.Download != "" || len(small.Data) != base64.StdEncoding.EncodedLen(protocol.TransferChunk) {
			t.Errorf("a piece's worth came as %+v", small.Download)
		}
	}) {
		return
	}
	if !t.Run("a read's log names the account and where the body came from, never the message's words", func(t *testing.T) {
		id := f.idOf("Lunch")
		_, first := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": id}, "")
		got := logFields(t, first.Log)
		if got["account"] != string(f.account.ID) || got["body"] != "fetched" {
			t.Fatalf("the first read's log %v", got)
		}
		for _, key := range []string{"fetch_ms", "wait_ms"} {
			if ms, ok := got[key].(int64); !ok || ms < 0 {
				t.Errorf("%s %v", key, got[key])
			}
		}
		_, again := answer[mailcmd.ReadAnswer](f, "mail.read", map[string]string{"id": id}, "")
		got = logFields(t, again.Log)
		if got["account"] != string(f.account.ID) || got["body"] != "held" {
			t.Fatalf("a held message's read log %v", got)
		}
		for _, key := range []string{"fetch_ms", "wait_ms"} {
			if _, ok := got[key]; ok {
				t.Errorf("a held body has %s: %v", key, got)
			}
		}
		for key, v := range got {
			if s, ok := v.(string); ok && (s == "Lunch" || s == "Shall we?") {
				t.Errorf("%s logs the message's text", key)
			}
		}
	}) {
		return
	}
	if !t.Run("a message the server marks phishing reads as one, its pictures never offered or fetched though its sender is listed, and the others carry no field", func(t *testing.T) {
		if _, err := f.run("mail.allow_pictures", map[string]string{"sender": "example.org"}, ""); err != nil {
			t.Fatal(err)
		}
		marked, _ := f.readOne("Marked")
		if !marked.Phishing || marked.PicturesAllowed || marked.PicturesAddress != "" || marked.PicturesDomain != "" {
			t.Errorf("marked: %+v", marked)
		}
		if unmarked, raw := f.readOne("Unmarked"); !unmarked.PicturesAllowed || strings.Contains(raw, `"phishing"`) {
			t.Errorf("unmarked: allowed %v, %s", unmarked.PicturesAllowed, raw)
		}
		if _, err := f.run("mail.allow_pictures", map[string]string{"message": f.idOf("Marked"), "domain": "yes"}, ""); err == nil {
			t.Error("a marked message's domain was taken")
		}
	}) {
		return
	}
	if !t.Run("a list message reads with its way out: a page, one click, or none", func(t *testing.T) {
		page, _ := f.readOne("Page")
		if page.Unsubscribe == nil || page.Unsubscribe.Kind != "link" || page.Unsubscribe.Link != "https://example.org/leave" ||
			page.Unsubscribe.List != "Weekly News" || page.Unsubscribe.Key != "news.example.org" {
			t.Fatalf("page: %+v", page.Unsubscribe)
		}
		if click, _ := f.readOne("Click"); click.Unsubscribe == nil || click.Unsubscribe.Kind != "oneClick" || click.Unsubscribe.Link != "" {
			t.Fatalf("one-click: %+v", click.Unsubscribe)
		}
		if _, raw := f.readOne("Plain"); strings.Contains(raw, `"unsubscribe"`) {
			t.Fatalf("plain carries unsubscribe: %s", raw)
		}
	}) {
		return
	}
	if !t.Run("a search for a person by all their addresses finds any of them, paged with one limit, their files too, and on the servers", func(t *testing.T) {
		cy := "cy@example.org,CY.EK@work.example.org"
		for _, c := range []struct {
			direction string
			want      []string
		}{
			{"from", []string{"From Cy at work", "From Cy"}},
			{"to", []string{"To Cy"}},
			{"", []string{"To Cy", "From Cy at work", "From Cy"}},
		} {
			params := map[string]string{"people": cy, "limit": "1", "query": "after:2026-01-01"}
			if c.direction != "" {
				params["direction"] = c.direction
			}
			if got := f.searchAll(params); !slices.Equal(got, c.want) {
				t.Errorf("direction %q: found %q, want %q", c.direction, got, c.want)
			}
		}
		for _, s := range []string{"From Cy", "From Anna"} {
			if _, err := f.run("mail.read", map[string]string{"id": f.idOf(s)}, ""); err != nil {
				t.Fatal(err)
			}
		}
		files, _ := answer[mailcmd.FilesAnswer](f, "mail.files", map[string]string{"people": cy, "direction": "from"}, "")
		if len(files.Files) != 1 || files.Files[0].Name != "report.pdf" {
			t.Errorf("their files %+v", files.Files)
		}
		if _, err := f.run("mail.search", map[string]string{"people": "Cy Ek"}, ""); code(err) != protocol.CodeResolveFailed {
			t.Errorf("a person named by no address: %v", err)
		}
		a, _ := answer[mailcmd.SearchAnswer](f, "mail.search", map[string]string{"people": cy, "direction": "from", "server": "yes"}, "")
		if got := subjectsOf(a.Messages); !slices.Contains(got, "From Cy long ago") || !slices.Contains(got, "From Cy at work long ago") || slices.Contains(got, "From Eva long ago") {
			t.Errorf("on the servers: %q", got)
		}
	}) {
		return
	}
	t.Run("the structured search params find what the language finds, typed words are words, and params narrow a query", func(t *testing.T) {
		day := base.AddDate(0, 0, -5).Format(time.DateOnly)
		for _, c := range []struct {
			params map[string]string
			query  string
		}{
			{map[string]string{"text": "report"}, "report"},
			{map[string]string{"unread": "yes"}, "is:unread"},
			{map[string]string{"unread": "no"}, "is:read"},
			{map[string]string{"flagged": "yes"}, "is:flagged"},
			{map[string]string{"attachment": "yes"}, "has:attachment"},
			{map[string]string{"before": day}, "before:" + day},
			{map[string]string{"text": "report", "before": day, "unread": "yes"}, "report before:" + day + " is:unread"},
			{map[string]string{"text": "10:30 meeting"}, `"10:30" meeting`},
			{map[string]string{"query": "folder:inbox", "text": "report"}, "folder:inbox report"},
		} {
			got, want := f.searchAll(c.params), f.searchAll(map[string]string{"query": c.query})
			if len(want) == 0 || !slices.Equal(got, want) {
				t.Errorf("%v found %q; %q finds %q", c.params, got, c.query, want)
			}
		}
		if got := f.searchAll(map[string]string{"text": "subject:Old lunch"}); len(got) != 0 {
			t.Errorf("typed words read as a key: %q", got)
		}
	})
}
