// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"strings"

	"github.com/outwright/outwright-engine/fakes"
)

// `AUTHENTICATE XOAUTH2`, with or without SASL-IR, as Microsoft's servers answer it.

// AcceptToken accepts this access token for the address (User when "") over XOAUTH2, replacing
// any earlier one, and offers AUTH=XOAUTH2 from now on.
func (s *Server) AcceptToken(token, user string) {
	if user == "" {
		user = User
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.oauthTokens[user] = token
}

// OfferSASLIR says whether SASL-IR is offered beside AUTH=XOAUTH2 (it is unless told otherwise).
func (s *Server) OfferSASLIR(offered bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offersSASLIR = offered
}

func (s *Server) authenticate(id int, tag string, arguments []token) outcome {
	sess := s.sessions[id]
	if s.offersStartTLS(sess) {
		s.reply(id, tag+" NO [PRIVACYREQUIRED] STARTTLS first")
		return keepOpen
	}
	if len(arguments) == 0 || !strings.EqualFold(arguments[0].textOr(), "XOAUTH2") || arguments[0].kind == listToken ||
		len(s.oauthTokens) == 0 {
		s.reply(id, tag+" NO [CANNOT] Unsupported mechanism")
		return keepOpen
	}
	sess.saslTag = tag
	sess.saslAwaitingAck = false
	if len(arguments) > 1 {
		if initial, ok := arguments[1].text(); ok {
			if !s.offersSASLIR {
				sess.saslTag = ""
				s.reply(id, tag+" BAD SASL-IR not offered")
				return keepOpen
			}
			return s.check(id, initial, true)
		}
	}
	s.reply(id, "+ ")
	return keepOpen
}

// continueAuthentication serves a line sent while an AUTHENTICATE is under way.
func (s *Server) continueAuthentication(id int, text string) outcome {
	sess := s.sessions[id]
	tag := sess.saslTag
	if sess.saslAwaitingAck || text == "*" {
		sess.saslTag = ""
		s.reply(id, tag+" NO [AUTHENTICATIONFAILED] AUTHENTICATE failed")
		return keepOpen
	}
	return s.check(id, text, false)
}

func (s *Server) check(id int, response string, initialResponse bool) outcome {
	sess := s.sessions[id]
	tag := sess.saslTag
	user, tok, ok := fakes.DecodeXOAuth2(response)
	accepted := false
	if ok {
		want, known := s.oauthTokens[user]
		accepted = known && want == tok
	}
	s.tokenAttempts = append(s.tokenAttempts, fakes.TokenAttempt{User: user, Accepted: accepted, InitialResponse: initialResponse})
	if !accepted {
		sess.saslAwaitingAck = true
		s.reply(id, "+ "+fakes.XOAuth2ErrorChallenge)
		return keepOpen
	}
	sess.saslTag = ""
	if !s.signIn(id) {
		return outcome{close: true}
	}
	s.reply(id, tag+" OK [CAPABILITY "+s.capabilityList(sess)+"] AUTHENTICATE completed")
	return keepOpen
}
