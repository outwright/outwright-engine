// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import "strings"

// A server that asks its clients to wait (RFC 5530): AskToWait answers a command NO with a code
// such as UNAVAILABLE, LIMIT or INUSE, ByeAtGreeting turns connections away at the greeting.

// asking is how a command is asked to wait: its code, and how many more times.
type asking struct {
	code  string
	times int
}

// AskToWait makes the next times commands verb (FETCH for UID FETCH as well) answer
// NO [code] before anything else.
func (s *Server) AskToWait(verb, code string, times int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.asks == nil {
		s.asks = map[string]*asking{}
	}
	s.asks[strings.ToUpper(verb)] = &asking{code: code, times: times}
}

// ByeAtGreeting makes the next times connections greeted * BYE [code] and closed.
func (s *Server) ByeAtGreeting(code string, times int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byeCode, s.byes = code, times
}

// asksToWait answers cmd NO [code] when AskToWait set it to; true when it did.
func (s *Server) asksToWait(id int, cmd command) bool {
	a := s.asks[cmd.verb]
	if a == nil || a.times <= 0 {
		return false
	}
	a.times--
	s.reply(id, cmd.tag+" NO ["+a.code+"] Try again later")
	return true
}

// byeGreeting is the greeting that turns a connection away, when ByeAtGreeting set one.
func (s *Server) byeGreeting() (string, bool) {
	if s.byes <= 0 {
		return "", false
	}
	s.byes--
	return "* BYE [" + s.byeCode + "] Too busy, try again later", true
}
