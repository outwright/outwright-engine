// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graph

import (
	"bytes"
	"math"
	"slices"
	"strings"
	"testing"
)

// graphPageSeeds are FuzzGraphPage's seeds, run as unit cases by TestGraphPageSeeds.
func graphPageSeeds(_ testing.TB, add func(data []byte)) {
	for _, seed := range []string{
		`{"value":[{"id":"c1","@odata.etag":"e","givenName":"A","emailAddresses":[{"address":"a@example.org","name":"A"}]}],"@odata.nextLink":"https://graph.example.org/v1.0/me/contacts?$skip=2"}`,
		`{"value":[{"id":"e1","type":"occurrence","seriesMasterId":"s","changeKey":"ck","originalStart":"2026-03-02T08:00:00Z"}]}`,
		`{"value":[{"id":"s1","resource":"me/messages","changeType":"created","notificationUrl":"https://a/b","expirationDateTime":"2026-11-20T18:23:45.9356913Z"}]}`,
		`{"id":"e","@odata.etag":"W/\"1\"","responseRequested":false}`,
		`{"@odata.nextLink":7}`, `[]`, `null`, ``,
	} {
		add([]byte(seed))
	}
}

func TestGraphPageSeeds(t *testing.T) {
	graphPageSeeds(t, func(data []byte) { checkGraphPage(t, data) })
}

func checkGraphPage(t *testing.T, data []byte) {
	contacts, _, _ := contactPage(data)
	for _, c := range contacts {
		if c.ID == "" || c.ETag == "" || len([]rune(c.ID)) > maxID || len(c.Fields.Emails) > maxEmails ||
			len(c.Fields.BusinessPhones) > maxList || len(c.Fields.HomePhones) > maxList {
			t.Fatalf("contact past its caps: %d emails", len(c.Fields.Emails))
		}
	}
	_, _ = parseContact(data)
	_, _ = FieldsOf(data)
	_, _ = FullNote(data, "")
	_, _ = nextLink(data)
	if entries, err := entries(data); err == nil {
		for _, e := range entries {
			_, _ = stub(e)
			_, _ = Instant(e["originalStart"])
			_, _ = hexColor(e["hexColor"])
		}
	}
	_, _ = ParseEvent(data)
	_ = WantsResponse(data)
}

// mailMessagesSeeds are FuzzMailMessages's seeds, run as unit cases by TestMailMessagesSeeds.
func mailMessagesSeeds(_ testing.TB, add func(data []byte)) {
	for _, seed := range []string{
		`{"value":[{"id":"m1","parentFolderId":"f","subject":"s","from":{"emailAddress":{"name":"Bo","address":"bo@example.org"}},"toRecipients":[{"emailAddress":{"address":"a@example.org"}}],"receivedDateTime":"2026-11-20T09:00:00Z","isRead":true,"flag":{"flagStatus":"flagged"}}],"@odata.nextLink":"https://graph.example.org/v1.0/x"}`,
		`{"value":[{"id":7}]}`, `{"value":null}`, `[]`, ``,
	} {
		add([]byte(seed))
	}
}

func TestMailMessagesSeeds(t *testing.T) {
	mailMessagesSeeds(t, func(data []byte) { checkMailMessages(t, data) })
}

func checkMailMessages(t *testing.T, data []byte) {
	messages, _, _ := messagePage(data)
	for _, m := range messages {
		mailWithinCaps(t, m)
	}
}

// mailDeltaSeeds are FuzzMailDelta's seeds, run as unit cases by TestMailDeltaSeeds.
func mailDeltaSeeds(_ testing.TB, add func(data []byte)) {
	for _, seed := range []string{
		`{"value":[{"id":"m1","subject":"s"},{"id":"m2","@removed":{"reason":"deleted"}}],"@odata.deltaLink":"https://graph.example.org/v1.0/d"}`,
		`{"value":[],"@odata.nextLink":"https://graph.example.org/v1.0/n"}`, `{"@odata.deltaLink":1}`, `{}`, ``,
	} {
		add([]byte(seed))
	}
}

func TestMailDeltaSeeds(t *testing.T) {
	mailDeltaSeeds(t, func(data []byte) { checkMailDelta(t, data) })
}

