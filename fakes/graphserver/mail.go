// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graphserver

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	netmail "net/mail"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The mail half: folders me/mailFolders/<id> (or a well-known name), their child folders, messages
// me/messages/<id> with their MIME at /$value, a folder's delta, older mail and search under
// me/mailFolders/<id>/messages, and $batch. Every change to a message bumps a change counter; a
// delta link's token names the counter it was made at, and the next delta gives what changed
// after it, removals as @removed.

// MailFolder is a mail folder the fake holds: Parent is its parent's id ("" at the top),
// WellKnown its well-known name or "".
type MailFolder struct{ Name, Parent, WellKnown string }

// MailMessage is a message the fake holds. From, To, Cc and Bcc are addresses; Headers nil is a
// message Graph gives no internetMessageHeaders for. Body is a draft made as JSON's body content.
// Type is Graph's @odata.type for a message of a derived type (a meeting message is
// "#microsoft.graph.eventMessageRequest" and the like), "" for an ordinary message.
type MailMessage struct {
	Subject, From, InternetMessageID, ConversationID, Preview string
	Type                                                      string
	Body                                                      string
	To, Cc, Bcc                                               []string
	Received                                                  time.Time
	IsRead, Flagged, HasAttachments, IsDraft                  bool
	Headers                                                   [][2]string
	MIME                                                      []byte
	Attachments                                               []MailAttachment
}

// MailAttachment is a file attached to a message the fake holds.
type MailAttachment struct {
	Name, ContentType string
	Data              []byte
}

// SentMail is what was sent: the MIME of a sendMail, or the draft a send sent.
type SentMail struct {
	MIME    []byte
	Message MailMessage
}

// upload is an upload session: the message and attachment it fills, and what arrived so far.
type upload struct {
	message string
	file    MailAttachment
	size    int
}

// Failure is a failure the next request answers: its status, the error body's code ("" for no
// body), and a Retry-After header ("" for none).
type Failure struct {
	Status           int
	Code, RetryAfter string
}

type heldFolder struct {
	id string
	MailFolder
}

type heldMail struct {
	id, folder string
	change     int
	MailMessage
}

// tombstone is a message gone from a folder; received is the message's, so a delta filtered to a
// window tells only the removals of messages in it, as Graph's does.
type tombstone struct {
	id, folder string
	change     int
	received   time.Time
}

type mail struct {
	mailFolders     []heldFolder
	messages        []*heldMail
	tombstones      []tombstone
	mailChange      int
	mailCounter     int
	mailPageSize    int
	batchThrottle   int
	batchRetryAfter string
	// subFailures are the failures the next $batch sub-request about a message answers, by its id.
	subFailures map[string][]Failure
	sent        []SentMail
	uploads     map[string]*upload
	// uploadHost, when set, is the host upload sessions name (https, no port).
	uploadHost string
	// refuseSend is the failures the next sends answer, in order, each sending nothing.
	refuseSend []Failure
	// loseSend: the next send is neither carried out nor answered.
	loseSend bool
	// outboxHolds: a send's copy waits in the Outbox, not yet in Sent Items.
	outboxHolds bool
	// copiesHeld: a send's copy is in no folder yet (held), until ReleaseSentCopies.
	copiesHeld bool
	heldCopies []*heldMail
	// afterSend is the failure the next send answers after it was carried out.
	afterSend *Failure
}

// HoldSentCopies has every send's copy show in no folder (neither the Outbox nor Sent Items)
// until ReleaseSentCopies, as when Graph has taken a message but not yet filed it anywhere.
func (s *Server) HoldSentCopies() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.copiesHeld = true
}

// ReleaseSentCopies files the copies held in Sent Items, and files later ones at once.
func (s *Server) ReleaseSentCopies() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.copiesHeld = false
	for _, m := range s.heldCopies {
		if sent := s.sentFolder(); sent != nil {
			s.mailChange++
			m.folder, m.change = sent.id, s.mailChange
			s.messages = append(s.messages, m)
		}
	}
	s.heldCopies = nil
}

// FailAfterNextSend makes the next send carried out and then answer f, as a server failing after
// it took the message.
func (s *Server) FailAfterNextSend(f Failure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterSend = &f
}

// file files a send's copy: held, or in the Outbox or Sent Items.
func (s *Server) file(m *heldMail) {
	if s.copiesHeld {
		s.messages = slices.DeleteFunc(s.messages, func(o *heldMail) bool { return o == m })
		s.heldCopies = append(s.heldCopies, m)
		return
	}
	if sent := s.sentFolder(); sent != nil {
		s.mailChange++
		m.folder, m.change = sent.id, s.mailChange
		if !slices.Contains(s.messages, m) {
			s.messages = append(s.messages, m)
		}
	}
}

// LoseNextSend makes the next send (sendMail, or a draft's send) reach nothing: it is neither
// carried out nor answered, as when the connection drops on the way.
func (s *Server) LoseNextSend() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loseSend = true
}

// SendsWaitInOutbox has every send's copy wait in the Outbox from now on, as Graph's does before
// it has passed it to Sent Items.
func (s *Server) SendsWaitInOutbox() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outboxHolds = true
}

