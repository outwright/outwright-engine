// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"slices"
	"strconv"
	"strings"
)

// The folder commands, as Sources/OutwrightFakes/FakeIMAPServer+FolderEdits.swift: RENAME (the
// subfolders go along), DELETE (refused while subfolders remain, as Dovecot does), SUBSCRIBE,
// UNSUBSCRIBE, LSUB and STATUS (MESSAGES); Refuse makes any of them, CREATE, SELECT, MOVE and
// COPY refuse.

// refusal is a command refused for a folder: the answer, and how many more times (0: always).
type refusal struct {
	answer string
	times  int
}

// Refuse makes the next times commands verb on path answer answer (such as "NO" or "NO [CANNOT]");
// times 0 refuses every one. A MOVE or COPY is refused by the folder it goes to.
func (s *Server) Refuse(verb, path, answer string, times int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused[strings.ToUpper(verb)+" "+key(path)] = &refusal{answer: answer, times: times}
}

// Subscribed is the subscribed folders, in order.
func (s *Server) Subscribed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for path := range s.subscribed {
		out = append(out, path)
	}
	slices.Sort(out)
	return out
}

// refuses answers a refusal of verb on path, when one is set; true when it did.
// RefuseInUse makes RENAME and DELETE of a folder a session has selected NO [INUSE] (RFC 5530), as
// some servers answer.
func (s *Server) RefuseInUse() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuseInUse = true
}

// inUse is whether RENAME or DELETE of path is refused, a session having it selected.
func (s *Server) inUse(path string) bool {
	if !s.refuseInUse {
		return false
	}
	for _, sess := range s.sessions {
		if sess != nil && sess.selected == path {
			return true
		}
	}
	return false
}

func (s *Server) refuses(id int, tag, verb, path string) bool {
	k := verb + " " + path
	r := s.refused[k]
	if r == nil {
		return false
	}
	if r.times > 0 {
		r.times--
		if r.times == 0 {
			delete(s.refused, k)
		}
	}
	s.reply(id, tag+" "+r.answer+" Refused")
	return true
}

// children is the folders under path, by the server's delimiter.
func (s *Server) children(path string) []string {
	var out []string
	for _, p := range s.folderOrder {
		if strings.HasPrefix(p, path+s.delimiter) {
			out = append(out, p)
		}
	}
	return out
}

func (s *Server) rename(id int, tag string, arguments []token) {
	from, ok := firstPath(arguments)
	if !ok || len(arguments) < 2 {
		s.reply(id, tag+" BAD Missing mailbox")
		return
	}
	text, ok := arguments[1].text()
	to := key(text)
	switch {
	case !ok || to == "":
		s.reply(id, tag+" BAD Missing mailbox")
	case s.refuses(id, tag, "RENAME", from):
	case s.inUse(from):
		s.reply(id, tag+" NO [INUSE] Mailbox in use")
	case s.folders[from] == nil:
		s.reply(id, tag+" NO [NONEXISTENT] No such mailbox")
	case s.folders[to] != nil:
		s.reply(id, tag+" NO [ALREADYEXISTS] Mailbox exists")
	default:
		for _, p := range append([]string{from}, s.children(from)...) {
			moved := to + strings.TrimPrefix(p, from)
			s.folders[moved] = s.folders[p]
			delete(s.folders, p)
			i := slices.Index(s.folderOrder, p)
			s.folderOrder[i] = moved
			// Subscriptions stay with the old names: the client moves them (RFC 3501 6.3.5).
		}
		s.reply(id, tag+" OK RENAME completed")
	}
}

func (s *Server) deleteFolder(id int, tag string, arguments []token) {
	path, ok := firstPath(arguments)
	switch {
	case !ok || path == "":
		s.reply(id, tag+" BAD Missing mailbox")
	case s.refuses(id, tag, "DELETE", path):
	case s.inUse(path):
		s.reply(id, tag+" NO [INUSE] Mailbox in use")
	case path == "INBOX":
		s.reply(id, tag+" NO The Inbox stays")
	case s.folders[path] == nil:
		s.reply(id, tag+" NO [NONEXISTENT] No such mailbox")
	case len(s.children(path)) > 0:
		s.reply(id, tag+" NO [HASCHILDREN] Mailbox has children")
	default:
		delete(s.folders, path)
		s.folderOrder = slices.DeleteFunc(s.folderOrder, func(p string) bool { return p == path })
		delete(s.subscribed, path)
		s.reply(id, tag+" OK DELETE completed")
	}
}

func (s *Server) subscribe(id int, tag string, arguments []token, on bool) {
	verb := "UNSUBSCRIBE"
	if on {
		verb = "SUBSCRIBE"
	}
	path, ok := firstPath(arguments)
	switch {
	case !ok || path == "":
		s.reply(id, tag+" BAD Missing mailbox")
	case s.refuses(id, tag, verb, path):
	case on:
		s.subscribed[path] = true
		s.reply(id, tag+" OK SUBSCRIBE completed")
	default:
		delete(s.subscribed, path)
		s.reply(id, tag+" OK UNSUBSCRIBE completed")
	}
}

func (s *Server) lsub(id int, tag string) {
	for _, path := range s.folderOrder {
		if s.subscribed[path] {
			s.reply(id, `* LSUB () "`+s.delimiter+`" `+quoted(path))
		}
	}
	s.reply(id, tag+" OK LSUB completed")
}

func (s *Server) status(id int, tag string, arguments []token) {
	path, ok := firstPath(arguments)
	f := s.folders[path]
	switch {
	case !ok:
		s.reply(id, tag+" BAD Missing mailbox")
	case s.refuses(id, tag, "STATUS", path):
	case f == nil:
		s.reply(id, tag+" NO [NONEXISTENT] No such mailbox")
	default:
		s.reply(id, "* STATUS "+quoted(path)+" (MESSAGES "+strconv.Itoa(len(f.messages))+")")
		s.reply(id, tag+" OK STATUS completed")
	}
}

// Folders is every folder the server has, in order.
func (s *Server) Folders() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.folderOrder)
}