func checkMailDelta(t *testing.T, data []byte) {
	delta, err := deltaPage(data)
	if err != nil {
		return
	}
	for _, m := range delta.Changed {
		mailWithinCaps(t, m)
	}
	for _, id := range delta.Removed {
		if id == "" || len([]rune(id)) > maxID {
			t.Fatalf("removed id %q", id)
		}
	}
	if len(delta.Next) > maxLink || len(delta.Delta) > maxLink {
		t.Fatal("a link past its cap")
	}
}

// mailBatchSeeds are FuzzMailBatch's seeds, run as unit cases by TestMailBatchSeeds.
func mailBatchSeeds(_ testing.TB, add func(data []byte)) {
	for _, seed := range []string{
		`{"responses":[{"id":"0","status":200,"body":{"id":"m","internetMessageHeaders":[{"name":"Subject","value":"a\r\nb"}]}},{"id":"1","status":429,"headers":{"Retry-After":"9"}}]}`,
		`{"responses":[{"id":"x","status":"200"}]}`, `{"responses":{}}`, `null`, ``,
	} {
		add([]byte(seed))
	}
}

func TestMailBatchSeeds(t *testing.T) {
	mailBatchSeeds(t, func(data []byte) { checkMailBatch(t, data) })
}

func checkMailBatch(t *testing.T, data []byte) {
	answers, err := batchAnswers(data, 20)
	if err != nil {
		return
	}
	if len(answers) > 20 {
		t.Fatalf("%d answers", len(answers))
	}
	for _, a := range answers {
		block := headerBlock(a.body)
		if len(block) > maxHeaderBytes+2 || bytes.ContainsRune(block, 0) {
			t.Fatalf("header block of %d bytes", len(block))
		}
		if lines := bytes.Count(block, []byte("\n")); lines > maxHeaders || bytes.Count(block, []byte("\r")) != lines {
			t.Fatalf("%d lines", lines)
		}
		if m, ok := mailMessage(a.body); ok {
			mailWithinCaps(t, m)
		}
	}
}

// graphErrorBodySeeds are FuzzGraphErrorBody's seeds, run as unit cases by TestGraphErrorBodySeeds.
func graphErrorBodySeeds(_ testing.TB, add func(data []byte)) {
	for _, seed := range []string{
		`{"error":{"code":"SyncStateNotFound","message":"x"}}`, `{"error":{"code":7}}`, `{"error":"x"}`, ``,
	} {
		add([]byte(seed))
	}
}

func TestGraphErrorBodySeeds(t *testing.T) {
	graphErrorBodySeeds(t, func(data []byte) { checkGraphErrorBody(t, data) })
}

func checkGraphErrorBody(t *testing.T, data []byte) {
	code := errorCode(data)
	if len(code) > maxErrorCode || strings.Trim(code, codeChars) != "" {
		t.Fatalf("code %q", code)
	}
}

// mailWriteAnswersSeeds are FuzzMailWriteAnswers's seeds, run as unit cases by
// TestMailWriteAnswersSeeds.
func mailWriteAnswersSeeds(_ testing.TB, add func(data []byte)) {
	for _, seed := range []string{
		`{"id":"m1","parentFolderId":"f"}`, `{"id":"f1","displayName":"Projects","parentFolderId":"root"}`,
		`{"uploadUrl":"https://outlook.office.com/api/v2.0/Users/x/Messages/y/AttachmentSessions/z?authtoken=t","nextExpectedRanges":["0-"]}`,
		`{"id":7}`, `{"uploadUrl":"::"}`, `[]`, `null`, ``,
	} {
		add([]byte(seed))
	}
}

func TestMailWriteAnswersSeeds(t *testing.T) {
	mailWriteAnswersSeeds(t, func(data []byte) { checkMailWriteAnswers(t, data) })
}

func checkMailWriteAnswers(t *testing.T, data []byte) {
	if id, err := answerID(data); err == nil && (id == "" || len([]rune(id)) > maxID) {
		t.Fatalf("id %q", id)
	}
	if folder, err := createdFolder(data, "p"); err == nil &&
		(folder.ID == "" || len([]rune(folder.ID)) > maxID || len([]rune(folder.DisplayName)) > maxFolderName) {
		t.Fatalf("folder past its caps: %q", folder.ID)
	}
	if u, err := uploadURL(data); err == nil && (u == nil || len(u.String()) > 3*maxLink) {
		t.Fatal("upload URL past its cap")
	}
}