// sentFolder is where a send's copy goes: Sent Items, or the Outbox while sends wait there.
func (s *Server) sentFolder() *heldFolder {
	if s.outboxHolds {
		return s.mailFolder("outbox")
	}
	return s.mailFolder("sentitems")
}

// UploadsOn makes upload sessions name https://host/upload/<key> (for a test client that carries
// that host to the fake).
func (s *Server) UploadsOn(host string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uploadHost = host
}

// RefuseNextSend makes the next send (sendMail, or a draft's send) answer f and send nothing
// (several queue up).
func (s *Server) RefuseNextSend(f Failure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuseSend = append(s.refuseSend, f)
}

// refusedSend is the first refusal queued for a send, taken off the queue.
func (s *Server) refusedSend() (response, bool) {
	if len(s.refuseSend) == 0 {
		return response{}, false
	}
	f := s.refuseSend[0]
	s.refuseSend = s.refuseSend[1:]
	return failed(f), true
}

// AddMailFolder adds a mail folder; its id.
func (s *Server) AddMailFolder(f MailFolder) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mailCounter++
	id := fmt.Sprintf("mailfolder-%d", s.mailCounter)
	s.mailFolders = append(s.mailFolders, heldFolder{id: id, MailFolder: f})
	return id
}

// PutMail stores a message in folder; its id.
func (s *Server) PutMail(folder string, m MailMessage) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mailCounter++
	s.mailChange++
	id := fmt.Sprintf("message-%d", s.mailCounter)
	s.messages = append(s.messages, &heldMail{id: id, folder: folder, change: s.mailChange, MailMessage: m})
	return id
}

// MarkMail sets a message's read and flag state, as another client would.
func (s *Server) MarkMail(id string, read, flagged bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.message(id); m != nil {
		s.mailChange++
		m.IsRead, m.Flagged, m.change = read, flagged, s.mailChange
	}
}

// RemoveMail deletes a message for good.
func (s *Server) RemoveMail(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.message(id); m != nil {
		s.mailChange++
		s.tombstones = append(s.tombstones, tombstone{id: id, folder: m.folder, change: s.mailChange, received: m.Received})
		s.messages = slices.DeleteFunc(s.messages, func(o *heldMail) bool { return o == m })
	}
}

// HeldMail is the message held under id.
func (s *Server) HeldMail(id string) (MailMessage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.message(id); m != nil {
		return m.MailMessage, true
	}
	return MailMessage{}, false
}

// Sent is everything sent, oldest first.
func (s *Server) Sent() []SentMail {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sent)
}

// SetMailPageSize is how many messages or folders a page holds at most (Prefer may ask fewer).
func (s *Server) SetMailPageSize(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mailPageSize = max(1, n)
}

// MailReport is a reportMessage Graph was given: the message, its ReportAction and whether the
// move was asked for.
type MailReport struct {
	ID, Action string
	Move       bool
}

// MailReports is every reportMessage received, oldest first.
func (s *Server) MailReports() []MailReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reports)
}

// RefuseNextReport makes the next reportMessage answer status (several queue up).
func (s *Server) RefuseNextReport(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reportRefusals = append(s.reportRefusals, status)
}

// FailNextFreshDelta makes the next first request of a folder's delta (one with no token) answer
// status; a request on a link goes on.
func (s *Server) FailNextFreshDelta(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.freshDeltaFailures = append(s.freshDeltaFailures, status)
}

// FailNextWith makes the next request answer f, before normal service (several queue up, with
// FailNext's).
func (s *Server) FailNextWith(f Failure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures = append(s.failures, f)
}

// ThrottleBatch makes the next n $batch sub-requests answer 429 with Retry-After retryAfter.
func (s *Server) ThrottleBatch(n int, retryAfter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batchThrottle, s.batchRetryAfter = n, retryAfter
}

// FailSubRequestFor makes the next $batch sub-request about the message id answer f (several
// queue up).
func (s *Server) FailSubRequestFor(id string, f Failure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subFailures == nil {
		s.subFailures = map[string][]Failure{}
	}
	s.subFailures[id] = append(s.subFailures[id], f)
}

// failed is a queued failure's answer.
func failed(f Failure) response {
	a := status(f.Status)
	if f.Code != "" {
		a = ok(map[string]any{"error": map[string]any{"code": f.Code, "message": "refused"}}, f.Status)
	}
	if f.RetryAfter != "" {
		if a.header == nil {
			a.header = map[string]string{}
		}
		a.header["Retry-After"] = f.RetryAfter
	}
	return a
}

// message is the message with id, its immutable or its regular id.
func (s *Server) message(id string) *heldMail {
	for _, m := range s.messages {
		if m.id == id || RegularID(m.id) == id {
			return m
		}
	}
	return nil
}

// RegularID is the message's id in Graph's regular form, as $search answers with it whatever
// Prefer asks.
func RegularID(id string) string { return "regular-" + id }

// mailFolder is the folder with id, or the well-known name.
func (s *Server) mailFolder(key string) *heldFolder {
	for i := range s.mailFolders {
		if f := &s.mailFolders[i]; f.id == key || (f.WellKnown != "" && f.WellKnown == key) {
			return f
		}
	}
	return nil
}

