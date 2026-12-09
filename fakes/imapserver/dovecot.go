// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"strconv"
	"strings"
)

// dovecotLimits are Dovecot's limits on a client, as Debian's Dovecot 2.3 keeps them by default.
type dovecotLimits struct {
	// connections is mail_max_userip_connections: the connections one user may have signed in
	// from one address.
	connections int
	// lineBytes is imap_max_line_length: the longest command line, literals not counted.
	lineBytes int
}

// Dovecot's defaults, which KeepDovecotLimits takes for a zero.
const (
	DovecotConnections = 10
	DovecotLineBytes   = 65_536
)

// KeepDovecotLimits makes the fake keep Dovecot's limits from now on: a sign-in past connections
// at once is refused with a BYE, a command line past lineBytes is answered BAD, and before
// signing in only what Dovecot offers then is said (no QRESYNC, MOVE, UIDPLUS or SPECIAL-USE):
// the rest comes with the sign-in. A zero takes Dovecot's default (DovecotConnections,
// DovecotLineBytes).
func (s *Server) KeepDovecotLimits(connections, lineBytes int) {
	if connections <= 0 {
		connections = DovecotConnections
	}
	if lineBytes <= 0 {
		lineBytes = DovecotLineBytes
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dovecot = &dovecotLimits{connections: connections, lineBytes: lineBytes}
}

// PeakSignedIn is the most connections signed in at once since the start.
func (s *Server) PeakSignedIn() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peakSignedIn
}

// LimitRefusals is how many sign-ins Dovecot's connection limit refused.
func (s *Server) LimitRefusals() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.limitRefusals
}

// greetingCapabilities is what the greeting and CAPABILITY before signing in say.
func (s *Server) greetingCapabilities(sess *session) string {
	if s.dovecot == nil {
		return s.capabilityList(sess)
	}
	list := []string{"IMAP4rev1", "SASL-IR", "LOGIN-REFERRALS", "ID", "ENABLE", "IDLE", "LITERAL+", "AUTH=PLAIN"}
	if s.offersStartTLS(sess) {
		list = append(list, "STARTTLS", "LOGINDISABLED")
	}
	return strings.Join(list, " ")
}

// signIn signs the session in, unless Dovecot's connection limit refuses it: then a BYE, counted
// in LimitRefusals, and false (the caller closes the connection).
func (s *Server) signIn(id int) bool {
	signedIn := 0
	for _, sess := range s.sessions {
		if sess.authenticated {
			signedIn++
		}
	}
	if s.dovecot != nil && signedIn >= s.dovecot.connections {
		s.limitRefusals++
		s.reply(id, "* BYE Maximum number of connections from user+IP exceeded "+
			"(mail_max_userip_connections="+strconv.Itoa(s.dovecot.connections)+")")
		return false
	}
	s.sessions[id].authenticated = true
	s.peakSignedIn = max(s.peakSignedIn, signedIn+1)
	return true
}
