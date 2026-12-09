// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"slices"
	"strconv"
	"strings"
)

// CONDSTORE and QRESYNC (RFC 7162): mod-sequences, ENABLE, the QRESYNC SELECT, CHANGEDSINCE and
// VANISHED.

// resyncOffer is what the fake offers of RFC 7162.
type resyncOffer int

const (
	offersQResync resyncOffer = iota
	offersCondstoreOnly
	offersNoCondstore
)

// expunged is an expunged message as QRESYNC reports it.
type expunged struct {
	uid    uint32
	modSeq uint64
}

// resyncPoint is a QRESYNC SELECT's parameter: where the client last saw the folder.
type resyncPoint struct {
	validity uint32
	modSeq   uint64
	known    string
	hasKnown bool
}

// expungedKept is how many expunged uids a folder keeps for VANISHED (EARLIER); the oldest go
// first.
const expungedKept = 10_000

// OfferCondstoreOnly makes the capabilities name CONDSTORE but not QRESYNC from now on.
func (s *Server) OfferCondstoreOnly() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resyncOffer = offersCondstoreOnly
}

// OfferNoCondstore offers neither CONDSTORE nor QRESYNC from now on, and ENABLE enables nothing.
func (s *Server) OfferNoCondstore() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resyncOffer = offersNoCondstore
}

// WithholdModSeq makes SELECT of the folder answer `[NOMODSEQ]` (a folder that keeps no
// mod-sequences).
func (s *Server) WithholdModSeq(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modSeqWithheld[key(path)] = true
}

// RewindModSeq starts the folder's mod-sequences over at 1, its UIDVALIDITY kept (a server
// restored from a backup).
func (s *Server) RewindModSeq(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.folders[key(path)]
	if f == nil {
		return
	}
	f.highestModSeq = 1
	for i := range f.messages {
		f.messages[i].modSeq = 1
	}
	f.expunged = nil
}

// RefuseNextQResyncSelect makes the next SELECT carrying a QRESYNC parameter be answered BAD (a
// server that will not take the point it was given).
func (s *Server) RefuseNextQResyncSelect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusesQResync = true
}

// HighestModSeq is the folder's HIGHESTMODSEQ now (0 for no such folder).
func (s *Server) HighestModSeq(path string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.folders[key(path)]; f != nil {
		return f.highestModSeq
	}
	return 0
}

// ServedCommands is every command line served since the start (or the last
// ForgetServedCommands), upper-cased, a LOGIN's arguments left out.
func (s *Server) ServedCommands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.served)
}

// ForgetServedCommands empties ServedCommands.
func (s *Server) ForgetServedCommands() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.served = nil
}

func (s *Server) resyncCapabilities() []string {
	switch s.resyncOffer {
	case offersCondstoreOnly:
		return []string{"ENABLE", "CONDSTORE"}
	case offersNoCondstore:
		return []string{"ENABLE"}
	default:
		return []string{"ENABLE", "CONDSTORE", "QRESYNC"}
	}
}

func (s *Server) record(command []byte) {
	text := strings.ToUpper(string(command))
	var words []string
	for _, w := range strings.SplitN(text, " ", 3) {
		if w != "" {
			words = append(words, w)
		}
	}
	if len(words) > 1 && words[1] == "LOGIN" {
		s.served = append(s.served, words[0]+" LOGIN ***")
	} else {
		s.served = append(s.served, text)
	}
}

func (s *Server) enable(id int, tag string, arguments []token) {
	asked := map[string]bool{}
	for _, a := range arguments {
		if text, ok := a.text(); ok {
			asked[strings.ToUpper(text)] = true
		}
	}
	var granted []string
	if s.resyncOffer != offersNoCondstore && asked["CONDSTORE"] {
		granted = append(granted, "CONDSTORE")
	}
	if s.resyncOffer == offersQResync && asked["QRESYNC"] {
		granted = append(granted, "QRESYNC")
	}
	sess := s.sessions[id]
	for _, g := range granted {
		sess.enabled[g] = true
	}
	if slices.Contains(granted, "QRESYNC") {
		sess.enabled["CONDSTORE"] = true
	}
	s.reply(id, strings.Join(append([]string{"* ENABLED"}, granted...), " "))
	s.reply(id, tag+" OK ENABLE completed")
}

// selectModSeq is the mod-sequence part of a SELECT: `(CONDSTORE)` enables CONDSTORE, the
// HIGHESTMODSEQ code once it is on, and for `(QRESYNC (uidvalidity modseq [known]))` with a
// matching UIDVALIDITY the expunges and changes since, unless resync is false (said already).
func (s *Server) selectModSeq(id int, path string, f *folder, arguments []token, resync bool) {
	sess := s.sessions[id]
	if len(arguments) > 1 && arguments[1].kind == listToken && s.resyncOffer != offersNoCondstore {
		for _, p := range arguments[1].list {
			if text, ok := p.text(); ok && strings.EqualFold(text, "CONDSTORE") {
				sess.enabled["CONDSTORE"] = true
			}
		}
	}
	if !sess.enabled["CONDSTORE"] {
		return
	}
	if s.modSeqWithheld[path] {
		s.reply(id, "* OK [NOMODSEQ] No mod-sequences here")
		return
	}
	s.reply(id, "* OK [HIGHESTMODSEQ "+u64(f.highestModSeq)+"] Highest")
	if resync {
		for _, line := range s.resyncAnswer(id, path, f, arguments) {
			s.reply(id, line)
		}
	}
}