func (s *Server) mailRoute(r Request, parts []string, query map[string]string) (response, bool) {
	n := len(parts)
	switch {
	case r.Method == "POST" && n == 1 && parts[0] == "$batch":
		return s.batch(r), true
	case r.Method == "POST" && n == 2 && parts[0] == "me" && parts[1] == "translateExchangeIds":
		return s.translate(r), true
	case n < 2 || parts[0] != "me" || (parts[1] != "mailFolders" && parts[1] != "messages" && parts[1] != "sendMail"):
		return response{}, false
	case r.Method != "GET":
		return s.mailWrite(r, parts), true
	case n == 2 && parts[1] == "mailFolders":
		return s.folderList("", r, query), true
	case n == 3 && parts[1] == "mailFolders":
		f := s.mailFolder(parts[2])
		if f == nil {
			return status(404), true
		}
		return ok(s.folderObject(f), 200), true
	case n == 4 && parts[1] == "mailFolders" && parts[3] == "childFolders":
		if s.mailFolder(parts[2]) == nil {
			return status(404), true
		}
		return s.folderList(s.mailFolder(parts[2]).id, r, query), true
	case n == 4 && parts[1] == "mailFolders" && parts[3] == "messages":
		return s.messageList(parts[2], r, query), true
	case n == 5 && parts[1] == "mailFolders" && parts[3] == "messages" && parts[4] == "delta":
		return s.delta(parts[2], r, query), true
	case n == 3 && parts[1] == "messages":
		m := s.message(parts[2])
		if m == nil {
			return status(404), true
		}
		object := messageObject(m, query["$select"])
		if parts[2] != m.id {
			// Asked by its regular id, Outlook.com answers with that id whatever Prefer asks.
			object["id"] = parts[2]
		}
		return ok(object, 200), true
	case n == 4 && parts[1] == "messages" && parts[3] == "$value":
		m := s.message(parts[2])
		if m == nil {
			return status(404), true
		}
		return response{status: 200, body: m.MIME, header: map[string]string{"Content-Type": "message/rfc822"}}, true
	}
	return status(404), true
}

// translate answers translateExchangeIds from regular ids to immutable ones: a regular id of a
// message held gets its immutable id, any other gets none, and a call with an immutable id among
// its ids is refused.
func (s *Server) translate(r Request) response {
	var body struct {
		InputIDs     []string `json:"inputIds"`
		SourceIDType string   `json:"sourceIdType"`
		TargetIDType string   `json:"targetIdType"`
	}
	if err := json.Unmarshal(r.Body, &body); err != nil || body.SourceIDType != "restId" ||
		body.TargetIDType != "restImmutableEntryId" || len(body.InputIDs) > 1000 {
		return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"})
	}
	for _, id := range body.InputIDs {
		if m := s.message(id); m != nil && m.id == id {
			// An immutable id is not a restId: Graph wants every id of a call of the type named.
			return failed(Failure{Status: 400, Code: "ErrorInvalidIdMalformed"})
		}
	}
	results := []map[string]any{}
	for _, id := range body.InputIDs {
		result := map[string]any{"sourceId": id}
		if m := s.message(id); m != nil {
			result["targetId"] = m.id
		} else {
			result["errorDetails"] = map[string]any{"code": "ErrorItemNotFound"}
		}
		results = append(results, result)
	}
	return ok(map[string]any{"value": results}, 200)
}

// mailPage is the page the fake gives: its own size, or fewer when Prefer asks.
func (s *Server) mailPage(r Request) int {
	size := s.mailPageSize
	if size <= 0 {
		size = 1000
	}
	for _, pref := range strings.Split(r.Header.Get("Prefer"), ",") {
		if v, found := strings.CutPrefix(strings.TrimSpace(pref), "odata.maxpagesize="); found {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				size = min(size, n)
			}
		}
	}
	return size
}

func (s *Server) link(path string, query string) string {
	return fmt.Sprintf("http://127.0.0.1:%s/v1.0/%s?%s", s.port, path, query)
}

func (s *Server) folderObject(f *heldFolder) map[string]any {
	children := 0
	for _, o := range s.mailFolders {
		if o.Parent == f.id {
			children++
		}
	}
	parent := f.Parent
	if parent == "" {
		parent = "msgfolderroot"
	}
	return map[string]any{"id": f.id, "displayName": f.Name, "parentFolderId": parent, "childFolderCount": children}
}

func (s *Server) folderList(parent string, r Request, query map[string]string) response {
	var held []*heldFolder
	for i := range s.mailFolders {
		if s.mailFolders[i].Parent == parent {
			held = append(held, &s.mailFolders[i])
		}
	}
	skip, _ := strconv.Atoi(query["$skip"])
	skip = min(max(skip, 0), len(held))
	size := s.mailPage(r)
	values := []map[string]any{}
	for _, f := range held[skip:min(len(held), skip+size)] {
		values = append(values, s.folderObject(f))
	}
	body := map[string]any{"value": values}
	if skip+size < len(held) {
		path := "me/mailFolders"
		if parent != "" {
			path += "/" + parent + "/childFolders"
		}
		body["@odata.nextLink"] = s.link(path, fmt.Sprintf("$skip=%d", skip+size))
	}
	return ok(body, 200)
}

