// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"strings"
	"time"

	"github.com/outwright/outwright-engine/fakes"
)

// Answers a real server may give that RFC 3501 allows but the usual fake does not.

// OpenSessions is how many connections are open now.
func (s *Server) OpenSessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// SessionStarts is when each connection served since the start came in, in order.
func (s *Server) SessionStarts() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.startTimes...)
}

// LoginRefusals is when each LOGIN with the wrong password was refused, in order.
func (s *Server) LoginRefusals() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.refusals...)
}

// RefuseStores makes every later STORE be answered NO (a server that will not change flags).
func (s *Server) RefuseStores() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusesStores = true
}

// SayPermanentFlags makes every later SELECT answer PERMANENTFLAGS with flags, such as
// `\Seen \Flagged` (a server that keeps no keywords) or `\Seen \*`.
func (s *Server) SayPermanentFlags(flags string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.permanentFlags = &flags
}

// SayPermanentFlagsIn makes every later SELECT of path answer PERMANENTFLAGS with flags.
func (s *Server) SayPermanentFlagsIn(path, flags string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.permanentFlagsIn == nil {
		s.permanentFlagsIn = map[string]string{}
	}
	s.permanentFlagsIn[key(path)] = flags
}

// WithholdBody makes the message uid in path never be sent whole (its header and summary still
// are).
func (s *Server) WithholdBody(path string, uid uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.folders[key(path)]
	if f == nil {
		return
	}
	for i := range f.messages {
		if f.messages[i].uid == uid {
			f.messages[i].bodyWithheld = true
			return
		}
	}
}

// AcceptPassword makes password the account's from now on, in place of Password.
func (s *Server) AcceptPassword(password string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.password = password
}

// OmitUIDNext makes every later SELECT leave out `OK [UIDNEXT n]`.
func (s *Server) OmitUIDNext() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.omitsUIDNext = true
}

// StripStartTLS makes the server stop announcing STARTTLS and refuse it (a man in the middle
// stripping it), while LOGIN works without it: a client must refuse to sign in.
func (s *Server) StripStartTLS() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stripsStartTLS = true
}

// SendAfterStartTLS makes the server write line right after its STARTTLS answer, in the same
// write and before the handshake: someone in the middle injecting an answer.
func (s *Server) SendAfterStartTLS(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterStartTLS = line
}

// HoldSearches makes every SEARCH, in any folder, go unanswered until ReleaseSearches or a Stop
// (searches as slow as a test likes, however far apart they reach the server).
func (s *Server) HoldSearches() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holdsSearches = true
}

// ReleaseSearches answers the held SEARCHes, in every folder, and later ones at once.
func (s *Server) ReleaseSearches() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holdsSearches = false
	s.searchesHeldIn = map[string]bool{}
	s.nextSearchHeld, s.searchOnceHeld = false, false
}

// HoldFetches keeps every FETCH unanswered until ReleaseFetches or a Stop (a slow server, or a
// large folder, for as long as a test likes).
func (s *Server) HoldFetches() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetchesHeld = true
}

// ReleaseFetches answers the held FETCHes, and later ones at once.
func (s *Server) ReleaseFetches() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetchesHeld = false
}

// HoldLogouts keeps every LOGOUT unanswered, the session still signed in, until ReleaseLogouts or
// a Stop (a server slow to let a connection go).
func (s *Server) HoldLogouts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logoutsHeld = true
}

// ReleaseLogouts answers the held LOGOUTs, and later ones at once.
func (s *Server) ReleaseLogouts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logoutsHeld = false
}

// HoldLogoutEnds keeps every session that answered LOGOUT signed in, its connection open, until
// ReleaseLogoutEnds or a Stop (a server that lets the session go only after its answer, as
// Dovecot does): Held counts each one kept.
func (s *Server) HoldLogoutEnds() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logoutEndsHeld = true
}

// ReleaseLogoutEnds lets the kept sessions go, and later ones at once.
func (s *Server) ReleaseLogoutEnds() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logoutEndsHeld = false
}

