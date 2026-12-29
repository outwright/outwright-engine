// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// Message is a stored message as a test reads it back.
type Message struct {
	UID   uint32
	Flags []string // sorted
	Data  []byte
}

// AddFolder adds a folder (specialUse such as `\Sent`, "" for none); for a folder there already,
// it sets its special use.
func (s *Server) AddFolder(path, specialUse string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addFolder(path, specialUse)
}

func (s *Server) addFolder(path, specialUse string) {
	k := key(path)
	if f := s.folders[k]; f != nil {
		f.specialUse = specialUse
		return
	}
	s.folderOrder = append(s.folderOrder, k)
	s.folders[k] = &folder{specialUse: specialUse, uidValidity: uint32(len(s.folderOrder)), uidNext: 1, highestModSeq: 1}
}

// Deliver stores a message and returns its UID, adding the folder when there is none. Its
// internal date is its Date header, else now. Sessions idling in the folder are told at once.
func (s *Server) Deliver(message []byte, path string, flags ...string) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key(path)
	if s.folders[k] == nil {
		s.addFolder(k, "")
	}
	set := map[string]bool{}
	for _, flag := range flags {
		set[flag] = true
	}
	uid, ok := s.store(message, set, messageDate(message), k)
	if !ok {
		return 0
	}
	s.tellIdlers(k)
	s.tellNotified(k)
	return uid
}

// DeliverAt is Deliver with the message's internal date (its arrival) given apart from its Date
// header.
func (s *Server) DeliverAt(message []byte, path string, arrived time.Time, flags ...string) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key(path)
	if s.folders[k] == nil {
		s.addFolder(k, "")
	}
	set := map[string]bool{}
	for _, flag := range flags {
		set[flag] = true
	}
	uid, ok := s.store(message, set, arrived, k)
	if !ok {
		return 0
	}
	s.tellIdlers(k)
	s.tellNotified(k)
	return uid
}

// CopyMessage copies the message uid of from into to as another client's COPY or MOVE does,
// keeping its internal date (RFC 3501 › 6.4.7), and returns its UID there; 0 when there is none.
func (s *Server) CopyMessage(from, to string, uid uint32) uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.folders[key(from)]
	if f == nil {
		return 0
	}
	for _, m := range f.messages {
		if m.uid == uid {
			copied, _ := s.storeAs(m.data, map[string]bool{}, m.internalDate, key(to), m.emailID)
			s.tellIdlers(key(to))
			s.tellNotified(key(to))
			return copied
		}
	}
	return 0
}

// tellIdlers tells the sessions idling in the folder its size at once, as a server does when mail
// comes to it (RFC 2177). s.mu is held.
func (s *Server) tellIdlers(path string) {
	f := s.folders[path]
	if f == nil {
		return
	}
	count := len(f.messages)
	for _, sess := range s.sessions {
		if sess.idleTag != "" && sess.selected == path {
			sess.told = f.uidNext
			sess.out.send(wireLine("* " + itoa(count) + " EXISTS"))
		}
	}
}

// Messages is the folder's messages in order.
func (s *Server) Messages(path string) []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.folders[key(path)]
	if f == nil {
		return nil
	}
	out := make([]Message, 0, len(f.messages))
	for _, m := range f.messages {
		out = append(out, Message{UID: m.uid, Flags: sortedFlags(m.flags), Data: m.data})
	}
	return out
}

// SetUIDValidity sets the folder's UIDVALIDITY.
func (s *Server) SetUIDValidity(path string, value uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.folders[key(path)]; f != nil {
		f.uidValidity = value
	}
}

// capabilityList is what the server offers once signed in.
func (s *Server) capabilityList(sess *session) string {
	list := append([]string{"IMAP4rev1", "IDLE", "SPECIAL-USE", "LITERAL+"}, s.resyncCapabilities()...)
	if !s.opts.NoUIDPlus {
		list = append(list, "UIDPLUS")
	}
	if !s.opts.NoMove {
		list = append(list, "MOVE")
	}
	if s.offersUnselect {
		list = append(list, "UNSELECT")
	}
	if s.identity != nil {
		list = append(list, "ID")
	}
	if s.meta.offered {
		list = append(list, "METADATA")
	}
	if s.offersStartTLS(sess) {
		list = append(list, "STARTTLS", "LOGINDISABLED")
	}
	if s.namespace {
		list = append(list, "NAMESPACE")
	}
	if s.gmail {
		list = append(list, "X-GM-EXT-1")
	}
	if s.objectID {
		list = append(list, "OBJECTID")
	}
	list = append(list, s.extensionCapabilities()...)
	if len(s.oauthTokens) > 0 {
		list = append(list, "AUTH=XOAUTH2")
	}
	if s.offersBearer {
		list = append(list, "AUTH=OAUTHBEARER")
	}
	if (len(s.oauthTokens) > 0 || s.offersBearer) && s.offersSASLIR {
		list = append(list, "SASL-IR")
	}
	return strings.Join(list, " ")
}