// dateFilter is a $filter's "receivedDateTime <op> <time>" comparison: op and time.
func dateFilter(filter string) (string, time.Time, bool) {
	fields := strings.Fields(filter)
	if len(fields) != 3 || fields[0] != "receivedDateTime" {
		return "", time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339, fields[2])
	if err != nil {
		return "", time.Time{}, false
	}
	return fields[1], at, true
}

// messageIDFilter is a $filter's "internetMessageId eq '<id>'": the id, its quotes undone.
func messageIDFilter(filter string) (string, bool) {
	quoted, found := strings.CutPrefix(filter, "internetMessageId eq ")
	if !found || len(quoted) < 2 || quoted[0] != '\'' || quoted[len(quoted)-1] != '\'' {
		return "", false
	}
	return strings.ReplaceAll(quoted[1:len(quoted)-1], "''", "'"), true
}

// filterMatches is whether m matches a $filter: an internetMessageId, or comparisons joined by
// "and" of receivedDateTime (lt, le, ge), isRead (eq) and flag/flagStatus (eq, ne 'flagged').
func filterMatches(m *heldMail, filter string) bool {
	if id, isID := messageIDFilter(filter); isID {
		return m.InternetMessageID == id
	}
	if filter == "" {
		return true
	}
	for clause := range strings.SplitSeq(filter, " and ") {
		if op, at, isDate := dateFilter(clause); isDate {
			if (op == "lt" && !m.Received.Before(at)) || (op == "le" && m.Received.After(at)) ||
				(op == "ge" && m.Received.Before(at)) {
				return false
			}
			continue
		}
		fields := strings.Fields(clause)
		if len(fields) != 3 {
			continue
		}
		switch {
		case fields[0] == "isRead" && fields[1] == "eq":
			if read, err := strconv.ParseBool(fields[2]); err == nil && m.IsRead != read {
				return false
			}
		case fields[0] == "flag/flagStatus" && fields[2] == "'flagged'":
			if (fields[1] == "eq") != m.Flagged {
				return false
			}
		}
	}
	return true
}

// fromMIME is a message as Graph makes it from MIME: its fields read from the headers.
func fromMIME(data []byte) MailMessage {
	m := MailMessage{MIME: data, Received: time.Now().UTC()}
	parsed, err := netmail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return m
	}
	h := parsed.Header
	m.Subject, m.InternetMessageID = h.Get("Subject"), h.Get("Message-ID")
	list := func(name string) []string {
		var out []string
		addresses, _ := h.AddressList(name)
		for _, a := range addresses {
			out = append(out, a.Address)
		}
		return out
	}
	if from := list("From"); len(from) > 0 {
		m.From = from[0]
	}
	m.To, m.Cc, m.Bcc = list("To"), list("Cc"), list("Bcc")
	return m
}

// searchMatches is whether m matches a $search, every term of it: a bare word in the subject, the
// sender or the preview; subject:, from:, to: and cc: in that field; received>=, received>,
// received<= and received< a day (UTC) against when it was received.
func searchMatches(m *heldMail, search string) bool {
	search = strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(search, `"`), `"`), `\"`, `"`)
	contains := func(field, v string) bool { return strings.Contains(strings.ToLower(field), v) }
	for _, term := range searchTerms(search) {
		for _, op := range []string{">=", "<=", ">", "<"} {
			if day, ok := strings.CutPrefix(term, "received"+op); ok {
				at, err := time.Parse(time.DateOnly, day)
				if err != nil {
					return false
				}
				r := m.Received
				if !map[string]bool{">=": !r.Before(at), ">": !r.Before(at.AddDate(0, 0, 1)),
					"<=": r.Before(at.AddDate(0, 0, 1)), "<": r.Before(at)}[op] {
					return false
				}
				term = ""
				break
			}
		}
		if term == "" {
			continue
		}
		key, value, keyed := strings.Cut(term, ":")
		value = strings.ToLower(strings.Trim(value, `"`))
		var ok bool
		switch {
		case !keyed:
			v := strings.ToLower(strings.Trim(term, `"`))
			ok = contains(m.Subject, v) || contains(m.From, v) || contains(m.Preview, v)
		case key == "subject":
			ok = contains(m.Subject, value)
		case key == "from":
			ok = contains(m.From, value)
		case key == "to":
			ok = slices.ContainsFunc(m.To, func(a string) bool { return contains(a, value) })
		case key == "cc":
			ok = slices.ContainsFunc(m.Cc, func(a string) bool { return contains(a, value) })
		default:
			ok = contains(m.Subject, value) || contains(m.From, value)
		}
		if !ok {
			return false
		}
	}
	return true
}

// searchTerms is a $search's terms, split at spaces outside double quotes.
func searchTerms(search string) []string {
	var out []string
	var term strings.Builder
	quoted := false
	for _, r := range search {
		switch {
		case r == '"':
			quoted = !quoted
			term.WriteRune(r)
		case r == ' ' && !quoted:
			if term.Len() > 0 {
				out = append(out, term.String())
				term.Reset()
			}
		default:
			term.WriteRune(r)
		}
	}
	if term.Len() > 0 {
		out = append(out, term.String())
	}
	return out
}