// mailFoldersSeeds are FuzzMailFolders's seeds, run as unit cases by TestMailFoldersSeeds.
func mailFoldersSeeds(_ testing.TB, add func(data []byte)) {
	for _, seed := range []string{
		`{"value":[{"id":"f1","displayName":"Inbox","parentFolderId":"root","childFolderCount":2}]}`,
		`{"value":[{"id":"","childFolderCount":-1}]}`, `{"value":[1,2]}`, ``,
	} {
		add([]byte(seed))
	}
}

func TestMailFoldersSeeds(t *testing.T) {
	mailFoldersSeeds(t, func(data []byte) { checkMailFolders(t, data) })
}

func checkMailFolders(t *testing.T, data []byte) {
	folders, _, _ := folderEntries(data)
	for _, f := range folders {
		if f.ID == "" || len([]rune(f.ID)) > maxID || len([]rune(f.DisplayName)) > maxFolderName {
			t.Fatalf("folder past its caps: %q", f.ID)
		}
	}
}

// mailWithinCaps fails t when a message read is past a cap.
func mailWithinCaps(t *testing.T, m MailMessage) {
	t.Helper()
	if m.ID == "" || len([]rune(m.ID)) > maxID || len(m.To) > maxRecipients || len(m.Cc) > maxRecipients ||
		len([]rune(m.Subject)) > maxSubject || len([]rune(m.Preview)) > maxPreview ||
		len([]rune(m.InternetMessageID)) > maxMessageID {
		t.Fatalf("message past its caps: %d to, %d cc", len(m.To), len(m.Cc))
	}
}

// fileListingSeeds are FuzzFileListing's seeds, run as unit cases by TestFileListingSeeds.
func fileListingSeeds(_ testing.TB, add func(data []byte)) {
	for _, seed := range []string{
		`{"value":[{"id":"a1","name":"data.bin"},{"id":"","name":"data.bin"}]}`, `{"value":[{"id":7,"name":"data.bin"},{"name":7}]}`,
		`{"value":null}`, `[]`, ``,
	} {
		add([]byte(seed))
	}
}

func TestFileListingSeeds(t *testing.T) {
	fileListingSeeds(t, func(data []byte) { checkFileListing(t, data) })
}

func checkFileListing(t *testing.T, data []byte) {
	id, ok, err := fileNamed(data, "data.bin")
	if ok != (id != "") || (err != nil && ok) || len([]rune(id)) > maxID {
		t.Fatalf("%q %v %v", id, ok, err)
	}
}

// folderMessagesSeeds are FuzzFolderMessages's seeds, run as unit cases by
// TestFolderMessagesSeeds.
func folderMessagesSeeds(_ testing.TB, add func(data []byte)) {
	for _, seed := range []string{
		`{"value":[{"id":"f1","displayName":"ov-start-1","totalItemCount":2,"messages":[{"id":"m1"},{"id":""},7]}],"@odata.nextLink":"https://graph.example.org/v1.0/me/mailFolders?$skip=1"}`,
		`{"value":[{"id":"f2","totalItemCount":-1e300,"messages":{}}]}`, `{"value":[{"id":"f3","totalItemCount":1e300}]}`,
		`{"value":[1],"@odata.nextLink":7}`, ``,
	} {
		add([]byte(seed))
	}
}

func TestFolderMessagesSeeds(t *testing.T) {
	folderMessagesSeeds(t, func(data []byte) { checkFolderMessages(t, data) })
}

func checkFolderMessages(t *testing.T, data []byte) {
	folders, _, err := folderMessagesPage(data)
	if err != nil && len(folders) != 0 {
		t.Fatalf("folders with an error: %v", err)
	}
	for _, f := range folders {
		if f.ID == "" || len([]rune(f.ID)) > maxID || len([]rune(f.Name)) > maxFolderName || f.Total < 0 || f.Total > math.MaxInt32 ||
			slices.ContainsFunc(f.Messages, func(id string) bool { return id == "" || len([]rune(id)) > maxID }) {
			t.Fatalf("a folder past its caps: %+v", f)
		}
	}
}