// Renumber numbers the folder's messages anew from 1, under a new UIDVALIDITY, as a server does
// when it rebuilds a folder. A session with the folder selected is ended (BYE): a message's UID
// never changes within a session (RFC 3501 › 2.3.1.1).
func (s *Server) Renumber(path string, uidValidity uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.folders[key(path)]
	if f == nil {
		return
	}
	for _, sess := range s.sessions {
		if sess.selected != "" && key(sess.selected) == key(path) {
			sess.out.send(wireLine("* BYE The folder was rebuilt"))
			sess.out.close()
		}
	}
	for i := range f.messages {
		f.messages[i].uid = uint32(i + 1)
	}
	f.uidNext = uint32(len(f.messages) + 1)
	f.uidValidity = uidValidity
}

// OmitSizes makes FETCH leave RFC822.SIZE out of its answers, as some servers do.
func (s *Server) OmitSizes() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.omitSizes = true
}

// ReportSizesAs makes FETCH answer n as every message's RFC822.SIZE, as a server that estimates
// it (Exchange's default) does.
func (s *Server) ReportSizesAs(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sizeAs = n
}

// ReportPartSizesAs makes BODYSTRUCTURE answer n as every part's size, as a server that lies about
// them.
func (s *Server) ReportPartSizesAs(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.partSizeAs = n
}

// FetchedBytes is how many bytes the FETCH answers sent so far came to.
func (s *Server) FetchedBytes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fetchedBytes
}

// IgnoreRanges makes FETCH answer the whole message for BODY.PEEK[]<offset.count>.
func (s *Server) IgnoreRanges() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ranges = rangesIgnored
}

// AnswerRangesFromTheStart makes FETCH answer BODY.PEEK[]<offset.count> from offset 0, its origin
// said so, whatever offset was asked.
func (s *Server) AnswerRangesFromTheStart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ranges = rangesFromStart
}

// ChangeBetweenReads makes every range of a message come from another making of it, as a server
// that converts mail to MIME for each read (with new boundaries) does.
func (s *Server) ChangeBetweenReads() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.changing = true
}

// NilFromTheEnd makes FETCH answer NIL for a range that starts back bytes before a message's end
// or later (NilFromTheEnd(0): past its end).
func (s *Server) NilFromTheEnd(back int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nilFrom = back
}

// RangeReads is how many ranges of a whole message FETCH has answered.
func (s *Server) RangeReads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rangeReads
}

// LeaveOutOfList makes LIST leave the folder out (a server that answers LIST wrongly); it still
// works otherwise.
func (s *Server) LeaveOutOfList(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unlisted[key(path)] = true
}

// StopAnswering makes the server read commands and never answer them (a server that hangs).
func (s *Server) StopAnswering() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.silent = true
}

// IdlingSessions is how many sessions are idling now.
func (s *Server) IdlingSessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, sess := range s.sessions {
		if sess.idleTag != "" {
			n++
		}
	}
	return n
}

// WaitUntilIdling returns once a session is idling (a test's signal to deliver), or the server
// has stopped. A server that never idles fails t when wait.Limit passes.
func (s *Server) WaitUntilIdling(t testing.TB) {
	t.Helper()
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	for _, sess := range s.sessions {
		if sess.idleTag != "" {
			s.mu.Unlock()
			return
		}
	}
	w := make(chan struct{})
	s.idleWaiters = append(s.idleWaiters, w)
	s.mu.Unlock()
	wait.Recv(t, "the engine to start idling", w)
}

// LoginAttempts is how many LOGIN commands came.
func (s *Server) LoginAttempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loginAttempts
}

// TokenAttempts is every XOAUTH2 and OAUTHBEARER sign-in the server received, in order.
func (s *Server) TokenAttempts() []fakes.TokenAttempt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fakes.TokenAttempt(nil), s.tokenAttempts...)
}

// DropNextConnection makes the next connection close when it sends the command after
// afterCommands of them.
func (s *Server) DropNextConnection(afterCommands int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingDrop = max(afterCommands, 0)
}

// DropAtAppend makes the next APPEND to path close its connection instead of answering: before
// the message is stored, or (afterStoring) once it is, so the client never hears that it was.
func (s *Server) DropAtAppend(path string, afterStoring bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendDrop = &appendDrop{path: key(path), afterStoring: afterStoring}
}

// KeepFoldersUnderInbox makes folders live under the Inbox, as `INBOX.Sent` (a Courier-style
// server): LIST names `.` as the delimiter, CREATE refuses a folder anywhere else, and NAMESPACE
// (RFC 2342) says so when announcingNamespace (Swift's default).
func (s *Server) KeepFoldersUnderInbox(announcingNamespace bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.delimiter = "."
	s.underInbox = true
	s.namespace = announcingNamespace
}

// RefuseNextAppend makes the next APPEND to path be answered NO (a full mailbox), the connection
// kept.
func (s *Server) RefuseNextAppend(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendRefusal = key(path)
}

func itoa(n int) string { return u64(uint64(max(n, 0))) }