func (s *Server) messageList(folder string, r Request, query map[string]string) response {
	f := s.mailFolder(folder)
	if f == nil {
		return status(404)
	}
	var held []*heldMail
	for _, m := range s.messages {
		if m.folder != f.id {
			continue
		}
		if !filterMatches(m, query["$filter"]) {
			continue
		}
		if search, ok := query["$search"]; ok && !searchMatches(m, search) {
			continue
		}
		held = append(held, m)
	}
	slices.SortStableFunc(held, func(a, b *heldMail) int { return b.Received.Compare(a.Received) })
	skip, _ := strconv.Atoi(query["$skip"])
	skip = min(max(skip, 0), len(held))
	// $top is the page's size, as Graph has it: the next link goes on past it.
	size := s.mailPage(r)
	top, err := strconv.Atoi(query["$top"])
	if err == nil && top > 0 {
		size = min(size, top)
	}
	values := []map[string]any{}
	_, searched := query["$search"]
	for _, m := range held[skip:min(len(held), skip+size)] {
		object := messageObject(m, query["$select"])
		if searched {
			object["id"] = RegularID(m.id)
		}
		values = append(values, object)
	}
	body := map[string]any{"value": values}
	if skip+size < len(held) {
		body["@odata.nextLink"] = s.link("me/mailFolders/"+f.id+"/messages",
			fmt.Sprintf("$top=%d&$skip=%d&$filter=%s&$orderby=receivedDateTime%%20desc", size, skip+size,
				strings.ReplaceAll(query["$filter"], " ", "%20")))
	}
	return ok(body, 200)
}

// delta serves a folder's delta. A first request (no token) gives every message received since
// its $filter's date; $skiptoken=<since>.<from>.<offset>.<top> is a next page, and
// $deltatoken=<since>.<top> what changed after top.
func (s *Server) delta(folder string, r Request, query map[string]string) response {
	f := s.mailFolder(folder)
	if f == nil {
		return status(404)
	}
	var since, from, offset, top int64
	switch {
	case query["$skiptoken"] != "":
		if !scanToken(query["$skiptoken"], &since, &from, &offset, &top) {
			return failed(Failure{Status: 400, Code: "BadRequest"})
		}
	case query["$deltatoken"] != "":
		if !scanToken(query["$deltatoken"], &since, &from) {
			return failed(Failure{Status: 410, Code: "SyncStateNotFound"})
		}
		top = int64(s.mailChange)
	default:
		if len(s.freshDeltaFailures) > 0 {
			code := s.freshDeltaFailures[0]
			s.freshDeltaFailures = s.freshDeltaFailures[1:]
			return status(code)
		}
		if _, at, isDate := dateFilter(query["$filter"]); isDate {
			since = at.Unix()
		}
		top = int64(s.mailChange)
	}
	type item struct {
		change int
		value  map[string]any
	}
	var items []item
	for _, m := range s.messages {
		if m.folder == f.id && int64(m.change) > from && int64(m.change) <= top && m.Received.Unix() >= since {
			items = append(items, item{m.change, messageObject(m, query["$select"])})
		}
	}
	if from > 0 {
		for _, t := range s.tombstones {
			if t.folder == f.id && int64(t.change) > from && int64(t.change) <= top && t.received.Unix() >= since {
				items = append(items, item{t.change, map[string]any{"id": t.id, "@removed": map[string]any{"reason": "deleted"}}})
			}
		}
	}
	slices.SortStableFunc(items, func(a, b item) int { return a.change - b.change })
	offset = min(max(offset, 0), int64(len(items)))
	end := min(int64(len(items)), offset+int64(s.mailPage(r)))
	values := []map[string]any{}
	for _, it := range items[offset:end] {
		values = append(values, it.value)
	}
	body := map[string]any{"value": values}
	base := "me/mailFolders/" + f.id + "/messages/delta"
	if end < int64(len(items)) {
		body["@odata.nextLink"] = s.link(base, fmt.Sprintf("$skiptoken=%d.%d.%d.%d", since, from, end, top))
	} else {
		body["@odata.deltaLink"] = s.link(base, fmt.Sprintf("$deltatoken=%d.%d", since, top))
	}
	return ok(body, 200)
}

// scanToken reads a token of dot-separated numbers into into.
func scanToken(token string, into ...*int64) bool {
	parts := strings.Split(token, ".")
	if len(parts) != len(into) {
		return false
	}
	for i, p := range parts {
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			return false
		}
		*into[i] = n
	}
	return true
}

func recipientObjects(addresses []string) []map[string]any {
	out := []map[string]any{}
	for _, a := range addresses {
		out = append(out, map[string]any{"emailAddress": map[string]any{"address": a}})
	}
	return out
}