// holdLogoutEnd keeps the session that answered command signed in while HoldLogoutEnds holds it,
// when command is a LOGOUT.
func (s *Server) holdLogoutEnd(command []byte) {
	if !strings.HasSuffix(strings.ToUpper(strings.TrimSpace(string(command))), " LOGOUT") {
		return
	}
	counted := false
	for {
		s.mu.Lock()
		held := !s.stopped && s.logoutEndsHeld
		switch {
		case held && !counted:
			s.heldNow++
			counted = true
		case !held && counted:
			s.heldNow--
		}
		s.mu.Unlock()
		if !held {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// HoldSearchesIn keeps every SEARCH in the folder at path unanswered until ReleaseSearches or a
// Stop (a server whose search of a large folder is slow, as Gmail's of All Mail); a SEARCH in
// another folder is answered.
func (s *Server) HoldSearchesIn(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.searchesHeldIn[key(path)] = true
}

// HoldNextSearch keeps the next SEARCH, in whatever folder, unanswered until ReleaseSearches or a
// Stop; the SEARCHes after it are answered.
func (s *Server) HoldNextSearch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextSearchHeld, s.searchOnceHeld = true, true
}

// Held is how many commands are being held unanswered now, by any of the holds (HoldAppends,
// HoldBodies, HoldFetches, HoldLogouts, HoldLogoutEnds, HoldNextSearch, HoldSearches, HoldSearchesIn,
// HoldSelects): a test waits for it to know a command it holds has reached the server.
func (s *Server) Held() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.heldNow
}

// slowAnswer is the wait a slow server makes before it answers command in the session with
// selected selected, while one of the holds keeps it and the client has not let the connection go.
func (s *Server) slowAnswer(c *fakes.Conn, command []byte, selected string) {
	text := strings.ToUpper(string(command))
	s.mu.Lock()
	// The SEARCH HoldNextSearch waits for is this one: it alone is held.
	once := s.nextSearchHeld && strings.Contains(text, " SEARCH ")
	if once {
		s.nextSearchHeld = false
	}
	s.mu.Unlock()
	counted := false
	for {
		s.mu.Lock()
		held := !s.stopped && (s.isHeld(text, selected) || once && s.searchOnceHeld)
		s.mu.Unlock()
		if held && c.Gone() {
			held = false
		}
		s.mu.Lock()
		switch {
		case held && !counted:
			s.heldNow++
			counted = true
		case !held && counted:
			s.heldNow--
		}
		s.mu.Unlock()
		if !held {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// isHeld is whether text, a command in capitals in the session with selected selected, is kept
// unanswered by a hold now. s.mu is held.
func (s *Server) isHeld(text, selected string) bool {
	search := strings.Contains(text, " SEARCH ")
	fetch := strings.Contains(text, " FETCH ")
	switch {
	case s.selectIsHeld(text):
		return true
	case search && (s.holdsSearches || s.searchesHeldIn[selected]):
		return true
	case fetch && s.fetchesHeld:
		return true
	case fetch && s.bodiesHeld && (strings.Contains(text, "BODY.PEEK[]") || strings.Contains(text, "BODY[]")):
		return true
	case s.appendsHeld && strings.Contains(text, " APPEND "):
		return true
	case s.logoutsHeld && strings.HasSuffix(strings.TrimSpace(text), " LOGOUT"):
		return true
	}
	return false
}

// HoldSelects makes a later SELECT or EXAMINE of path go unanswered until ReleaseSelects (a
// folder so large its sync takes as long as a test likes).
func (s *Server) HoldSelects(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heldSelects[strings.ToUpper(path)] = true
}

// ReleaseSelects answers the held SELECTs, and later ones at once.
func (s *Server) ReleaseSelects() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heldSelects = map[string]bool{}
}

// selectIsHeld is whether text, a command in capitals, selects a folder held by HoldSelects: its
// path as given, quoted (which may hold spaces, as Gmail's do) or not.
func (s *Server) selectIsHeld(text string) bool {
	fields := strings.Fields(text)
	if len(fields) < 3 || (fields[1] != "SELECT" && fields[1] != "EXAMINE") {
		return false
	}
	_, rest, _ := strings.Cut(strings.TrimSpace(text), fields[1])
	rest = strings.TrimSpace(rest)
	path := strings.Fields(rest)[0]
	if quoted, ok := strings.CutPrefix(rest, `"`); ok {
		path, _, _ = strings.Cut(quoted, `"`)
	}
	return s.heldSelects[path]
}

// answerSelect serves SELECT and EXAMINE, with or without UIDNEXT.
func (s *Server) answerSelect(id int, tag string, arguments []token) {
	if s.refusesQResync && asksQResync(arguments) {
		s.refusesQResync = false
		s.reply(id, tag+" BAD That point is not taken")
		return
	}
	resync := true
	sess := s.sessions[id]
	// RFC 7162 §3.2.11: under QRESYNC, what was said of the folder left ends with [CLOSED].
	if sess.selected != "" && sess.enabled["QRESYNC"] {
		if s.resyncBeforeClosed {
			if path, ok := firstPath(arguments); ok {
				if f := s.folders[path]; f != nil {
					for _, line := range s.resyncAnswer(id, path, f, arguments) {
						s.reply(id, line)
					}
					resync = false
				}
			}
		}
		s.reply(id, "* OK [CLOSED] Previous mailbox closed")
	}
	s.selectFolder(id, tag, arguments, resync, !s.omitsUIDNext)
}

// AnswerResyncBeforeClosed makes a later QRESYNC SELECT made while another folder is selected
// say what changed in the folder it selects before `[CLOSED]`, not after it (as Stalwart v0.16
// does).
func (s *Server) AnswerResyncBeforeClosed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resyncBeforeClosed = true
}

// WithholdUnselect makes UNSELECT neither offered nor understood from now on.
func (s *Server) WithholdUnselect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offersUnselect = false
}

// unselect serves UNSELECT (RFC 3691): the folder is left without expunging anything.
func (s *Server) unselect(id int, tag string) {
	if !s.offersUnselect {
		s.reply(id, tag+" BAD Unknown command")
		return
	}
	sess := s.sessions[id]
	if sess.selected == "" {
		s.reply(id, tag+" BAD No mailbox selected")
		return
	}
	sess.selected = ""
	s.reply(id, tag+" OK UNSELECT completed")
}

// countWholeFetch counts a FETCH of the whole body of the message uid in the folder of key path.
func (s *Server) countWholeFetch(path string, uid uint32) {
	if s.wholeFetches == nil {
		s.wholeFetches = map[string]map[uint32]int{}
	}
	if s.wholeFetches[path] == nil {
		s.wholeFetches[path] = map[uint32]int{}
	}
	s.wholeFetches[path][uid]++
}

// WholeFetches is how many times the message uid in path was fetched whole (BODY.PEEK[] or
// BODY[]).
func (s *Server) WholeFetches(path string, uid uint32) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wholeFetches[key(path)][uid]
}
