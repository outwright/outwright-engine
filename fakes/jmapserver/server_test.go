// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmapserver

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/wait"
)

const sample = "From: Ann <ann@example.org>\r\nTo: jk@example.org\r\nSubject: Hello\r\n" +
	"Date: Fri, 6 Nov 2026 10:00:00 +0000\r\nMessage-ID: <1@example.org>\r\n\r\nHi there.\r\n"

const both = "From: Bo <bo@example.org>\r\nTo: jk@example.org\r\nSubject: Both\r\n" +
	"Message-ID: <2@example.org>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=b\r\n\r\n" +
	"--b\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nPlain words.\r\n" +
	"--b\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Rich words.</p>\r\n--b--\r\n"

var mailUsing = []string{"urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail"}

func basic(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

// do makes one request signed in as the fake's account.
func do(t *testing.T, method, url, contentType string, body []byte) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", basic(User, Password))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

type session struct {
	Capabilities    map[string]json.RawMessage `json:"capabilities"`
	Accounts        map[string]json.RawMessage `json:"accounts"`
	PrimaryAccounts map[string]string          `json:"primaryAccounts"`
	Username        string                     `json:"username"`
	APIURL          string                     `json:"apiUrl"`
	DownloadURL     string                     `json:"downloadUrl"`
	UploadURL       string                     `json:"uploadUrl"`
	EventSourceURL  string                     `json:"eventSourceUrl"`
	State           string                     `json:"state"`
}

func readSession(t *testing.T, s *Server) session {
	t.Helper()
	resp := do(t, "GET", s.URL()+"/.well-known/jmap", "", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("session: HTTP %d", resp.StatusCode)
	}
	var out session
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// response is one method response: its name, arguments and call id.
type response struct {
	name string
	args map[string]json.RawMessage
	id   string
}

// api sends the method calls in one request and answers the method responses.
func api(t *testing.T, s *Server, calls ...[]any) []response {
	t.Helper()
	body, err := json.Marshal(map[string]any{"using": mailUsing, "methodCalls": calls})
	if err != nil {
		t.Fatal(err)
	}
	resp := do(t, "POST", readSession(t, s).APIURL, "application/json", body)
	if resp.StatusCode != 200 {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("api: HTTP %d %s", resp.StatusCode, data)
	}
	var root struct {
		MethodResponses [][]json.RawMessage `json:"methodResponses"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&root); err != nil {
		t.Fatal(err)
	}
	out := []response{}
	for _, r := range root.MethodResponses {
		if len(r) != 3 {
			t.Fatalf("a response of %d parts", len(r))
		}
		var one response
		if json.Unmarshal(r[0], &one.name) != nil || json.Unmarshal(r[1], &one.args) != nil || json.Unmarshal(r[2], &one.id) != nil {
			t.Fatalf("response %s", r)
		}
		out = append(out, one)
	}
	return out
}

func str(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return s
}

func strs(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var s []string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return s
}

func emailState(t *testing.T, s *Server) string {
	t.Helper()
	r := api(t, s, []any{"Email/get", map[string]any{"accountId": AccountID, "ids": []string{}}, "0"})
	return str(t, r[0].args["state"])
}

// TestTheJMAPFake is the fake JMAP server, one server and one account: the session and who may
// sign in, changes since a state, back references, blobs, import, the event source, states it
// forgets and the limits it keeps to.
func TestTheJMAPFake(t *testing.T) {
	s := New(t)

	if !t.Run("the session says what the server offers and only the password or a token signs in", func(t *testing.T) {
		got := readSession(t, s)
		var core struct {
			MaxConcurrentRequests int `json:"maxConcurrentRequests"`
			MaxCallsInRequest     int `json:"maxCallsInRequest"`
			MaxObjectsInGet       int `json:"maxObjectsInGet"`
			MaxSizeUpload         int `json:"maxSizeUpload"`
		}
		if err := json.Unmarshal(got.Capabilities["urn:ietf:params:jmap:core"], &core); err != nil {
			t.Fatal(err)
		}
		if core.MaxConcurrentRequests <= 0 || core.MaxCallsInRequest <= 0 || core.MaxObjectsInGet <= 0 || core.MaxSizeUpload <= 0 {
			t.Fatalf("core %+v", core)
		}
		if _, ok := got.Capabilities["urn:ietf:params:jmap:mail"]; !ok {
			t.Fatal("no mail capability")
		}
		if got.PrimaryAccounts["urn:ietf:params:jmap:mail"] != AccountID || got.Accounts[AccountID] == nil || got.Username != User {
			t.Fatalf("accounts %v %v %q", got.PrimaryAccounts, got.Accounts, got.Username)
		}
		for _, u := range []string{got.APIURL, got.DownloadURL, got.UploadURL, got.EventSourceURL} {
			if !strings.HasPrefix(u, s.URL()+"/") {
				t.Fatalf("%q is not on %s", u, s.URL())
			}
		}
		if !strings.Contains(got.DownloadURL, "{blobId}") || !strings.Contains(got.EventSourceURL, "{types}") || got.State == "" {
			t.Fatalf("templates %q %q, state %q", got.DownloadURL, got.EventSourceURL, got.State)
		}

		// Nobody signs in without the password; a token signs in once accepted.
		req, _ := http.NewRequest("GET", s.URL()+"/.well-known/jmap", nil)
		req.Header.Set("Authorization", basic(User, "wrong"))
		if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 401 {
			t.Fatalf("a wrong password: %v %v", resp, err)
		}
		s.AcceptToken("token-1")
		req.Header.Set("Authorization", "Bearer token-1")
		if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
			t.Fatalf("a token: %v %v", resp, err)
		}
	}) {
		return
	}
	if !t.Run("email changes since a state say what was created, updated and destroyed", func(t *testing.T) {
		first := s.Deliver("Inbox", []byte(sample))
		second := s.Deliver("Inbox", []byte(sample))
		since := emailState(t, s)
		third := s.Deliver("Inbox", []byte(sample))
		r := api(t, s,
			[]any{"Email/set", map[string]any{"accountId": AccountID, "update": map[string]any{first: map[string]any{"keywords/$seen": true}},
				"destroy": []string{second}}, "0"})
		if r[0].name != "Email/set" {
			t.Fatalf("set: %s %v", r[0].name, r[0].args)
		}
		s.ForgetRequests()
		r = api(t, s, []any{"Email/changes", map[string]any{"accountId": AccountID, "sinceState": since}, "0"})
		if r[0].name != "Email/changes" {
			t.Fatalf("changes: %s %v", r[0].name, r[0].args)
		}
		if got := strs(t, r[0].args["created"]); !slices.Equal(got, []string{third}) {
			t.Fatalf("created %v", got)
		}
		if got := strs(t, r[0].args["updated"]); !slices.Equal(got, []string{first}) {
			t.Fatalf("updated %v", got)
		}
		if got := strs(t, r[0].args["destroyed"]); !slices.Equal(got, []string{second}) {
			t.Fatalf("destroyed %v", got)
		}
		if str(t, r[0].args["oldState"]) != since || str(t, r[0].args["newState"]) != emailState(t, s) {
			t.Fatalf("states %v", r[0].args)
		}
		if got := s.Requests(); !slices.Contains(got, "Email/changes") {
			t.Fatalf("requests %v", got)
		}

		// maxChanges cuts the answer and says there is more.
		r = api(t, s, []any{"Email/changes", map[string]any{"accountId": AccountID, "sinceState": since, "maxChanges": 1}, "0"})
		var more bool
		if json.Unmarshal(r[0].args["hasMoreChanges"], &more) != nil || !more || str(t, r[0].args["newState"]) == emailState(t, s) {
			t.Fatalf("cut: %v", r[0].args)
		}

		// The mailboxes' counts changed with them.
		r = api(t, s, []any{"Mailbox/changes", map[string]any{"accountId": AccountID, "sinceState": "0"}, "0"})
		if r[0].name != "Mailbox/changes" {
			t.Fatalf("mailbox changes: %s %v", r[0].name, r[0].args)
		}
	}) {
		return
	}
	if !t.Run("back references carry one call's result into the next", func(t *testing.T) {
		id := s.Deliver("Reports", []byte(sample))
		s.Deliver("Elsewhere", []byte(sample))
		inbox := s.MailboxID("Reports")
		r := api(t, s,
			[]any{"Email/query", map[string]any{"accountId": AccountID, "filter": map[string]any{"inMailbox": inbox}}, "q"},
			[]any{"Email/get", map[string]any{"accountId": AccountID, "properties": []string{"id", "subject", "mailboxIds"},
				"#ids": map[string]any{"resultOf": "q", "name": "Email/query", "path": "/ids"}}, "g"},
			[]any{"Mailbox/get", map[string]any{"accountId": AccountID, "#ids": map[string]any{"resultOf": "g", "name": "Email/get",
				"path": "/list/*/mailboxIds"}}, "m"},
			[]any{"Email/get", map[string]any{"accountId": AccountID,
				"#ids": map[string]any{"resultOf": "q", "name": "Email/get", "path": "/ids"}}, "wrong"})
		if r[1].name != "Email/get" {
			t.Fatalf("get: %s %v", r[1].name, r[1].args)
		}
		var list []struct {
			ID      string `json:"id"`
			Subject string `json:"subject"`
		}
		if json.Unmarshal(r[1].args["list"], &list) != nil || len(list) != 1 || list[0].ID != id || list[0].Subject != "Hello" {
			t.Fatalf("list %s", r[1].args["list"])
		}
		// mailboxIds is an object, so what the path gives is no list of ids.
		if r[2].name != "error" || str(t, r[2].args["type"]) != "invalidArguments" {
			t.Fatalf("a path to an object: %s %v", r[2].name, r[2].args)
		}
		if r[3].name != "error" || str(t, r[3].args["type"]) != "invalidResultReference" || r[3].id != "wrong" {
			t.Fatalf("a wrong name: %s %v", r[3].name, r[3].args)
		}

		// A wildcard path through a list flattens the arrays it finds.
		r = api(t, s,
			[]any{"Mailbox/get", map[string]any{"accountId": AccountID}, "a"},
			[]any{"Mailbox/get", map[string]any{"accountId": AccountID, "properties": []string{"name"},
				"#ids": map[string]any{"resultOf": "a", "name": "Mailbox/get", "path": "/list/*/id"}}, "b"})
		var mailboxes []json.RawMessage
		var all []json.RawMessage
		if r[1].name != "Mailbox/get" || json.Unmarshal(r[1].args["list"], &mailboxes) != nil ||
			json.Unmarshal(r[0].args["list"], &all) != nil || len(mailboxes) != len(all) || len(all) < 2 {
			t.Fatalf("wildcard: %s %v", r[1].name, r[1].args)
		}
	}) {
		return
	}
	if !t.Run("a blob uploaded comes back, and a message's blob is its raw form", func(t *testing.T) {
		got := readSession(t, s)
		upload := strings.ReplaceAll(got.UploadURL, "{accountId}", AccountID)
		resp := do(t, "POST", upload, "application/octet-stream", []byte("some bytes"))
		var blob struct {
			AccountID string `json:"accountId"`
			BlobID    string `json:"blobId"`
			Type      string `json:"type"`
			Size      int    `json:"size"`
		}
		if resp.StatusCode != 201 || json.NewDecoder(resp.Body).Decode(&blob) != nil || blob.BlobID == "" || blob.Size != 10 ||
			blob.AccountID != AccountID || blob.Type != "application/octet-stream" {
			t.Fatalf("upload: HTTP %d %+v", resp.StatusCode, blob)
		}
		download := func(blobID, accept string) *http.Response {
			u := strings.NewReplacer("{accountId}", AccountID, "{blobId}", blobID, "{name}", "file", "{type}", accept).Replace(got.DownloadURL)
			return do(t, "GET", u, "", nil)
		}
		resp = download(blob.BlobID, "text/plain")
		data, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || string(data) != "some bytes" || resp.Header.Get("Content-Type") != "text/plain" {
			t.Fatalf("download: HTTP %d %q %q", resp.StatusCode, data, resp.Header.Get("Content-Type"))
		}

		// A delivered message's blob is its raw form.
		id := s.Deliver("Inbox", []byte(sample))
		r := api(t, s, []any{"Email/get", map[string]any{"accountId": AccountID, "ids": []string{id}, "properties": []string{"blobId", "size"}}, "0"})
		var list []struct {
			BlobID string `json:"blobId"`
			Size   int    `json:"size"`
		}
		if json.Unmarshal(r[0].args["list"], &list) != nil || len(list) != 1 || list[0].Size != len(sample) {
			t.Fatalf("get %v", r[0].args)
		}
		resp = download(list[0].BlobID, "message/rfc822")
		data, _ = io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || string(data) != sample {
			t.Fatalf("raw: HTTP %d %q", resp.StatusCode, data)
		}
		if resp = download("Bnothing", "text/plain"); resp.StatusCode != 404 {
			t.Fatalf("an unknown blob: HTTP %d", resp.StatusCode)
		}
	}) {
		return
	}
	if !t.Run("an import files a message in a mailbox with its keywords and body parts", func(t *testing.T) {
		got := readSession(t, s)
		resp := do(t, "POST", strings.ReplaceAll(got.UploadURL, "{accountId}", AccountID), "message/rfc822", []byte(both))
		var blob struct {
			BlobID string `json:"blobId"`
		}
		if resp.StatusCode != 201 || json.NewDecoder(resp.Body).Decode(&blob) != nil {
			t.Fatalf("upload: HTTP %d", resp.StatusCode)
		}
		drafts := s.MailboxID("Drafts")
		r := api(t, s,
			[]any{"Email/import", map[string]any{"accountId": AccountID, "emails": map[string]any{
				"k1": map[string]any{"blobId": blob.BlobID, "mailboxIds": map[string]bool{drafts: true}, "keywords": map[string]bool{"$draft": true, "$seen": true}},
				"k2": map[string]any{"blobId": "Bnothing", "mailboxIds": map[string]bool{drafts: true}}}}, "0"},
			[]any{"Email/get", map[string]any{"accountId": AccountID, "ids": []string{"#k1"}, "fetchTextBodyValues": true,
				"properties": []string{"mailboxIds", "keywords", "bodyStructure", "textBody", "htmlBody", "bodyValues", "subject"}}, "1"},
			[]any{"Email/query", map[string]any{"accountId": AccountID, "filter": map[string]any{"inMailbox": drafts}}, "2"})
		var created map[string]struct {
			ID     string `json:"id"`
			BlobID string `json:"blobId"`
		}
		var not map[string]struct {
			Type string `json:"type"`
		}
		if r[0].name != "Email/import" || json.Unmarshal(r[0].args["created"], &created) != nil ||
			json.Unmarshal(r[0].args["notCreated"], &not) != nil {
			t.Fatalf("import: %s %v", r[0].name, r[0].args)
		}
		id := created["k1"].ID
		if id == "" || created["k1"].BlobID != blob.BlobID || not["k2"].Type != "blobNotFound" {
			t.Fatalf("created %v, not %v", created, not)
		}
		var emails []struct {
			MailboxIDs    map[string]bool `json:"mailboxIds"`
			Keywords      map[string]bool `json:"keywords"`
			Subject       string          `json:"subject"`
			BodyStructure struct {
				Type     string `json:"type"`
				SubParts []struct {
					Type string `json:"type"`
				} `json:"subParts"`
			} `json:"bodyStructure"`
			TextBody   []struct{ PartID string } `json:"textBody"`
			HTMLBody   []struct{ PartID string } `json:"htmlBody"`
			BodyValues map[string]struct {
				Value string `json:"value"`
			} `json:"bodyValues"`
		}
		if json.Unmarshal(r[1].args["list"], &emails) != nil || len(emails) != 1 {
			t.Fatalf("get: %s %v", r[1].name, r[1].args)
		}
		e := emails[0]
		if !e.MailboxIDs[drafts] || len(e.MailboxIDs) != 1 || !e.Keywords["$draft"] || !e.Keywords["$seen"] || e.Subject != "Both" {
			t.Fatalf("filed %+v", e)
		}
		if e.BodyStructure.Type != "multipart/alternative" || len(e.BodyStructure.SubParts) != 2 || len(e.TextBody) != 1 || len(e.HTMLBody) != 1 {
			t.Fatalf("structure %+v", e)
		}
		if text := e.BodyValues[e.TextBody[0].PartID].Value; !strings.Contains(text, "Plain words.") {
			t.Fatalf("text %q", text)
		}
		if _, ok := e.BodyValues[e.HTMLBody[0].PartID]; ok && e.HTMLBody[0].PartID != e.TextBody[0].PartID {
			t.Fatal("the html body value was not asked for")
		}
		if ids := strs(t, r[2].args["ids"]); !slices.Equal(ids, []string{id}) {
			t.Fatalf("query %v", ids)
		}
		held := 0
		for _, e := range s.Emails() {
			if e.ID == id && slices.Equal(e.MailboxIDs, []string{drafts}) {
				held++
			}
		}
		if held != 1 {
			t.Fatalf("the server holds %d copies of the import in Drafts", held)
		}
	}) {
		return
	}
	if !t.Run("the event source tells a state change and ends after it", func(t *testing.T) {
		template := readSession(t, s).EventSourceURL
		url := strings.NewReplacer("{types}", "*", "{closeafter}", "state", "{ping}", "0").Replace(template)
		req, _ := http.NewRequestWithContext(wait.Context(t), "GET", url, nil)
		req.Header.Set("Authorization", basic(User, Password))
		req.Header.Set("Accept", "text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			t.Fatalf("HTTP %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
		}
		wait.Until(t, "the stream is open", func() bool { return s.OpenEventSources() > 0 })
		s.Deliver("Inbox", []byte(sample))
		state := emailState(t, s)

		var event, data string
		lines := bufio.NewScanner(resp.Body)
		for lines.Scan() {
			line := lines.Text()
			if v, ok := strings.CutPrefix(line, "event:"); ok {
				event = strings.TrimSpace(v)
			}
			if v, ok := strings.CutPrefix(line, "data:"); ok {
				data = strings.TrimSpace(v)
			}
			if line == "" && event == "state" {
				break
			}
		}
		var change struct {
			Type    string                       `json:"@type"`
			Changed map[string]map[string]string `json:"changed"`
		}
		if event != "state" || json.Unmarshal([]byte(data), &change) != nil || change.Type != "StateChange" ||
			change.Changed[AccountID]["Email"] != state {
			t.Fatalf("event %q data %q", event, data)
		}
		// closeafter=state: the server ends the stream after the event.
		if rest, err := io.ReadAll(resp.Body); err != nil || strings.Contains(string(rest), "event: state") {
			t.Fatalf("after the event: %q %v", rest, err)
		}
	}) {
		return
	}
	if !t.Run("a state the server forgot cannot calculate changes", func(t *testing.T) {
		s.Deliver("Inbox", []byte(sample))
		since := emailState(t, s)
		r := api(t, s, []any{"Mailbox/get", map[string]any{"accountId": AccountID, "ids": []string{}}, "0"})
		mailboxSince := str(t, r[0].args["state"])
		s.Deliver("Inbox", []byte(sample))
		s.ForgetStates()
		r = api(t, s,
			[]any{"Email/changes", map[string]any{"accountId": AccountID, "sinceState": since}, "0"},
			[]any{"Mailbox/changes", map[string]any{"accountId": AccountID, "sinceState": mailboxSince}, "1"},
			[]any{"Email/changes", map[string]any{"accountId": AccountID, "sinceState": "not a state"}, "2"})
		for _, one := range r {
			if one.name != "error" || str(t, one.args["type"]) != "cannotCalculateChanges" {
				t.Fatalf("%s: %s %v", one.id, one.name, one.args)
			}
		}
		now := emailState(t, s)
		r = api(t, s, []any{"Email/changes", map[string]any{"accountId": AccountID, "sinceState": now}, "0"})
		if r[0].name != "Email/changes" || len(strs(t, r[0].args["created"])) != 0 {
			t.Fatalf("from now: %s %v", r[0].name, r[0].args)
		}
	}) {
		return
	}
	t.Run("the limits are kept to", func(t *testing.T) {
		got := readSession(t, s)
		s.SetLimits(Limits{MaxConcurrentRequests: 2, MaxCallsInRequest: 3, MaxObjectsInGet: 2})
		// The limits are kept to: a fourth call in one request, a third id in one get.
		body, _ := json.Marshal(map[string]any{"using": mailUsing, "methodCalls": [][]any{
			{"Mailbox/get", map[string]any{"accountId": AccountID}, "0"}, {"Mailbox/get", map[string]any{"accountId": AccountID}, "1"},
			{"Mailbox/get", map[string]any{"accountId": AccountID}, "2"}, {"Mailbox/get", map[string]any{"accountId": AccountID}, "3"}}})
		resp := do(t, "POST", got.APIURL, "application/json", body)
		var problem struct {
			Type  string `json:"type"`
			Limit string `json:"limit"`
		}
		if resp.StatusCode != 400 || json.NewDecoder(resp.Body).Decode(&problem) != nil ||
			problem.Type != "urn:ietf:params:jmap:error:limit" || problem.Limit != "maxCallsInRequest" {
			t.Fatalf("four calls: HTTP %d %+v", resp.StatusCode, problem)
		}
		ids := []string{s.Deliver("Inbox", []byte(sample)), s.Deliver("Inbox", []byte(sample)), s.Deliver("Inbox", []byte(sample))}
		r := api(t, s, []any{"Email/get", map[string]any{"accountId": AccountID, "ids": ids}, "0"})
		if r[0].name != "error" || str(t, r[0].args["type"]) != "requestTooLarge" {
			t.Fatalf("three ids: %s %v", r[0].name, r[0].args)
		}

		// The session says the limits it keeps to.
		var core struct {
			MaxConcurrentRequests int `json:"maxConcurrentRequests"`
			MaxCallsInRequest     int `json:"maxCallsInRequest"`
			MaxObjectsInGet       int `json:"maxObjectsInGet"`
		}
		if err := json.Unmarshal(readSession(t, s).Capabilities["urn:ietf:params:jmap:core"], &core); err != nil {
			t.Fatal(err)
		}
		if core.MaxConcurrentRequests != 2 || core.MaxCallsInRequest != 3 || core.MaxObjectsInGet != 2 {
			t.Fatalf("core %+v", core)
		}
	})
}