// messageObject is a message's JSON; its internetMessageHeaders only when selection asks for
// them and it has some.
func messageObject(m *heldMail, selection string) map[string]any {
	flag := "notFlagged"
	if m.Flagged {
		flag = "flagged"
	}
	object := map[string]any{
		"id": m.id, "parentFolderId": m.folder, "subject": m.Subject, "bodyPreview": m.Preview,
		"internetMessageId": m.InternetMessageID, "conversationId": m.ConversationID,
		"receivedDateTime": m.Received.UTC().Format(time.RFC3339), "isRead": m.IsRead,
		"flag": map[string]any{"flagStatus": flag}, "hasAttachments": m.HasAttachments, "isDraft": m.IsDraft,
		"toRecipients": recipientObjects(m.To), "ccRecipients": recipientObjects(m.Cc),
	}
	if m.From != "" {
		object["from"] = map[string]any{"emailAddress": map[string]any{"address": m.From}}
	}
	if m.Type != "" {
		object["@odata.type"] = m.Type
	}
	if strings.Contains(selection, "internetMessageHeaders") && m.Headers != nil {
		headers := []map[string]any{}
		for _, h := range m.Headers {
			headers = append(headers, map[string]any{"name": h[0], "value": h[1]})
		}
		object["internetMessageHeaders"] = headers
	}
	return object
}

// subFailure is the failure queued for the message a sub-request's path names, taken.
func (s *Server) subFailure(path string) (Failure, bool) {
	path, _, _ = strings.Cut(path, "?")
	for id, queued := range s.subFailures {
		if len(queued) == 0 || !strings.HasSuffix(path, "/messages/"+url.PathEscape(id)) {
			continue
		}
		s.subFailures[id] = queued[1:]
		return queued[0], true
	}
	return Failure{}, false
}

