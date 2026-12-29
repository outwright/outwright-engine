// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmapserver

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxName is the longest mailbox name taken, in bytes.
const maxName = 255

// maxQuery is the most ids one Email/query answers.
const maxQuery = 10000

// maxFilterDepth is the deepest a query's filter nests.
const maxFilterDepth = 16

type mailbox struct {
	id, name, parentID, role string
	sortOrder                int
	subscribed               bool
}

type email struct {
	id, blobID, threadID string
	mailboxes            map[string]bool
	keywords             map[string]bool
	size                 int
	received             time.Time
	msg                  *message
	seq                  int
}

type blob struct {
	data []byte
	typ  string
}

type changeKind int

const (
	created changeKind = iota
	updated
	destroyed
)

type change struct {
	seq  uint64
	id   string
	kind changeKind
}

// changeLog is one type's state and what changed at each state; states up to floor are
// forgotten.
type changeLog struct {
	state, floor uint64
	log          []change
}

func (c *changeLog) record(id string, kind changeKind) {
	c.state++
	c.log = append(c.log, change{seq: c.state, id: id, kind: kind})
}

func (c *changeLog) String() string { return strconv.FormatUint(c.state, 10) }

// since is what changed after the state since, at most max ids: created, updated, destroyed, the
// state the answer brings the client to, and whether there is more; ok is false when it cannot
// be told from since.
func (c *changeLog) since(since string, max int) (out [3][]string, newState uint64, more, ok bool) {
	from, err := strconv.ParseUint(since, 10, 64)
	if err != nil || from < c.floor || from > c.state {
		return out, 0, false, false
	}
	status := map[string]changeKind{}
	order := []string{}
	gone := map[string]bool{}
	newState = from
	for _, ch := range c.log {
		if ch.seq <= from {
			continue
		}
		known, seen := status[ch.id]
		if !seen && len(order) >= max {
			more = true
			break
		}
		switch {
		case !seen:
			status[ch.id] = ch.kind
			order = append(order, ch.id)
		case ch.kind == destroyed && known == created:
			gone[ch.id] = true
		case ch.kind == destroyed:
			status[ch.id] = destroyed
		case ch.kind == created:
			// Destroyed then made again under the same id: an update to the client.
			status[ch.id], gone[ch.id] = updated, false
		}
		newState = ch.seq
	}
	for _, id := range order {
		if gone[id] {
			continue
		}
		out[status[id]] = append(out[status[id]], id)
	}
	for i := range out {
		if out[i] == nil {
			out[i] = []string{}
		}
	}
	return out, newState, more, true
}

// mail is the account's mailboxes, emails and blobs.
type mail struct {
	mailboxes []*mailbox
	emails    map[string]*email
	blobs     map[string]blob
	threads   map[string]string
	emailLog  changeLog
	boxLog    changeLog
	delivery  uint64
	next      int
	last      time.Time
	// queryLimit is the most ids one Email/query answers, 0 for maxQuery (SetQueryLimit).
	queryLimit int
	// updateRefusal is the SetError every Email/set update is refused with, "" for none
	// (RefuseEmailUpdates).
	updateRefusal string
}

func (m *mail) init() {
	m.emails, m.blobs, m.threads = map[string]*email{}, map[string]blob{}, map[string]string{}
	for _, b := range []struct{ name, role string }{{"Inbox", "inbox"}, {"Drafts", "drafts"}, {"Sent", "sent"},
		{"Trash", "trash"}, {"Junk", "junk"}, {"Archive", "archive"}} {
		m.addMailbox(b.name, "", b.role)
	}
	m.boxLog = changeLog{}
}

func (m *mail) newID(prefix string) string {
	m.next++
	return prefix + strconv.Itoa(m.next)
}

func (m *mail) addMailbox(name, parent, role string) *mailbox {
	b := &mailbox{id: m.newID("M"), name: name, parentID: parent, role: role, subscribed: true}
	m.mailboxes = append(m.mailboxes, b)
	m.boxLog.record(b.id, created)
	return b
}

func (m *mail) mailboxByID(id string) *mailbox {
	for _, b := range m.mailboxes {
		if b.id == id {
			return b
		}
	}
	return nil
}

// named is the mailbox with the name, else the role; nil for none.
func (m *mail) named(name string) *mailbox {
	for _, b := range m.mailboxes {
		if b.name == name {
			return b
		}
	}
	for _, b := range m.mailboxes {
		if b.role != "" && strings.EqualFold(b.role, name) {
			return b
		}
	}
	return nil
}

func (m *mail) keepBlob(data []byte, typ string) string {
	sum := sha256.Sum256(data)
	id := "B" + hex.EncodeToString(sum[:12])
	m.blobs[id] = blob{data: data, typ: typ}
	return id
}

// addEmail files raw in the mailboxes with the keywords, received at (now when zero).
func (m *mail) addEmail(mailboxes, keywords map[string]bool, raw []byte, at time.Time) *email {
	return m.addEmailAs("", mailboxes, keywords, raw, at)
}

