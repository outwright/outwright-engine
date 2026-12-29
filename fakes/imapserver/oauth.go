// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"strings"

	"github.com/outwright/outwright-engine/fakes"
)

// `AUTHENTICATE XOAUTH2`, with or without SASL-IR, as Microsoft's servers answer it, and
// `AUTHENTICATE OAUTHBEARER` (RFC 7628).

// AcceptToken accepts this access token for the address (User when "") over XOAUTH2, and over
// OAUTHBEARER once offered, replacing any earlier one, and offers AUTH=XOAUTH2 from now on.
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

// OfferOAuthBearer offers AUTH=OAUTHBEARER from now on; a refused token's error challenge names
// openIDConfiguration (none when "").
func (s *Server) OfferOAuthBearer(openIDConfiguration string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offersBearer = true
	s.bearerOpenID = openIDConfiguration
}

// AuthenticateAttempts is how many AUTHENTICATE commands came, whatever their mechanism.
func (s *Server) AuthenticateAttempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authenticates
}

func (s *Server) authenticate(id int, tag string, arguments []token) outcome {
	sess := s.sessions[id]
	if s.offersStartTLS(sess) {
		s.reply(id, tag+" NO [PRIVACYREQUIRED] STARTTLS first")
		return keepOpen
	}
	s.authenticates++
	mechanism := ""
	if len(arguments) > 0 && arguments[0].kind != listToken {
		mechanism = strings.ToUpper(arguments[0].textOr())
	}
	xoauth2 := mechanism == "XOAUTH2" && len(s.oauthTokens) > 0
	bearer := mechanism == "OAUTHBEARER" && s.offersBearer
	if !xoauth2 && !bearer {
		s.reply(id, tag+" NO [CANNOT] Unsupported mechanism")
		return keepOpen
	}
	sess.saslTag = tag
	sess.saslBearer = bearer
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
	attempt := fakes.TokenAttempt{InitialResponse: initialResponse}
	var tok string
	ok := false
	challenge := fakes.XOAuth2ErrorChallenge
	if sess.saslBearer {
		attempt.User, attempt.Host, attempt.Port, tok, ok = fakes.DecodeOAuthBearer(response)
		challenge = fakes.OAuthBearerChallenge(s.bearerOpenID)
	} else {
		attempt.User, tok, ok = fakes.DecodeXOAuth2(response)
	}
	if ok {
		want, known := s.oauthTokens[attempt.User]
		attempt.Accepted = known && want == tok
	}
	s.tokenAttempts = append(s.tokenAttempts, attempt)
	if !attempt.Accepted {
		sess.saslAwaitingAck = true
		s.reply(id, "+ "+challenge)
		return keepOpen
	}
	sess.saslTag = ""
	if !s.signIn(id) {
		return outcome{close: true}
	}
	s.reply(id, tag+" OK [CAPABILITY "+s.capabilityList(sess)+"] AUTHENTICATE completed")
	return keepOpen
}