// batch answers a $batch: each sub-request served as its own request (and recorded), or throttled.
func (s *Server) batch(r Request) response {
	var in struct {
		Requests []struct {
			ID      string            `json:"id"`
			Method  string            `json:"method"`
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(r.Body, &in); err != nil || len(in.Requests) > 20 {
		return failed(Failure{Status: 400, Code: "BadRequest"})
	}
	answers := []map[string]any{}
	for _, sub := range in.Requests {
		header := http.Header{}
		for k, v := range sub.Headers {
			header.Set(k, v)
		}
		req := Request{Method: sub.Method, Path: "/v1.0" + sub.URL, Header: header}
		s.requests = append(s.requests, req)
		answer := map[string]any{"id": sub.ID}
		if f, ok := s.subFailure(req.Path); ok {
			answer["status"] = f.Status
			if f.RetryAfter != "" {
				answer["headers"] = map[string]string{"Retry-After": f.RetryAfter}
			}
			answers = append(answers, answer)
			continue
		}
		if s.batchThrottle > 0 {
			s.batchThrottle--
			answer["status"] = 429
			answer["headers"] = map[string]string{"Retry-After": s.batchRetryAfter}
			answers = append(answers, answer)
			continue
		}
		path, query := split(req.Path)
		a := s.handle(req, path, query)
		answer["status"] = a.status
		if json.Valid(a.body) {
			answer["body"] = json.RawMessage(a.body)
		}
		answers = append(answers, answer)
	}
	return ok(map[string]any{"responses": answers}, 200)
}

// MARK: writes

// immutable is whether r asks for immutable ids; without, a moved message gets a new id, as
// Graph's are.
func immutable(r Request) bool {
	return strings.Contains(r.Header.Get("Prefer"), `IdType="ImmutableId"`)
}

// isMIME is whether r's body is base64 MIME (text/plain), its bytes.
func isMIME(r Request) ([]byte, bool) {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "text/plain") {
		return nil, false
	}
	data, err := base64.StdEncoding.DecodeString(string(r.Body))
	return data, err == nil
}

// mailWrite carries out a write; the answer of a POST is dropped when DropAnswerOfNextPost asked.
func (s *Server) mailWrite(r Request, parts []string) response {
	n := len(parts)
	isSend := r.Method == "POST" && (n == 2 && parts[1] == "sendMail" || n == 4 && parts[1] == "messages" && parts[3] == "send")
	if isSend && s.loseSend {
		s.loseSend = false
		return response{drop: true}
	}
	a := s.mailWriteAnswer(r, parts)
	if isSend && s.afterSend != nil && a.status >= 200 && a.status < 300 {
		f := *s.afterSend
		s.afterSend = nil
		return failed(f)
	}
	if r.Method == "POST" && s.dropPost && a.status >= 200 && a.status < 300 {
		s.dropPost = false
		return response{drop: true}
	}
	return a
}

func (s *Server) mailWriteAnswer(r Request, parts []string) response {
	n := len(parts)
	method := r.Method
	switch {
	case method == "POST" && n == 2 && parts[1] == "sendMail":
		mime, isMime := isMIME(r)
		if !isMime {
			return failed(Failure{Status: 400, Code: "ErrorMimeContentInvalidBase64String"})
		}
		if refused, isRefused := s.refusedSend(); isRefused {
			return refused
		}
		s.sent = append(s.sent, SentMail{MIME: mime})
		// Graph files its own copy in Sent Items, through the Outbox.
		s.mailCounter++
		s.file(&heldMail{id: fmt.Sprintf("message-%d", s.mailCounter), MailMessage: fromMIME(mime)})
		return status(202)
	case method == "POST" && n == 2 && parts[1] == "messages":
		return s.createDraft(r, "drafts")
	case method == "POST" && n == 4 && parts[1] == "mailFolders" && parts[3] == "messages":
		return s.createDraft(r, parts[2])
	case method == "POST" && n == 2 && parts[1] == "mailFolders":
		return s.createFolder(r, "")
	case method == "POST" && n == 4 && parts[1] == "mailFolders" && parts[3] == "childFolders":
		f := s.mailFolder(parts[2])
		if f == nil {
			return status(404)
		}
		return s.createFolder(r, f.id)
	case parts[1] == "mailFolders" && n >= 3:
		return s.folderWrite(r, parts)
	case parts[1] == "messages" && n >= 3:
		return s.messageWrite(r, parts)
	}
	return status(405)
}

func (s *Server) folderWrite(r Request, parts []string) response {
	f := s.mailFolder(parts[2])
	if f == nil {
		return status(404)
	}
	body := objectOf(r.Body)
	switch {
	case r.Method == "PATCH" && len(parts) == 3:
		if name, ok := body["displayName"].(string); ok {
			f.Name = name
		}
		return ok(s.folderObject(f), 200)
	case r.Method == "POST" && len(parts) == 4 && parts[3] == "move":
		to, _ := body["destinationId"].(string)
		if to == "msgfolderroot" {
			f.Parent = ""
			return ok(s.folderObject(f), 201)
		}
		dest := s.mailFolder(to)
		if dest == nil {
			return status(404)
		}
		f.Parent = dest.id
		return ok(s.folderObject(f), 201)
	case r.Method == "DELETE" && len(parts) == 3:
		// A plain DELETE only moves the folder to Deleted Items.
		if bin := s.mailFolder("deleteditems"); bin != nil && bin.id != f.id {
			f.Parent = bin.id
		}
		return status(204)
	case r.Method == "POST" && len(parts) == 4 && parts[3] == "permanentDelete":
		s.removeFolder(f.id)
		return status(204)
	}
	return status(405)
}

// removeFolder takes away a folder, the folders under it and their messages.
func (s *Server) removeFolder(id string) {
	gone := map[string]bool{id: true}
	for changed := true; changed; {
		changed = false
		for _, f := range s.mailFolders {
			if !gone[f.id] && gone[f.Parent] {
				gone[f.id] = true
				changed = true
			}
		}
	}
	s.mailFolders = slices.DeleteFunc(s.mailFolders, func(f heldFolder) bool { return gone[f.id] })
	s.messages = slices.DeleteFunc(s.messages, func(m *heldMail) bool { return gone[m.folder] })
}

func (s *Server) createFolder(r Request, parent string) response {
	name, _ := objectOf(r.Body)["displayName"].(string)
	if name == "" {
		return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"})
	}
	for _, f := range s.mailFolders {
		if f.Parent == parent && f.Name == name {
			return failed(Failure{Status: 409, Code: "ErrorFolderExists"})
		}
	}
	s.mailCounter++
	id := fmt.Sprintf("mailfolder-%d", s.mailCounter)
	s.mailFolders = append(s.mailFolders, heldFolder{id: id, MailFolder: MailFolder{Name: name, Parent: parent}})
	return ok(s.folderObject(&s.mailFolders[len(s.mailFolders)-1]), 201)
}

// addresses is a Graph recipient list's addresses.
func addresses(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, item := range list {
		r, _ := item.(map[string]any)
		e, _ := r["emailAddress"].(map[string]any)
		if a, _ := e["address"].(string); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// fileAttachment is a fileAttachment's JSON as an attachment; false when its bytes are not base64.
func fileAttachment(v any) (MailAttachment, bool) {
	a, _ := v.(map[string]any)
	name, _ := a["name"].(string)
	contentType, _ := a["contentType"].(string)
	encoded, _ := a["contentBytes"].(string)
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return MailAttachment{}, false
	}
	return MailAttachment{Name: name, ContentType: contentType, Data: data}, true
}

// createDraft makes a draft in folder from MIME or from JSON.
func (s *Server) createDraft(r Request, folder string) response {
	f := s.mailFolder(folder)
	if f == nil {
		return status(404)
	}
	m := MailMessage{IsDraft: true, Received: time.Now().UTC()}
	if mime, isMime := isMIME(r); isMime {
		m = fromMIME(mime)
		m.IsDraft = true
	} else {
		body, isObject := parseObject(r.Body)
		if !isObject {
			return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"})
		}
		m.Subject, _ = body["subject"].(string)
		if b, isBody := body["body"].(map[string]any); isBody {
			m.Body, _ = b["content"].(string)
		}
		m.InternetMessageID, _ = body["internetMessageId"].(string)
		m.To, m.Cc, m.Bcc = addresses(body["toRecipients"]), addresses(body["ccRecipients"]), addresses(body["bccRecipients"])
		if from := addresses([]any{body["from"]}); len(from) == 1 {
			m.From = from[0]
		}
		list, _ := body["attachments"].([]any)
		for _, item := range list {
			a, isFile := fileAttachment(item)
			if !isFile {
				return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"})
			}
			m.Attachments = append(m.Attachments, a)
		}
	}
	s.mailCounter++
	s.mailChange++
	held := &heldMail{id: fmt.Sprintf("message-%d", s.mailCounter), folder: f.id, change: s.mailChange, MailMessage: m}
	s.messages = append(s.messages, held)
	return ok(messageObject(held, ""), 201)
}

func (s *Server) messageWrite(r Request, parts []string) response {
	m := s.message(parts[2])
	if m == nil {
		return status(404)
	}
	n := len(parts)
	body := objectOf(r.Body)
	switch {
	case r.Method == "PATCH" && n == 3:
		if read, isBool := body["isRead"].(bool); isBool {
			m.IsRead = read
		}
		if flag, isFlag := body["flag"].(map[string]any); isFlag {
			m.Flagged = flag["flagStatus"] == "flagged"
		}
		for key, into := range map[string]*[]string{"toRecipients": &m.To, "ccRecipients": &m.Cc, "bccRecipients": &m.Bcc} {
			if v, given := body[key]; given {
				*into = addresses(v)
			}
		}
		s.mailChange++
		m.change = s.mailChange
		return ok(messageObject(m, ""), 200)
	case r.Method == "DELETE" && n == 3:
		s.mailChange++
		s.tombstones = append(s.tombstones, tombstone{id: m.id, folder: m.folder, change: s.mailChange, received: m.Received})
		s.messages = slices.DeleteFunc(s.messages, func(o *heldMail) bool { return o == m })
		return status(204)
	case r.Method == "POST" && n == 4 && parts[3] == "move":
		to, _ := body["destinationId"].(string)
		dest := s.mailFolder(to)
		if dest == nil {
			return status(404)
		}
		s.mailChange++
		s.tombstones = append(s.tombstones, tombstone{id: m.id, folder: m.folder, change: s.mailChange, received: m.Received})
		s.mailChange++
		m.folder, m.change = dest.id, s.mailChange
		if !immutable(r) {
			s.mailCounter++
			m.id = fmt.Sprintf("message-%d", s.mailCounter)
		}
		return ok(messageObject(m, ""), 201)
	case r.Method == "POST" && n == 4 && parts[3] == "reportMessage":
		if len(s.reportRefusals) > 0 {
			refused := s.reportRefusals[0]
			s.reportRefusals = s.reportRefusals[1:]
			return status(refused)
		}
		action, _ := body["ReportAction"].(string)
		move, _ := body["IsMessageMoveRequested"].(bool)
		s.reports = append(s.reports, MailReport{ID: m.id, Action: action, Move: move})
		return ok(messageObject(m, ""), 200)
	case r.Method == "POST" && n == 4 && parts[3] == "send":
		if !m.IsDraft {
			return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"})
		}
		if refused, isRefused := s.refusedSend(); isRefused {
			return refused
		}
		m.IsDraft = false
		// The draft leaves Drafts: its copy in Sent Items has another id.
		s.mailChange++
		s.tombstones = append(s.tombstones, tombstone{id: m.id, folder: m.folder, change: s.mailChange, received: m.Received})
		s.mailCounter++
		m.id = fmt.Sprintf("message-%d", s.mailCounter)
		s.file(m)
		s.sent = append(s.sent, SentMail{Message: m.MailMessage})
		return status(202)
	case r.Method == "POST" && n == 4 && parts[3] == "attachments":
		a, isFile := fileAttachment(body)
		if !isFile {
			return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"})
		}
		m.Attachments = append(m.Attachments, a)
		return ok(map[string]any{"id": fmt.Sprintf("attachment-%d", len(m.Attachments))}, 201)
	case r.Method == "POST" && n == 5 && parts[3] == "attachments" && parts[4] == "createUploadSession":
		item, _ := body["AttachmentItem"].(map[string]any)
		size, _ := item["size"].(float64)
		name, _ := item["name"].(string)
		contentType, _ := item["contentType"].(string)
		if size <= 0 || name == "" {
			return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"})
		}
		if s.uploads == nil {
			s.uploads = map[string]*upload{}
		}
		s.mailCounter++
		key := strconv.Itoa(s.mailCounter)
		s.uploads[key] = &upload{message: m.id, file: MailAttachment{Name: name, ContentType: contentType}, size: int(size)}
		link := fmt.Sprintf("http://127.0.0.1:%s/upload/%s", s.port, key)
		if s.uploadHost != "" {
			link = "https://" + s.uploadHost + "/upload/" + key
		}
		return ok(map[string]any{"uploadUrl": link,
			"nextExpectedRanges": []string{"0-"}}, 201)
	}
	return status(405)
}

// uploadChunk takes one PUT of an upload session: its Content-Range must start where the last
// ended; the last chunk attaches the file.
func (s *Server) uploadChunk(r Request, key string) response {
	u := s.uploads[key]
	if u == nil || r.Method != "PUT" {
		return status(404)
	}
	var from, to, total int
	if _, err := fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/%d", &from, &to, &total); err != nil ||
		from != len(u.file.Data) || to-from+1 != len(r.Body) || total != u.size || to >= total {
		return failed(Failure{Status: 416, Code: "InvalidRange"})
	}
	u.file.Data = append(u.file.Data, r.Body...)
	if len(u.file.Data) < u.size {
		return ok(map[string]any{"nextExpectedRanges": []string{fmt.Sprintf("%d-", len(u.file.Data))}}, 200)
	}
	delete(s.uploads, key)
	if m := s.message(u.message); m != nil {
		m.Attachments = append(m.Attachments, u.file)
	}
	return response{status: 201}
}