// addEmailAs is addEmail under the id given ("" for a new one of the server's).
func (m *mail) addEmailAs(id string, mailboxes, keywords map[string]bool, raw []byte, at time.Time) *email {
	if at.IsZero() {
		at = time.Now().UTC().Truncate(time.Second)
		if !at.After(m.last) {
			at = m.last.Add(time.Second)
		}
	}
	if at.After(m.last) {
		m.last = at
	}
	if id == "" {
		id = m.newID("E")
	} else {
		m.next++ // the order made, as for one of the server's ids
	}
	e := &email{id: id, mailboxes: map[string]bool{}, keywords: map[string]bool{}, size: len(raw), received: at.UTC()}
	e.seq = m.next
	for k := range mailboxes {
		e.mailboxes[k] = true
	}
	for k, on := range keywords {
		if on {
			e.keywords[strings.ToLower(k)] = true
		}
	}
	e.blobID = m.keepBlob(raw, "message/rfc822")
	e.msg = parseMessage(raw, m.keepBlob)
	e.threadID = m.threadOf(e.msg)
	m.emails[e.id] = e
	m.emailLog.record(e.id, created)
	m.touch(e.mailboxes)
	return e
}

// threadOf is the thread of the message a message answers, else a new one.
func (m *mail) threadOf(msg *message) string {
	refs := append(msg.ids("In-Reply-To"), msg.ids("References")...)
	thread := ""
	for _, r := range refs {
		if t, ok := m.threads[r]; ok {
			thread = t
			break
		}
	}
	if thread == "" {
		thread = m.newID("T")
	}
	for _, id := range msg.ids("Message-ID") {
		if _, ok := m.threads[id]; !ok {
			m.threads[id] = thread
		}
	}
	return thread
}

// touch records the mailboxes' counts changed.
func (m *mail) touch(mailboxes map[string]bool) {
	ids := []string{}
	for id := range mailboxes {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if m.mailboxByID(id) != nil {
			m.boxLog.record(id, updated)
		}
	}
}

// AddMailbox makes a mailbox at the top level with the role ("" for none); its id.
func (s *Server) AddMailbox(name, role string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.states()
	b := s.addMailbox(name, "", role)
	s.announce(before)
	return b.id
}

// Deliver files a message in the mailbox named (by its name, else its role; made at the top level
// when there is none), received now; its Email id.
func (s *Server) Deliver(mailbox string, raw []byte) string {
	return s.DeliverAt(mailbox, raw, time.Time{})
}

// DeliverAt is Deliver received at a time of the test's choosing.
func (s *Server) DeliverAt(mailbox string, raw []byte, at time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.states()
	b := s.named(mailbox)
	if b == nil {
		b = s.addMailbox(mailbox, "", "")
	}
	e := s.addEmail(map[string]bool{b.id: true}, nil, append([]byte(nil), raw...), at)
	s.delivery++
	s.announce(before)
	return e.id
}

// DeliverAs is DeliverAt under an Email id of the test's choosing: the id another protocol gives
// the same mail (RFC 8474's EMAILID), as a server that offers both does.
func (s *Server) DeliverAs(id, mailbox string, raw []byte, at time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.states()
	b := s.named(mailbox)
	if b == nil {
		b = s.addMailbox(mailbox, "", "")
	}
	e := s.addEmailAs(id, map[string]bool{b.id: true}, nil, append([]byte(nil), raw...), at)
	s.delivery++
	s.announce(before)
	return e.id
}

// FileAlso puts every Email in the mailbox named too, made at the top level when there is none, as
// a client filing a copy does.
func (s *Server) FileAlso(mailbox string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.states()
	b := s.named(mailbox)
	if b == nil {
		b = s.addMailbox(mailbox, "", "")
	}
	for _, e := range s.sortedEmails() {
		e.mailboxes[b.id] = true
		s.emailLog.record(e.id, updated)
	}
	s.announce(before)
}

// SetQueryLimit makes n the most ids one Email/query answers (0 for maxQuery), as a server's own
// limit: a query asking for more is cut to it, its answer's limit saying so.
func (s *Server) SetQueryLimit(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queryLimit = n
}

// RefuseEmailUpdates makes every later Email/set update of an Email the server has answer
// notUpdated with a SetError of kind (such as "forbidden" or "overQuota", RFC 8620 › 5.3), the
// Email left as it was; "" takes updates again.
func (s *Server) RefuseEmailUpdates(kind string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.updateRefusal = kind
}

// MailboxID is the id of the mailbox with the name (else the role), "" for none.
func (s *Server) MailboxID(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.named(name); b != nil {
		return b.id
	}
	return ""
}

// Mailbox is a mailbox as the server holds it.
type Mailbox struct {
	ID, Name, ParentID, Role string
}

// Mailboxes is every mailbox, in the order made.
func (s *Server) Mailboxes() []Mailbox {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Mailbox{}
	for _, b := range s.mailboxes {
		out = append(out, Mailbox{ID: b.id, Name: b.name, ParentID: b.parentID, Role: b.role})
	}
	return out
}

// Email is an email as the server holds it: its mailboxes' ids and its keywords, sorted.
type Email struct {
	ID, BlobID, ThreadID string
	MailboxIDs, Keywords []string
	Raw                  []byte
	ReceivedAt           time.Time
}

