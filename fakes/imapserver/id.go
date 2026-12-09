// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"maps"
	"slices"
	"strings"
)

// The server's identity (IMAP ID, RFC 2971), off unless a test gives one.

// Identify makes the server offer ID and answer it with these fields.
func (s *Server) Identify(fields map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.identity = maps.Clone(fields)
	if s.identity == nil {
		s.identity = map[string]string{}
	}
}

// IDRequests is how many ID commands came, offered or not.
func (s *Server) IDRequests() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.idRequests
}

// answerID answers `ID (client fields)` or `ID NIL` with the server's fields.
func (s *Server) answerID(id int, tag string) {
	s.idRequests++
	if s.identity == nil {
		s.reply(id, tag+" BAD ID not offered")
		return
	}
	var pairs []string
	for _, k := range slices.Sorted(maps.Keys(s.identity)) {
		pairs = append(pairs, quoted(k)+" "+quoted(s.identity[k]))
	}
	s.reply(id, "* ID ("+strings.Join(pairs, " ")+")")
	s.reply(id, tag+" OK ID completed")
}
