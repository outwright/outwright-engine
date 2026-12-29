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

// AnswerAuth makes every AUTH from now on answered with reply, whatever it carries (Options'
// AuthRefusal, set while the server runs): "454 4.7.0 Temporary authentication failure", say. ""
// signs in as before.
func (s *Server) AnswerAuth(reply string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.o.AuthRefusal = reply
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

// AnswerRecipientWith answers every RCPT TO for recipient with reply ("552 5.2.2 Mailbox full")
// from now on, the recipient not taken.
func (s *Server) AnswerRecipientWith(recipient, reply string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recipientAnswers == nil {
		s.recipientAnswers = map[string]string{}
	}
	s.recipientAnswers[recipient] = reply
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

// AnswerMail answers every MAIL FROM with code from now on (451, say: a server asking to come
// back later), whatever the sender; 0 takes them as before.
func (s *Server) AnswerMail(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mailAnswer = code
}

// Mails is how many MAIL FROM commands the fake has had.
func (s *Server) Mails() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.mailParameters)
}

// AnswerTooManyWith answers a recipient past MaxRecipients with code from now on: 552, as servers
// did before RFC 5321 made it 452.
func (s *Server) AnswerTooManyWith(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tooMany = code
}

// AnswerData answers the message's data with reply ("554 5.7.1 Refused as spam") from now on, the
// message not taken; "" takes it as before.
func (s *Server) AnswerData(reply string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dataAnswer = reply
}