// Emails is every email, in the order made.
func (s *Server) Emails() []Email {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Email{}
	for _, e := range s.sortedEmails() {
		out = append(out, Email{ID: e.id, BlobID: e.blobID, ThreadID: e.threadID, MailboxIDs: keys(e.mailboxes),
			Keywords: keys(e.keywords), Raw: append([]byte(nil), s.blobs[e.blobID].data...), ReceivedAt: e.received})
	}
	return out
}

// ForgetStates makes every Email and Mailbox state before now one the server cannot calculate
// changes from.
func (s *Server) ForgetStates() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emailLog.floor, s.emailLog.log = s.emailLog.state, nil
	s.boxLog.floor, s.boxLog.log = s.boxLog.state, nil
}

func keys(m map[string]bool) []string {
	out := []string{}
	for k, on := range m {
		if on {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

func (m *mail) sortedEmails() []*email {
	out := make([]*email, 0, len(m.emails))
	for _, e := range m.emails {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b *email) int { return cmp.Compare(a.seq, b.seq) })
	return out
}

// resolve is an id, or the id made for a creation id ("#c1").
func (r *request) resolve(id string) string {
	if c, ok := strings.CutPrefix(id, "#"); ok {
		if made, found := r.created[c]; found {
			return made
		}
	}
	return id
}

func decode(args map[string]json.RawMessage, v any) *methodError {
	data, err := json.Marshal(args)
	if err != nil || json.Unmarshal(data, v) != nil {
		return errorOf("invalidArguments")
	}
	return nil
}

// mailMethod runs a Mailbox or Email method.
func (s *Server) mailMethod(req *request, name string, args map[string]json.RawMessage) (map[string]any, *methodError) {
	switch name {
	case "Mailbox/get":
		return s.mailboxGet(req, args)
	case "Mailbox/changes":
		return s.changes(&s.boxLog, args, true)
	case "Mailbox/set":
		return s.mailboxSet(req, args)
	case "Email/get":
		return s.emailGet(req, args)
	case "Email/changes":
		return s.changes(&s.emailLog, args, false)
	case "Email/query":
		return s.emailQuery(args)
	case "Email/queryChanges":
		return nil, errorOf("cannotCalculateChanges")
	case "Email/set":
		return s.emailSet(req, args)
	case "Email/import":
		return s.emailImport(req, args)
	}
	return nil, errorOf("unknownMethod")
}

func (s *Server) changes(log *changeLog, args map[string]json.RawMessage, mailboxes bool) (map[string]any, *methodError) {
	var a struct {
		SinceState *string `json:"sinceState"`
		MaxChanges *int    `json:"maxChanges"`
	}
	if err := decode(args, &a); err != nil || a.SinceState == nil {
		return nil, errorOf("invalidArguments")
	}
	limit := maxQuery
	if a.MaxChanges != nil {
		if *a.MaxChanges < 1 {
			return nil, errorOf("invalidArguments")
		}
		limit = min(*a.MaxChanges, maxQuery)
	}
	out, newState, more, ok := log.since(*a.SinceState, limit)
	if !ok {
		return nil, errorOf("cannotCalculateChanges")
	}
	result := map[string]any{"accountId": AccountID, "oldState": *a.SinceState, "newState": strconv.FormatUint(newState, 10),
		"hasMoreChanges": more, "created": out[created], "updated": out[updated], "destroyed": out[destroyed]}
	if mailboxes {
		result["updatedProperties"] = nil
	}
	return result, nil
}

// counts is a mailbox's totalEmails, unreadEmails, totalThreads and unreadThreads.
func (m *mail) counts(id string) (int, int, int, int) {
	total, unread := 0, 0
	threads, unreadThreads := map[string]bool{}, map[string]bool{}
	for _, e := range m.emails {
		if !e.mailboxes[id] {
			continue
		}
		total++
		threads[e.threadID] = true
		if !e.keywords["$seen"] {
			unread++
			unreadThreads[e.threadID] = true
		}
	}
	return total, unread, len(threads), len(unreadThreads)
}

var mailboxProperties = []string{"id", "name", "parentId", "role", "sortOrder", "totalEmails", "unreadEmails",
	"totalThreads", "unreadThreads", "myRights", "isSubscribed"}

func (m *mail) mailboxObject(b *mailbox, props []string) map[string]any {
	total, unread, threads, unreadThreads := m.counts(b.id)
	all := map[string]any{"id": b.id, "name": b.name, "parentId": nullable(b.parentID), "role": nullable(b.role),
		"sortOrder": b.sortOrder, "totalEmails": total, "unreadEmails": unread, "totalThreads": threads,
		"unreadThreads": unreadThreads, "isSubscribed": b.subscribed,
		"myRights": map[string]bool{"mayReadItems": true, "mayAddItems": true, "mayRemoveItems": true, "maySetSeen": true,
			"maySetKeywords": true, "mayCreateChild": true, "mayRename": true, "mayDelete": true, "maySubmit": true}}
	out := map[string]any{"id": b.id}
	for _, p := range props {
		out[p] = all[p]
	}
	return out
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// getArgs are a /get's ids and properties, checked against the limit and the known properties.
func (s *Server) getArgs(req *request, args map[string]json.RawMessage, known, defaults []string, extra func(string) bool) ([]string, bool, []string, *methodError) {
	var a struct {
		IDs        *[]string `json:"ids"`
		Properties *[]string `json:"properties"`
	}
	if err := decode(args, &a); err != nil {
		return nil, false, nil, err
	}
	props := defaults
	if a.Properties != nil {
		props = *a.Properties
		for _, p := range props {
			if !slices.Contains(known, p) && (extra == nil || !extra(p)) {
				return nil, false, nil, errorOf("invalidArguments")
			}
		}
	}
	if a.IDs == nil {
		return nil, true, props, nil
	}
	if len(*a.IDs) > s.limits.MaxObjectsInGet {
		return nil, false, nil, errorOf("requestTooLarge")
	}
	ids := make([]string, 0, len(*a.IDs))
	for _, id := range *a.IDs {
		ids = append(ids, req.resolve(id))
	}
	return ids, false, props, nil
}

func (s *Server) mailboxGet(req *request, args map[string]json.RawMessage) (map[string]any, *methodError) {
	ids, all, props, err := s.getArgs(req, args, mailboxProperties, mailboxProperties, nil)
	if err != nil {
		return nil, err
	}
	list, notFound := []any{}, []string{}
	if all {
		for _, b := range s.mailboxes {
			list = append(list, s.mailboxObject(b, props))
		}
	}
	for _, id := range ids {
		if b := s.mailboxByID(id); b != nil {
			list = append(list, s.mailboxObject(b, props))
		} else {
			notFound = append(notFound, id)
		}
	}
	return map[string]any{"accountId": AccountID, "state": s.boxLog.String(), "list": list, "notFound": notFound}, nil
}

// setArgs are a /set's ifInState, create, update and destroy.
type setArgs struct {
	IfInState *string                               `json:"ifInState"`
	Create    map[string]map[string]json.RawMessage `json:"create"`
	Update    map[string]map[string]json.RawMessage `json:"update"`
	Destroy   []string                              `json:"destroy"`
}

func (s *Server) readSet(args map[string]json.RawMessage, log *changeLog, a *setArgs) *methodError {
	if err := decode(args, a); err != nil {
		return err
	}
	if len(a.Create)+len(a.Update)+len(a.Destroy) > s.limits.MaxObjectsInSet {
		return errorOf("requestTooLarge")
	}
	if a.IfInState != nil && *a.IfInState != log.String() {
		return errorOf("stateMismatch")
	}
	return nil
}

func setError(kind, description string) map[string]string {
	return map[string]string{"type": kind, "description": description}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func (s *Server) mailboxSet(req *request, args map[string]json.RawMessage) (map[string]any, *methodError) {
	var a setArgs
	if err := s.readSet(args, &s.boxLog, &a); err != nil {
		return nil, err
	}
	var removeEmails bool
	if raw, ok := args["onDestroyRemoveEmails"]; ok && json.Unmarshal(raw, &removeEmails) != nil {
		return nil, errorOf("invalidArguments")
	}
	oldState := s.boxLog.String()
	madeOK, notCreated := map[string]any{}, map[string]any{}
	for _, cid := range sortedKeys(a.Create) {
		b := &mailbox{subscribed: true}
		if bad := s.patchMailbox(req, b, a.Create[cid]); bad != "" {
			notCreated[cid] = setError("invalidProperties", bad)
			continue
		}
		b.id = s.newID("M")
		s.mailboxes = append(s.mailboxes, b)
		s.boxLog.record(b.id, created)
		req.created[cid] = b.id
		madeOK[cid] = map[string]any{"id": b.id, "totalEmails": 0, "unreadEmails": 0, "totalThreads": 0, "unreadThreads": 0}
	}
	updatedOK, notUpdated := map[string]any{}, map[string]any{}
	for _, raw := range sortedKeys(a.Update) {
		id := req.resolve(raw)
		b := s.mailboxByID(id)
		if b == nil {
			notUpdated[raw] = setError("notFound", "")
			continue
		}
		next := *b
		if bad := s.patchMailbox(req, &next, a.Update[raw]); bad != "" {
			notUpdated[raw] = setError("invalidProperties", bad)
			continue
		}
		*b = next
		s.boxLog.record(id, updated)
		updatedOK[id] = nil
	}
	destroyedOK, notDestroyed := []string{}, map[string]any{}
	for _, raw := range a.Destroy {
		id := req.resolve(raw)
		b := s.mailboxByID(id)
		switch {
		case b == nil:
			notDestroyed[raw] = setError("notFound", "")
		case slices.ContainsFunc(s.mailboxes, func(c *mailbox) bool { return c.parentID == id }):
			notDestroyed[raw] = setError("mailboxHasChild", "")
		case !removeEmails && s.holdsEmail(id):
			notDestroyed[raw] = setError("mailboxHasEmail", "")
		default:
			for _, e := range s.sortedEmails() {
				if !e.mailboxes[id] {
					continue
				}
				delete(e.mailboxes, id)
				if len(e.mailboxes) == 0 {
					delete(s.emails, e.id)
					s.emailLog.record(e.id, destroyed)
				} else {
					s.emailLog.record(e.id, updated)
				}
			}
			s.mailboxes = slices.DeleteFunc(s.mailboxes, func(c *mailbox) bool { return c.id == id })
			s.boxLog.record(id, destroyed)
			destroyedOK = append(destroyedOK, id)
		}
	}
	return map[string]any{"accountId": AccountID, "oldState": oldState, "newState": s.boxLog.String(),
		"created": madeOK, "notCreated": notCreated, "updated": updatedOK, "notUpdated": notUpdated,
		"destroyed": destroyedOK, "notDestroyed": notDestroyed}, nil
}

func (m *mail) holdsEmail(id string) bool {
	for _, e := range m.emails {
		if e.mailboxes[id] {
			return true
		}
	}
	return false
}

// patchMailbox applies a create's or an update's properties to b: "" when they are fine, else
// the property that is not.
func (s *Server) patchMailbox(req *request, b *mailbox, patch map[string]json.RawMessage) string {
	for _, k := range sortedKeys(patch) {
		v := patch[k]
		switch k {
		case "name":
			var name string
			if json.Unmarshal(v, &name) != nil || name == "" || len(name) > maxName {
				return k
			}
			b.name = name
		case "parentId":
			var parent *string
			if json.Unmarshal(v, &parent) != nil {
				return k
			}
			b.parentID = ""
			if parent != nil {
				b.parentID = req.resolve(*parent)
				if s.mailboxByID(b.parentID) == nil {
					return k
				}
			}
		case "role":
			var role *string
			if json.Unmarshal(v, &role) != nil {
				return k
			}
			b.role = ""
			if role != nil {
				b.role = strings.ToLower(*role)
			}
		case "sortOrder":
			if json.Unmarshal(v, &b.sortOrder) != nil || b.sortOrder < 0 {
				return k
			}
		case "isSubscribed":
			if json.Unmarshal(v, &b.subscribed) != nil {
				return k
			}
		default:
			return k
		}
	}
	if b.name == "" {
		return "name"
	}
	// No loop through the parents, no sibling of the same name, no role twice.
	seen := map[string]bool{b.id: true}
	for p := b.parentID; p != ""; {
		if seen[p] || len(seen) > len(s.mailboxes)+1 {
			return "parentId"
		}
		seen[p] = true
		parent := s.mailboxByID(p)
		if parent == nil {
			return "parentId"
		}
		p = parent.parentID
	}
	for _, c := range s.mailboxes {
		if c.id == b.id {
			continue
		}
		if c.parentID == b.parentID && c.name == b.name {
			return "name"
		}
		if b.role != "" && c.role == b.role {
			return "role"
		}
	}
	return ""
}

var defaultEmailProperties = []string{"id", "blobId", "threadId", "mailboxIds", "keywords", "size", "receivedAt",
	"messageId", "inReplyTo", "references", "sender", "from", "to", "cc", "bcc", "replyTo", "subject", "sentAt",
	"hasAttachment", "preview", "bodyValues", "textBody", "htmlBody", "attachments"}

var emailProperties = append(slices.Clone(defaultEmailProperties), "headers", "bodyStructure")

// bodyValueOptions are Email/get's arguments for body values.
type bodyValueOptions struct {
	FetchTextBodyValues bool `json:"fetchTextBodyValues"`
	FetchHTMLBodyValues bool `json:"fetchHTMLBodyValues"`
	FetchAllBodyValues  bool `json:"fetchAllBodyValues"`
	MaxBodyValueBytes   int  `json:"maxBodyValueBytes"`
}

func (s *Server) emailGet(req *request, args map[string]json.RawMessage) (map[string]any, *methodError) {
	ids, all, props, err := s.getArgs(req, args, emailProperties, defaultEmailProperties, isHeaderProperty)
	if err != nil {
		return nil, err
	}
	var opts bodyValueOptions
	if err := decode(args, &opts); err != nil || opts.MaxBodyValueBytes < 0 {
		return nil, errorOf("invalidArguments")
	}
	if all {
		if len(s.emails) > s.limits.MaxObjectsInGet {
			return nil, errorOf("requestTooLarge")
		}
		for _, e := range s.sortedEmails() {
			ids = append(ids, e.id)
		}
	}
	list, notFound := []any{}, []string{}
	for _, id := range ids {
		if e, ok := s.emails[id]; ok {
			list = append(list, emailObject(e, props, opts))
		} else {
			notFound = append(notFound, id)
		}
	}
	return map[string]any{"accountId": AccountID, "state": s.emailLog.String(), "list": list, "notFound": notFound}, nil
}

func (s *Server) emailQuery(args map[string]json.RawMessage) (map[string]any, *methodError) {
	var a struct {
		Filter json.RawMessage `json:"filter"`
		Sort   []struct {
			Property    string `json:"property"`
			IsAscending *bool  `json:"isAscending"`
		} `json:"sort"`
		Position       int     `json:"position"`
		Anchor         *string `json:"anchor"`
		AnchorOffset   int     `json:"anchorOffset"`
		Limit          *int    `json:"limit"`
		CalculateTotal bool    `json:"calculateTotal"`
	}
	if err := decode(args, &a); err != nil {
		return nil, err
	}
	match := func(*email) bool { return true }
	if len(a.Filter) > 0 && string(a.Filter) != "null" {
		var err *methodError
		if match, err = compileFilter(a.Filter, 0); err != nil {
			return nil, err
		}
	}
	found := []*email{}
	for _, e := range s.sortedEmails() {
		if match(e) {
			found = append(found, e)
		}
	}
	type order struct {
		property  string
		ascending bool
	}
	sorts := []order{{"receivedAt", false}}
	if len(a.Sort) > 0 {
		sorts = nil
		for _, c := range a.Sort {
			if c.Property != "receivedAt" && c.Property != "size" {
				return nil, errorOf("unsupportedSort")
			}
			sorts = append(sorts, order{c.Property, c.IsAscending == nil || *c.IsAscending})
		}
	}
	slices.SortStableFunc(found, func(x, y *email) int {
		for _, o := range sorts {
			c := 0
			if o.property == "size" {
				c = cmp.Compare(x.size, y.size)
			} else {
				c = x.received.Compare(y.received)
			}
			if !o.ascending {
				c = -c
			}
			if c != 0 {
				return c
			}
		}
		return cmp.Compare(x.seq, y.seq)
	})
	start := a.Position
	if a.Anchor != nil {
		i := slices.IndexFunc(found, func(e *email) bool { return e.id == *a.Anchor })
		if i < 0 {
			return nil, errorOf("anchorNotFound")
		}
		start = max(i+a.AnchorOffset, 0)
	} else if start < 0 {
		start = max(len(found)+start, 0)
	}
	start = min(start, len(found))
	// The server's own limit (RFC 8620 §5.5): a limit asked over it, or none asked, is cut to it,
	// and the answer says so.
	most := cmp.Or(s.queryLimit, maxQuery)
	asked := len(found) - start
	if a.Limit != nil {
		if *a.Limit < 0 {
			return nil, errorOf("invalidArguments")
		}
		asked = *a.Limit
	}
	result := map[string]any{"accountId": AccountID, "queryState": s.emailLog.String(), "canCalculateChanges": false,
		"position": start}
	if asked > most {
		asked = most
		result["limit"] = most
	}
	end := min(start+asked, len(found))
	ids := []string{}
	for _, e := range found[start:end] {
		ids = append(ids, e.id)
	}
	result["ids"] = ids
	if a.CalculateTotal {
		result["total"] = len(found)
	}
	return result, nil
}

// compileFilter is an Email/query filter (RFC 8621 §4.4.1) as a test of an email.
func compileFilter(raw json.RawMessage, depth int) (func(*email) bool, *methodError) {
	if depth > maxFilterDepth {
		return nil, errorOf("unsupportedFilter")
	}
	var f map[string]json.RawMessage
	if json.Unmarshal(raw, &f) != nil {
		return nil, errorOf("invalidArguments")
	}
	if op, ok := f["operator"]; ok {
		var operator string
		var conditions []json.RawMessage
		if json.Unmarshal(op, &operator) != nil || json.Unmarshal(f["conditions"], &conditions) != nil {
			return nil, errorOf("invalidArguments")
		}
		tests := []func(*email) bool{}
		for _, c := range conditions {
			test, err := compileFilter(c, depth+1)
			if err != nil {
				return nil, err
			}
			tests = append(tests, test)
		}
		switch operator {
		case "AND":
			return func(e *email) bool { return allOf(tests, e) }, nil
		case "OR":
			return func(e *email) bool { return slices.ContainsFunc(tests, func(t func(*email) bool) bool { return t(e) }) }, nil
		case "NOT":
			return func(e *email) bool {
				return !slices.ContainsFunc(tests, func(t func(*email) bool) bool { return t(e) })
			}, nil
		}
		return nil, errorOf("unsupportedFilter")
	}
	tests := []func(*email) bool{}
	for _, k := range sortedKeys(f) {
		test, err := condition(k, f[k])
		if err != nil {
			return nil, err
		}
		tests = append(tests, test)
	}
	return func(e *email) bool { return allOf(tests, e) }, nil
}

func allOf(tests []func(*email) bool, e *email) bool {
	for _, t := range tests {
		if !t(e) {
			return false
		}
	}
	return true
}

// condition is one property of a FilterCondition.
func condition(k string, v json.RawMessage) (func(*email) bool, *methodError) {
	bad := errorOf("invalidArguments")
	var text string
	textual := func(of func(*email) string) (func(*email) bool, *methodError) {
		if json.Unmarshal(v, &text) != nil {
			return nil, bad
		}
		needle := strings.ToLower(text)
		return func(e *email) bool { return strings.Contains(strings.ToLower(of(e)), needle) }, nil
	}
	switch k {
	case "inMailbox":
		if json.Unmarshal(v, &text) != nil {
			return nil, bad
		}
		return func(e *email) bool { return e.mailboxes[text] }, nil
	case "inMailboxOtherThan":
		var ids []string
		if json.Unmarshal(v, &ids) != nil {
			return nil, bad
		}
		return func(e *email) bool {
			for id := range e.mailboxes {
				if !slices.Contains(ids, id) {
					return true
				}
			}
			return false
		}, nil
	case "before", "after":
		var at time.Time
		if json.Unmarshal(v, &at) != nil {
			return nil, bad
		}
		if k == "before" {
			return func(e *email) bool { return e.received.Before(at) }, nil
		}
		return func(e *email) bool { return !e.received.Before(at) }, nil
	case "minSize", "maxSize":
		var n int
		if json.Unmarshal(v, &n) != nil {
			return nil, bad
		}
		if k == "minSize" {
			return func(e *email) bool { return e.size >= n }, nil
		}
		return func(e *email) bool { return e.size < n }, nil
	case "hasKeyword", "notKeyword":
		if json.Unmarshal(v, &text) != nil {
			return nil, bad
		}
		keyword, want := strings.ToLower(text), k == "hasKeyword"
		return func(e *email) bool { return e.keywords[keyword] == want }, nil
	case "hasAttachment":
		var want bool
		if json.Unmarshal(v, &want) != nil {
			return nil, bad
		}
		return func(e *email) bool { return (len(e.msg.structure().attachments) > 0) == want }, nil
	case "from", "to", "cc", "bcc", "subject":
		name := map[string]string{"from": "From", "to": "To", "cc": "Cc", "bcc": "Bcc", "subject": "Subject"}[k]
		return textual(func(e *email) string { return e.msg.text(name) })
	case "body":
		return textual(func(e *email) string { return e.msg.bodyText() })
	case "header":
		var h []string
		if json.Unmarshal(v, &h) != nil || len(h) == 0 || len(h) > 2 {
			return nil, bad
		}
		if len(h) == 1 {
			return func(e *email) bool { return e.msg.text(h[0]) != "" }, nil
		}
		needle := strings.ToLower(h[1])
		return func(e *email) bool { return strings.Contains(strings.ToLower(e.msg.text(h[0])), needle) }, nil
	case "text":
		return textual(func(e *email) string {
			return strings.Join([]string{e.msg.text("From"), e.msg.text("To"), e.msg.text("Cc"), e.msg.text("Bcc"),
				e.msg.text("Subject"), e.msg.bodyText()}, "\n")
		})
	}
	return nil, errorOf("unsupportedFilter")
}

func (s *Server) emailSet(req *request, args map[string]json.RawMessage) (map[string]any, *methodError) {
	var a setArgs
	if err := s.readSet(args, &s.emailLog, &a); err != nil {
		return nil, err
	}
	oldState := s.emailLog.String()
	notCreated := map[string]any{}
	for cid := range a.Create {
		notCreated[cid] = setError("forbidden", "this server makes an Email only by Email/import")
	}
	updatedOK, notUpdated := map[string]any{}, map[string]any{}
	for _, raw := range sortedKeys(a.Update) {
		id := req.resolve(raw)
		e, ok := s.emails[id]
		if !ok {
			notUpdated[raw] = setError("notFound", "")
			continue
		}
		if s.updateRefusal != "" {
			notUpdated[raw] = setError(s.updateRefusal, "")
			continue
		}
		mailboxes, keywords, bad := s.patchEmail(e, a.Update[raw])
		if bad != "" {
			notUpdated[raw] = setError("invalidProperties", bad)
			continue
		}
		touched := map[string]bool{}
		for k := range e.mailboxes {
			touched[k] = true
		}
		for k := range mailboxes {
			touched[k] = true
		}
		e.mailboxes, e.keywords = mailboxes, keywords
		s.emailLog.record(id, updated)
		s.touch(touched)
		updatedOK[id] = nil
	}
	destroyedOK, notDestroyed := []string{}, map[string]any{}
	for _, raw := range a.Destroy {
		id := req.resolve(raw)
		e, ok := s.emails[id]
		if !ok {
			notDestroyed[raw] = setError("notFound", "")
			continue
		}
		delete(s.emails, id)
		s.emailLog.record(id, destroyed)
		s.touch(e.mailboxes)
		destroyedOK = append(destroyedOK, id)
	}
	return map[string]any{"accountId": AccountID, "oldState": oldState, "newState": s.emailLog.String(),
		"created": map[string]any{}, "notCreated": notCreated, "updated": updatedOK, "notUpdated": notUpdated,
		"destroyed": destroyedOK, "notDestroyed": notDestroyed}, nil
}

// patchEmail is the email's mailboxes and keywords after the patch, or the property that is wrong.
func (s *Server) patchEmail(e *email, patch map[string]json.RawMessage) (map[string]bool, map[string]bool, string) {
	mailboxes, keywords := map[string]bool{}, map[string]bool{}
	for k := range e.mailboxes {
		mailboxes[k] = true
	}
	for k := range e.keywords {
		keywords[k] = true
	}
	for _, k := range sortedKeys(patch) {
		v := patch[k]
		switch {
		case k == "keywords" || k == "mailboxIds":
			var whole map[string]bool
			if json.Unmarshal(v, &whole) != nil {
				return nil, nil, k
			}
			target := keywords
			if k == "mailboxIds" {
				target = mailboxes
			}
			clear(target)
			for name, on := range whole {
				if !on {
					return nil, nil, k
				}
				if k == "keywords" {
					name = strings.ToLower(name)
				}
				target[name] = true
			}
		case strings.HasPrefix(k, "keywords/") || strings.HasPrefix(k, "mailboxIds/"):
			property, name, _ := strings.Cut(k, "/")
			var on *bool
			if json.Unmarshal(v, &on) != nil || on != nil && !*on || name == "" {
				return nil, nil, k
			}
			target := mailboxes
			if property == "keywords" {
				target, name = keywords, strings.ToLower(name)
			}
			if on == nil {
				delete(target, name)
			} else {
				target[name] = true
			}
		default:
			return nil, nil, k
		}
	}
	if len(mailboxes) == 0 {
		return nil, nil, "mailboxIds"
	}
	for id := range mailboxes {
		if s.mailboxByID(id) == nil {
			return nil, nil, "mailboxIds"
		}
	}
	return mailboxes, keywords, ""
}

func (s *Server) emailImport(req *request, args map[string]json.RawMessage) (map[string]any, *methodError) {
	var a struct {
		IfInState *string `json:"ifInState"`
		Emails    map[string]struct {
			BlobID     string          `json:"blobId"`
			MailboxIDs map[string]bool `json:"mailboxIds"`
			Keywords   map[string]bool `json:"keywords"`
			ReceivedAt *time.Time      `json:"receivedAt"`
		} `json:"emails"`
	}
	if err := decode(args, &a); err != nil || a.Emails == nil {
		return nil, errorOf("invalidArguments")
	}
	if len(a.Emails) > s.limits.MaxObjectsInSet {
		return nil, errorOf("requestTooLarge")
	}
	if a.IfInState != nil && *a.IfInState != s.emailLog.String() {
		return nil, errorOf("stateMismatch")
	}
	oldState := s.emailLog.String()
	madeOK, notCreated := map[string]any{}, map[string]any{}
	for _, cid := range sortedKeys(a.Emails) {
		in := a.Emails[cid]
		b, ok := s.blobs[req.resolve(in.BlobID)]
		if !ok {
			notCreated[cid] = setError("blobNotFound", "")
			continue
		}
		mailboxes := map[string]bool{}
		for id, on := range in.MailboxIDs {
			if on {
				mailboxes[req.resolve(id)] = true
			}
		}
		if len(mailboxes) == 0 || slices.ContainsFunc(keys(mailboxes), func(id string) bool { return s.mailboxByID(id) == nil }) {
			notCreated[cid] = setError("invalidProperties", "mailboxIds")
			continue
		}
		var at time.Time
		if in.ReceivedAt != nil {
			at = *in.ReceivedAt
		}
		e := s.addEmail(mailboxes, in.Keywords, b.data, at)
		req.created[cid] = e.id
		madeOK[cid] = map[string]any{"id": e.id, "blobId": e.blobID, "threadId": e.threadID, "size": e.size}
	}
	return map[string]any{"accountId": AccountID, "oldState": oldState, "newState": s.emailLog.String(),
		"created": madeOK, "notCreated": notCreated}, nil
}

// upload keeps the request's body as a blob (RFC 8620 §6.1).
func (s *Server) upload(r *http.Request) (int, any) {
	if r.Method != "POST" {
		return http.StatusMethodNotAllowed, problem{Type: "urn:ietf:params:jmap:error:notRequest", Status: 405}
	}
	if account := strings.Trim(strings.TrimPrefix(r.URL.Path, "/jmap/upload/"), "/"); account != AccountID {
		return http.StatusNotFound, problem{Type: "urn:ietf:params:jmap:error:accountNotFound", Status: 404}
	}
	s.mu.Lock()
	limit := s.limits.MaxSizeUpload
	s.mu.Unlock()
	data, ok := readBody(r, limit)
	if !ok {
		return http.StatusRequestEntityTooLarge, problem{Type: "urn:ietf:params:jmap:error:limit", Status: 413, Limit: "maxSizeUpload"}
	}
	typ := r.Header.Get("Content-Type")
	if typ == "" || len(typ) > 255 {
		typ = "application/octet-stream"
	}
	s.mu.Lock()
	id := s.keepBlob(data, typ)
	s.mu.Unlock()
	return http.StatusCreated, map[string]any{"accountId": AccountID, "blobId": id, "type": typ, "size": len(data)}
}

// download answers a blob (RFC 8620 §6.2): /jmap/download/{accountId}/{blobId}/{name}?accept=type.
func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	defer s.leave(false)
	if !s.enter(false) {
		writeProblem(w, http.StatusTooManyRequests, "limit", "maxConcurrentRequests")
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/jmap/download/"), "/")
	s.mu.Lock()
	var b blob
	ok := len(parts) == 3 && parts[0] == AccountID
	if ok {
		b, ok = s.blobs[parts[1]]
	}
	ok = ok && !s.lostBlobs
	s.mu.Unlock()
	s.holdBack(r.Context())
	if r.Method != "GET" || !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	typ := r.URL.Query().Get("accept")
	if typ == "" || len(typ) > 255 || strings.ContainsAny(typ, "\r\n") {
		typ = b.typ
	}
	w.Header().Set("Content-Type", typ)
	w.Header().Set("Content-Length", strconv.Itoa(len(b.data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b.data)
}
