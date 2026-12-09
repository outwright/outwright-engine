// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package smtpserver

import (
	"slices"
	"strings"
)

// AcceptPassword makes password the account's from now on (one with CR or LF, say).
func (s *Server) AcceptPassword(password string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.password = password
}

// AcceptAllRecipients takes every recipient from now on, whatever the server was made to refuse.
func (s *Server) AcceptAllRecipients() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusedOnce = map[string]int{}
	s.o.RejectRecipient = ""
}

// RefuseRecipientOnce refuses the next RCPT TO for recipient with code; after that it is taken.
func (s *Server) RefuseRecipientOnce(recipient string, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusedOnce[recipient] = code
}

// RefuseRecipient refuses every RCPT TO for recipient with code from now on, until
// AcceptAllRecipients.
func (s *Server) RefuseRecipient(recipient string, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.o.RejectRecipient, s.o.RejectCode = recipient, code
}

// Announce makes EHLO answer with these lines (after the first 250-), instead of the usual ones.
func (s *Server) Announce(lines []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ehloLines = slices.Clone(lines)
}

// Greet greets a new connection with these raw lines, as they are, instead of 220.
func (s *Server) Greet(lines []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.greeting = slices.Clone(lines)
}

// StripStartTLS stops announcing and taking STARTTLS: an attacker in the middle stripping it.
func (s *Server) StripStartTLS() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stripStartTLS = true
}

// DropAfterData closes the connection after a message's data, without a reply.
func (s *Server) DropAfterData() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropAfterData = true
}

// RefuseSender answers MAIL FROM for address (any case) with code from now on: a server that does
// not let the account send as it.
func (s *Server) RefuseSender(address string, code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusedSenders[strings.ToLower(address)] = code
}

// Resets is how many RSET commands the fake has taken.
func (s *Server) Resets() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resets
}

// OnMailFrom runs f as each MAIL FROM arrives, before it is answered: something happening while
// a client waits on the server.
func (s *Server) OnMailFrom(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onMailFrom = f
}

// OnAccepted runs f with each message taken, before it is answered: a server that files what it
// sends itself, as Gmail puts it in Sent Mail.
func (s *Server) OnAccepted(f func(data []byte)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onAccepted = f
}