// resyncAnswer is what a QRESYNC SELECT says changed since its point: VANISHED (EARLIER) and the
// FETCHes of the messages changed, within the known uids. Nothing without QRESYNC on or a
// matching UIDVALIDITY.
func (s *Server) resyncAnswer(id int, path string, f *folder, arguments []token) []string {
	point, ok := parseResyncPoint(arguments)
	if !ok || !s.sessions[id].enabled["QRESYNC"] || point.validity != f.uidValidity || s.modSeqWithheld[path] {
		return nil
	}
	var known map[uint32]bool
	if point.hasKnown {
		known = uidsIn(point.known)
	}
	var lines []string
	var vanished []uint32
	for _, e := range f.expunged {
		if e.modSeq > point.modSeq && (known == nil || known[e.uid]) {
			vanished = append(vanished, e.uid)
		}
	}
	if len(vanished) > 0 {
		lines = append(lines, "* VANISHED (EARLIER) "+setText(vanished))
	}
	for position, m := range f.messages {
		if m.modSeq > point.modSeq && (known == nil || known[m.uid]) {
			items := "UID " + u32(m.uid) + " " + flagsItem(m) + " MODSEQ (" + u64(m.modSeq) + ")"
			lines = append(lines, "* "+strconv.Itoa(position+1)+" FETCH ("+items+")")
		}
	}
	return lines
}

// parseResyncPoint reads the `(QRESYNC (uidvalidity modseq [known]))` of a SELECT.
func parseResyncPoint(arguments []token) (resyncPoint, bool) {
	if len(arguments) < 2 || arguments[1].kind != listToken {
		return resyncPoint{}, false
	}
	parameters := arguments[1].list
	for index, p := range parameters {
		if text, ok := p.text(); !ok || !strings.EqualFold(text, "QRESYNC") {
			continue
		}
		if index+1 >= len(parameters) || parameters[index+1].kind != listToken || len(parameters[index+1].list) < 2 {
			return resyncPoint{}, false
		}
		values := parameters[index+1].list
		validityText, ok1 := values[0].text()
		modSeqText, ok2 := values[1].text()
		validity, err1 := strconv.ParseUint(validityText, 10, 32)
		modSeq, err2 := strconv.ParseUint(modSeqText, 10, 64)
		if !ok1 || !ok2 || err1 != nil || err2 != nil {
			return resyncPoint{}, false
		}
		point := resyncPoint{validity: uint32(validity), modSeq: modSeq}
		if len(values) > 2 {
			point.known, point.hasKnown = values[2].text()
		}
		return point, true
	}
	return resyncPoint{}, false
}

// asksQResync is whether a SELECT carries a `(QRESYNC (…))` parameter.
func asksQResync(arguments []token) bool {
	if len(arguments) < 2 || arguments[1].kind != listToken {
		return false
	}
	for _, p := range arguments[1].list {
		if text, ok := p.text(); ok && strings.EqualFold(text, "QRESYNC") {
			return true
		}
	}
	return false
}

// changedSince reads a `(CHANGEDSINCE n)` after the items of a FETCH.
func changedSince(arguments []token) (uint64, bool) {
	if len(arguments) < 3 || arguments[2].kind != listToken || len(arguments[2].list) < 2 {
		return 0, false
	}
	values := arguments[2].list
	if name, ok := values[0].text(); !ok || !strings.EqualFold(name, "CHANGEDSINCE") {
		return 0, false
	}
	text, ok := values[1].text()
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(text, 10, 64)
	return n, err == nil
}

// nextModSeq raises the folder's HIGHESTMODSEQ and returns the new value.
func (s *Server) nextModSeq(path string) uint64 {
	f := s.folders[path]
	if f == nil {
		return 1
	}
	f.highestModSeq++
	return f.highestModSeq
}

// expungeNotice is an expunge as sess hears it: VANISHED once it enabled QRESYNC, else EXPUNGE.
func expungeNotice(sess *session, uid uint32, position int) string {
	if sess.enabled["QRESYNC"] {
		return "* VANISHED " + u32(uid)
	}
	return "* " + strconv.Itoa(position) + " EXPUNGE"
}

func flagsItem(m stored) string {
	return "FLAGS (" + strings.Join(sortedFlags(m.flags), " ") + ")"
}

// uidsIn is a uid set (`1:3,7`) as the uids in it; ranges past 100 000 uids are cut there.
func uidsIn(set string) map[uint32]bool {
	found := map[uint32]bool{}
	for _, part := range strings.FieldsFunc(set, func(r rune) bool { return r == ',' }) {
		var ends []uint32
		for _, end := range strings.FieldsFunc(part, func(r rune) bool { return r == ':' }) {
			if n, err := strconv.ParseUint(end, 10, 32); err == nil {
				ends = append(ends, uint32(n))
			}
		}
		if len(ends) == 0 {
			continue
		}
		first, last := ends[0], ends[len(ends)-1]
		low := min(first, last)
		ceiling := uint64(low) + 100_000
		high := uint64(max(first, last))
		if high > ceiling {
			high = ceiling
		}
		for uid := uint64(low); uid <= high; uid++ {
			found[uint32(uid)] = true
		}
	}
	return found
}

// setText writes uids as a set with ranges (`1:3,7`).
func setText(uids []uint32) string {
	sorted := slices.Clone(uids)
	slices.Sort(sorted)
	var parts []string
	var start, last uint32
	started := false
	flush := func() {
		if start == last {
			parts = append(parts, u32(start))
		} else {
			parts = append(parts, u32(start)+":"+u32(last))
		}
	}
	for _, uid := range sorted {
		if started && uid == last+1 {
			last = uid
			continue
		}
		if started {
			flush()
		}
		start, last, started = uid, uid, true
	}
	if started {
		flush()
	}
	return strings.Join(parts, ",")
}
