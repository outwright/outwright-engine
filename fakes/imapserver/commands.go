// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/mime"
)

// login signs in. With Dovecot's limits, a sign-in past the connection limit is refused with a
// BYE and the connection closed, as mail_max_userip_connections does. While STARTTLS is offered
// and not done, LOGIN is refused.
func (s *Server) login(id int, tag string, arguments []token) outcome {
	s.loginAttempts++
	if s.offersStartTLS(s.sessions[id]) {
		s.reply(id, tag+" NO [PRIVACYREQUIRED] STARTTLS first")
		return keepOpen
	}
	if len(arguments) != 2 || arguments[0].textOr() != User || arguments[1].textOr() != s.password {
		s.refusals = append(s.refusals, time.Now())
		s.reply(id, tag+" NO [AUTHENTICATIONFAILED] Invalid credentials")
		return keepOpen
	}
	if !s.signIn(id) {
		return outcome{close: true}
	}
	ok := tag + " OK [CAPABILITY " + s.capabilityList(s.sessions[id]) + "] Logged in"
	handlers := slices.Clone(s.loginHandlers)
	if len(handlers) == 0 {
		s.reply(id, ok)
		return keepOpen
	}
	return outcome{after: func() bool {
		for _, h := range handlers {
			h()
		}
		s.mu.Lock()
		s.reply(id, ok)
		s.mu.Unlock()
		return false
	}}
}

func (s *Server) list(id int, tag string, arguments []token) {
	// The pattern: "*" for all, else a prefix ending in "*" (what a client lists under a folder).
	prefix := ""
	if len(arguments) > 1 {
		if p, ok := arguments[1].text(); ok {
			prefix = strings.TrimSuffix(p, "*")
		}
	}
	for _, path := range s.folderOrder {
		if s.unlisted[path] || !strings.HasPrefix(path, prefix) {
			continue
		}
		attributes := []string{`\HasNoChildren`}
		if len(s.children(path)) > 0 {
			attributes = []string{`\HasChildren`}
		}
		if f := s.folders[path]; f != nil && f.specialUse != "" {
			attributes = append(attributes, f.specialUse)
		}
		s.reply(id, "* LIST ("+strings.Join(attributes, " ")+`) "`+s.delimiter+`" `+quoted(path))
	}
	s.reply(id, tag+" OK LIST completed")
}

// firstPath is the folder a command's first argument names; ok is false when it names none.
func firstPath(arguments []token) (string, bool) {
	if len(arguments) == 0 {
		return "", false
	}
	text, ok := arguments[0].text()
	if !ok {
		return "", false
	}
	return key(text), true
}

func (s *Server) selectFolder(id int, tag string, arguments []token, resync, withUIDNext bool) {
	sess := s.sessions[id]
	path, ok := firstPath(arguments)
	f := s.folders[path]
	if !ok || f == nil || s.hidden[path] {
		sess.selected = ""
		s.reply(id, tag+" NO [NONEXISTENT] No such mailbox")
		return
	}
	if s.refuses(id, tag, "SELECT", path) {
		sess.selected = ""
		return
	}
	sess.selected, sess.told = path, f.uidNext
	s.reply(id, "* "+strconv.Itoa(len(f.messages))+" EXISTS")
	if withUIDNext {
		s.reply(id, "* 0 RECENT")
		s.reply(id, `* FLAGS (\Answered \Flagged \Deleted \Seen \Draft)`)
	}
	s.reply(id, "* OK [UIDVALIDITY "+u32(f.uidValidity)+"] UIDs valid")
	if flags, ok := s.permanentFlagsIn[path]; ok {
		s.reply(id, "* OK [PERMANENTFLAGS ("+flags+")] Limited")
	} else if s.permanentFlags != nil {
		s.reply(id, "* OK [PERMANENTFLAGS ("+*s.permanentFlags+")] Limited")
	}
	if withUIDNext {
		s.reply(id, "* OK [UIDNEXT "+u32(f.uidNext)+"] Predicted next UID")
	}
	s.selectModSeq(id, path, f, arguments, resync)
	s.reply(id, tag+" OK [READ-WRITE] SELECT completed")
}

func (s *Server) create(id int, tag string, arguments []token) {
	path, ok := firstPath(arguments)
	if !ok || path == "" {
		s.reply(id, tag+" BAD Missing mailbox")
		return
	}
	if s.refuses(id, tag, "CREATE", path) {
		return
	}
	if s.folders[path] != nil {
		s.reply(id, tag+" NO [ALREADYEXISTS] Mailbox exists")
		return
	}
	if s.underInbox && !strings.HasPrefix(strings.ToUpper(path), "INBOX.") {
		s.reply(id, tag+" NO Mailboxes live under INBOX")
		return
	}
	s.addFolder(path, "")
	s.reply(id, tag+" OK CREATE completed")
}

// messageDate is a message's Date header, else now.
func messageDate(data []byte) time.Time {
	if m, err := mime.ParseHeaders(data, mime.DefaultLimits()); err == nil && !m.Date.IsZero() {
		return m.Date
	}
	return time.Now()
}

func (s *Server) append(id int, tag string, arguments []token) outcome {
	path, ok := firstPath(arguments)
	if !ok || len(arguments) == 0 || arguments[len(arguments)-1].kind != stringToken {
		s.reply(id, tag+" BAD APPEND needs a mailbox and a message")
		return keepOpen
	}
	data := arguments[len(arguments)-1].data
	if s.folders[path] == nil {
		s.reply(id, tag+" NO [TRYCREATE] No such mailbox")
		return keepOpen
	}
	flags := map[string]bool{}
	if len(arguments) > 2 && arguments[1].kind == listToken {
		for _, v := range arguments[1].list {
			if text, ok := v.text(); ok {
				flags[text] = true
			}
		}
	}
	date := messageDate(data)
	if s.appendRefusal != "" && s.appendRefusal == path {
		s.appendRefusal = ""
		s.reply(id, tag+" NO [OVERQUOTA] Mailbox is full")
		return keepOpen
	}
	if drop := s.appendDrop; drop != nil && drop.path == path {
		s.appendDrop = nil
		if drop.afterStoring {
			if _, ok := s.store(data, flags, date, path); ok {
				s.tellIdlers(path)
			}
		}
		return outcome{close: true}
	}
	uid, ok := s.store(data, flags, date, path)
	if ok {
		s.tellIdlers(path)
	}
	appendUID := ""
	if !s.opts.NoUIDPlus {
		appendUID = "[APPENDUID " + u32(s.folders[path].uidValidity) + " " + u32(uid) + "] "
	}
	handlers := slices.Clone(s.appendHandlers)
	if len(handlers) == 0 {
		s.reply(id, tag+" OK "+appendUID+"APPEND completed")
		return keepOpen
	}
	// As a server's push script does: the hooks run before the APPEND is answered.
	return outcome{after: func() bool {
		for _, h := range handlers {
			h(path, data)
		}
		s.mu.Lock()
		s.reply(id, tag+" OK "+appendUID+"APPEND completed")
		s.mu.Unlock()
		return false
	}}
}

type headerWanted struct{ name, wanted string }

// searchCriteria is what a SEARCH asks for (the keys the tests use; anything else matches
// everything).
type searchCriteria struct {
	since, before *time.Time
	texts         []string
	headers       []headerWanted
	deleted       bool
	// flags are the flags a message must have (true) or lack (false).
	flags map[string]bool
}

func (c searchCriteria) matches(m stored, head []string, content string) bool {
	if c.deleted && !m.flags[`\Deleted`] {
		return false
	}
	for flag, wanted := range c.flags {
		if m.flags[flag] != wanted {
			return false
		}
	}
	if c.since != nil && m.internalDate.Before(*c.since) {
		return false
	}
	if c.before != nil && !m.internalDate.Before(*c.before) {
		return false
	}
	for _, h := range c.headers {
		hit := false
		for _, line := range head {
			if strings.HasPrefix(line, h.name+":") && strings.Contains(line[len(h.name)+1:], h.wanted) {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	for _, text := range c.texts {
		if !strings.Contains(content, text) {
			return false
		}
	}
	return true
}

func parseSearch(arguments []token) searchCriteria {
	var c searchCriteria
	at := func(i int) (string, bool) {
		if i < len(arguments) {
			return arguments[i].text()
		}
		return "", false
	}
	for index := 0; index < len(arguments); {
		k, _ := at(index)
		k = strings.ToUpper(k)
		value, hasValue := at(index + 1)
		switch k {
		case "CHARSET":
			index += 2
		case "DELETED":
			c.deleted = true
			index++
		case "SINCE", "BEFORE", "SENTSINCE", "SENTBEFORE":
			var when *time.Time
			if hasValue {
				if d, ok := day(value); ok {
					when = &d
				}
			}
			if strings.HasSuffix(k, "SINCE") {
				c.since = when
			} else {
				c.before = when
			}
			index += 2
		case "HEADER":
			wanted, _ := at(index + 2)
			c.headers = append(c.headers, headerWanted{strings.ToLower(value), strings.ToLower(wanted)})
			index += 3
		case "KEYWORD", "UNKEYWORD":
			if c.flags == nil {
				c.flags = map[string]bool{}
			}
			c.flags[value] = k == "KEYWORD"
			index += 2
		case "SEEN", "UNSEEN", "FLAGGED", "UNFLAGGED":
			if c.flags == nil {
				c.flags = map[string]bool{}
			}
			flag := `\Seen`
			if strings.HasSuffix(k, "FLAGGED") {
				flag = `\Flagged`
			}
			c.flags[flag] = !strings.HasPrefix(k, "UN")
			index++
		case "FROM", "TO", "CC", "SUBJECT":
			c.headers = append(c.headers, headerWanted{strings.ToLower(k), strings.ToLower(value)})
			index += 2
		case "TEXT", "BODY":
			c.texts = append(c.texts, strings.ToLower(value))
			index += 2
		default:
			index++
		}
	}
	return c
}

func (s *Server) selectedFolder(id int) (string, *folder) {
	path := s.sessions[id].selected
	if path == "" {
		return "", nil
	}
	return path, s.folders[path]
}

func (s *Server) search(id int, tag string, arguments []token, byUID bool) {
	_, f := s.selectedFolder(id)
	if f == nil {
		s.reply(id, tag+" BAD No mailbox selected")
		return
	}
	arguments, extended := esearchAsked(arguments)
	if extended && !s.ext.esearch {
		s.reply(id, tag+" BAD RETURN needs ESEARCH")
		return
	}
	criteria := parseSearch(arguments)
	line := "* SEARCH"
	var found []uint32
	for position, m := range f.messages {
		content := strings.ToLower(string(m.data))
		header, _ := split(m.data)
		head := strings.Split(strings.ToLower(string(header)), "\r\n")
		if criteria.matches(m, head, content) {
			number := uint32(position + 1)
			if byUID {
				number = m.uid
			}
			found = append(found, number)
			line += " " + u32(number)
		}
	}
	if extended {
		line = esearchAnswer(tag, found, byUID)
	}
	s.reply(id, line)
	s.reply(id, tag+" OK SEARCH completed")
}

func (s *Server) fetch(id int, tag string, arguments []token, byUID bool) {
	_, f := s.selectedFolder(id)
	set, isText := "", false
	if len(arguments) >= 2 {
		set, isText = arguments[0].text()
	}
	if f == nil || !isText {
		s.reply(id, tag+" BAD FETCH needs a set and items")
		return
	}
	var items []string
	if arguments[1].kind == listToken {
		for _, v := range arguments[1].list {
			if text, ok := v.text(); ok {
				items = append(items, strings.ToUpper(text))
			}
		}
	} else {
		items = []string{strings.ToUpper(arguments[1].textOr())}
	}
	since, hasSince := changedSince(arguments)
	withModSeq := hasSince || slices.Contains(items, "MODSEQ")
	sess := s.sessions[id]
	whole := wholeBodies(items)
	if whole && s.bodyRefusal != "" {
		s.reply(id, tag+" "+s.bodyRefusal)
		return
	}
	dropAfter, holdAfter := 0, 0
	var rest chan struct{}
	if whole {
		dropAfter, s.fetchDropAfter = s.fetchDropAfter, 0
		if s.fetchRest != nil {
			holdAfter, rest = s.fetchHoldAfter, s.fetchRest
		}
		s.fetchHoldAfter = 0
	}
	matches := matching(set, f, byUID)
	if whole {
		path, _ := s.selectedFolder(id)
		for _, m := range matches {
			if answer := s.bodyRefusedOf[path][m.message.uid]; answer != "" {
				s.reply(id, tag+" "+answer)
				return
			}
		}
	}
	if s.ext.binary && unknownEncoding(items, matches) {
		s.reply(id, tag+" NO [UNKNOWN-CTE] A part's encoding is not known")
		return
	}
	sent := 0
	for _, match := range matches {
		if dropAfter > 0 && sent == dropAfter {
			sess.out.close()
			return
		}
		if holdAfter > 0 && sent == holdAfter {
			sess.out.hold(rest, s.countHeld)
		}
		m := match.message
		if hasSince && m.modSeq <= since {
			continue
		}
		var parts [][]byte
		if byUID || slices.Contains(items, "UID") {
			parts = append(parts, []byte("UID "+u32(m.uid)))
		}
		for _, item := range items {
			if part, _ := binaryItem(item, m); part != nil && s.ext.binary {
				parts = append(parts, part)
			} else if part := s.idItem(item, m); part != nil {
				parts = append(parts, part)
			} else if item == "RFC822.SIZE" && s.omitSizes {
				continue
			} else if item == "RFC822.SIZE" && s.sizeAs >= 0 {
				parts = append(parts, []byte("RFC822.SIZE "+strconv.Itoa(s.sizeAs)))
			} else if item == "BODYSTRUCTURE" && s.partSizeAs >= 0 {
				parts = append(parts, []byte("BODYSTRUCTURE "+structurePart(m.data, 0, s.partSizeAs)))
			} else if part := s.rangeAnswer(item, m); part != nil {
				parts = append(parts, part)
			} else if part := fetchItem(item, m); part != nil {
				parts = append(parts, part)
				if item == "BODY.PEEK[]" || item == "BODY[]" {
					s.countWholeFetch(sess.selected, m.uid)
				}
			}
		}
		if withModSeq {
			parts = append(parts, []byte("MODSEQ ("+u64(m.modSeq)+")"))
		}
		out := []byte("* " + strconv.Itoa(match.position) + " FETCH (")
		for i, part := range parts {
			if i > 0 {
				out = append(out, ' ')
			}
			out = append(out, part...)
		}
		out = append(out, ")\r\n"...)
		s.fetchedBytes += len(out)
		sess.out.send(out)
		sent++
	}
	s.reply(id, tag+" OK FETCH completed")
}

func (s *Server) storeFlags(id int, tag string, arguments []token, byUID bool) {
	path, f := s.selectedFolder(id)
	var set, mode string
	ok := f != nil && len(arguments) >= 3 && arguments[2].kind == listToken
	if ok {
		var setOK, modeOK bool
		set, setOK = arguments[0].text()
		mode, modeOK = arguments[1].text()
		ok = setOK && modeOK
	}
	if !ok {
		s.reply(id, tag+" BAD STORE needs a set, a mode and flags")
		return
	}
	mode = strings.ToUpper(mode)
	flags := map[string]bool{}
	for _, v := range arguments[2].list {
		if text, ok := v.text(); ok {
			flags[text] = true
		}
	}
	if s.gmail && strings.HasPrefix(mode, "+X-GM-LABELS") {
		s.addLabels(id, tag, path, matching(set, f, byUID), flags)
		return
	}
	targets := map[uint32]bool{}
	for _, match := range matching(set, f, byUID) {
		targets[match.message.uid] = true
	}
	condstore := s.sessions[id].enabled["CONDSTORE"]
	for index := range f.messages {
		m := &f.messages[index]
		if !targets[m.uid] {
			continue
		}
		current := map[string]bool{}
		switch {
		case strings.HasPrefix(mode, "+"):
			for flag := range m.flags {
				current[flag] = true
			}
			for flag := range flags {
				current[flag] = true
			}
		case strings.HasPrefix(mode, "-"):
			for flag := range m.flags {
				if !flags[flag] {
					current[flag] = true
				}
			}
		default:
			for flag := range flags {
				current[flag] = true
			}
		}
		if !sameFlags(current, m.flags) {
			m.flags = current
			m.modSeq = s.nextModSeq(path)
		}
		if !strings.HasSuffix(mode, ".SILENT") {
			modSeq := ""
			if condstore {
				modSeq = " MODSEQ (" + u64(m.modSeq) + ")"
			}
			s.reply(id, "* "+strconv.Itoa(index+1)+" FETCH (UID "+u32(m.uid)+" FLAGS ("+
				strings.Join(sortedFlags(current), " ")+")"+modSeq+")")
		}
	}
	s.reply(id, tag+" OK STORE completed")
}

func (s *Server) copy(id int, tag string, arguments []token, byUID, move bool) {
	path, f := s.selectedFolder(id)
	var set, destination string
	ok := f != nil && len(arguments) >= 2
	if ok {
		var setOK bool
		set, setOK = arguments[0].text()
		var dest string
		dest, ok = arguments[1].text()
		ok = ok && setOK
		destination = key(dest)
	}
	if !ok {
		s.reply(id, tag+" BAD needs a set and a mailbox")
		return
	}
	verb := "COPY"
	if move {
		verb = "MOVE"
	}
	if s.refuses(id, tag, verb, destination) {
		return
	}
	if s.folders[destination] == nil || s.hidden[destination] {
		s.reply(id, tag+" NO [TRYCREATE] No such mailbox")
		return
	}
	chosen := matching(set, f, byUID)
	var created, sources []string
	for _, match := range chosen {
		flags := map[string]bool{}
		for flag := range match.message.flags {
			if flag != `\Deleted` {
				flags[flag] = true
			}
		}
		uid, _ := s.storeAs(match.message.data, flags, match.message.internalDate, destination, match.message.emailID)
		created = append(created, u32(uid))
		sources = append(sources, u32(match.message.uid))
	}
	copyUID := ""
	if !s.opts.NoUIDPlus && len(chosen) > 0 {
		copyUID = "[COPYUID " + u32(s.folders[destination].uidValidity) + " " + strings.Join(sources, ",") + " " +
			strings.Join(created, ",") + "] "
	}
	if !move {
		s.reply(id, tag+" OK "+copyUID+"COPY completed")
		return
	}
	if copyUID != "" {
		s.reply(id, "* OK "+copyUID+"Moved")
	}
	moved := map[uint32]bool{}
	for _, match := range chosen {
		moved[match.message.uid] = true
	}
	s.removeMessages(id, path, func(m stored) bool { return moved[m.uid] })
	if s.gmail && gmailOutsideAllMail[destination] {
		s.dropEverywhereBut(id, destination, chosen)
	}
	s.reply(id, tag+" OK MOVE completed")
}

func (s *Server) expunge(id int, tag string, arguments []token, byUID bool) {
	if s.opts.NoUIDPlus && byUID {
		s.reply(id, tag+" BAD UID EXPUNGE needs UIDPLUS")
		return
	}
	path, f := s.selectedFolder(id)
	if f == nil {
		s.reply(id, tag+" BAD No mailbox selected")
		return
	}
	var limit map[uint32]bool
	if byUID && len(arguments) > 0 {
		if set, ok := arguments[0].text(); ok {
			limit = map[uint32]bool{}
			for _, match := range matching(set, f, true) {
				limit[match.message.uid] = true
			}
		}
	}
	s.removeMessages(id, path, func(m stored) bool {
		return m.flags[`\Deleted`] && (limit == nil || limit[m.uid])
	})
	s.reply(id, tag+" OK EXPUNGE completed")
}

func fetchItem(item string, m stored) []byte {
	switch item {
	case "FLAGS":
		return []byte(flagsItem(m))
	case "INTERNALDATE":
		return []byte(`INTERNALDATE "` + internalDate(m.internalDate) + `"`)
	case "RFC822.SIZE":
		return []byte("RFC822.SIZE " + strconv.Itoa(len(m.data)))
	case "BODYSTRUCTURE":
		return []byte("BODYSTRUCTURE " + bodyStructure(m.data))
	case "BODY.PEEK[HEADER]", "BODY[HEADER]":
		head, _ := split(m.data)
		return literalItem("BODY[HEADER]", head)
	case "BODY.PEEK[TEXT]<0.4096>", "BODY[TEXT]<0.4096>":
		_, text := split(m.data)
		return literalItem("BODY[TEXT]<0>", text[:min(len(text), 4096)])
	case "BODY.PEEK[]", "BODY[]":
		if m.bodyWithheld {
			return nil
		}
		return literalItem("BODY[]", m.data)
	default:
		if part := rangeItem(item, m); part != nil {
			return part
		}
		return partStartItem(item, m)
	}
}

// How a range of a whole message is answered (Server.ranges).
const (
	rangesKept = iota
	rangesIgnored
	rangesFromStart
)

// rangeAnswer is a range of the whole message as the server is set to answer it otherwise than
// kept; nil for a range answered as asked, and for any other item.
func (s *Server) rangeAnswer(item string, m stored) []byte {
	if rangeItem(item, m) == nil {
		return nil
	}
	s.rangeReads++
	rest, _ := strings.CutPrefix(strings.TrimPrefix(item, "BODY.PEEK"), "[]<")
	from, count, _ := strings.Cut(strings.TrimSuffix(rest, ">"), ".")
	offset, _ := strconv.Atoi(from)
	if s.nilFrom >= 0 && offset >= len(m.data)-s.nilFrom {
		return []byte("BODY[]<" + strconv.Itoa(offset) + "> NIL")
	}
	if s.changing {
		s.reads++
		made := slices.Clone(m.data)
		for i := 100; i < len(made); i++ {
			made[i] ^= byte(s.reads)
		}
		return rangeItem(item, stored{data: made})
	}
	if s.ranges == rangesKept {
		return nil
	}
	if s.ranges == rangesIgnored {
		return literalItem("BODY[]", m.data)
	}
	n, _ := strconv.Atoi(count)
	return literalItem("BODY[]<0>", m.data[:min(len(m.data), max(0, n))])
}

// rangeItem answers BODY.PEEK[]<offset.count>: count bytes of the whole message from offset
// (RFC 3501 › 6.4.5), as BODY[]<offset>; nil for any other item.
func rangeItem(item string, m stored) []byte {
	rest, ok := strings.CutPrefix(item, "BODY.PEEK[]<")
	if !ok {
		rest, ok = strings.CutPrefix(item, "BODY[]<")
	}
	rest, closed := strings.CutSuffix(rest, ">")
	from, count, dotted := strings.Cut(rest, ".")
	offset, oerr := strconv.Atoi(from)
	n, nerr := strconv.Atoi(count)
	if !ok || !closed || !dotted || oerr != nil || nerr != nil || offset < 0 || n < 0 || m.bodyWithheld {
		return nil
	}
	start := min(offset, len(m.data))
	return literalItem("BODY[]<"+strconv.Itoa(offset)+">", m.data[start:min(len(m.data), start+n)])
}

// partStartItem answers BODY.PEEK[<section>]<0.<n>>: the start of a part's body by its section
// number (RFC 3501 §6.4.5), as it is written in the message; BODY.PEEK[<section>] the whole part's
// body, and BODY.PEEK[<section>.MIME] its MIME header; nil for any other item.
func partStartItem(item string, m stored) []byte {
	rest, ok := strings.CutPrefix(item, "BODY.PEEK[")
	if !ok {
		return nil
	}
	if section, isMIME := strings.CutSuffix(rest, ".MIME]"); isMIME {
		data, ok := partAt(section, m.data)
		if !ok {
			return nil
		}
		head, _ := split(data)
		return literalItem("BODY["+section+".MIME]", head)
	}
	section, partial, ok := strings.Cut(rest, "]<0.")
	whole := false
	if !ok {
		// A whole part: BODY.PEEK[<section>].
		section, whole = strings.TrimSuffix(rest, "]"), strings.HasSuffix(rest, "]")
		if !whole {
			return nil
		}
	}
	n, err := strconv.Atoi(strings.TrimSuffix(partial, ">"))
	if whole {
		n, err = len(m.data), nil
	} else if !ok || err != nil || n < 0 || !strings.HasSuffix(partial, ">") {
		return nil
	}
	data, found := partAt(section, m.data)
	if !found {
		return nil
	}
	_, body := split(data)
	if whole {
		return literalItem("BODY["+section+"]", body)
	}
	return literalItem("BODY["+section+"]<0>", body[:min(len(body), n)])
}

// partAt is the part of the message data at section (numbers joined by dots), its header and body;
// false for a section the message has not.
func partAt(section string, data []byte) ([]byte, bool) {
	for i, number := range strings.Split(section, ".") {
		index, err := strconv.Atoi(number)
		if err != nil || index < 1 {
			return nil, false
		}
		head, body := split(data)
		kind, _, parameters := contentType(headerFields(head)["content-type"])
		if kind != "multipart" {
			if i == 0 && index == 1 && !strings.Contains(section, ".") {
				break // a single part that is the whole message is part 1
			}
			return nil, false
		}
		boundary := ""
		for _, p := range parameters {
			if p.name == "boundary" {
				boundary = p.value
			}
		}
		parts := multipartParts(body, boundary)
		if index > len(parts) {
			return nil, false
		}
		data = parts[index-1]
	}
	return data, true
}

// store appends a message to the folder and returns its UID; ok is false when there is no such
// folder.
func (s *Server) store(data []byte, flags map[string]bool, date time.Time, path string) (uint32, bool) {
	return s.storeAs(data, flags, date, path, 0)
}

// storeAs is store keeping the message's id across folders (0: a new message, given a new id).
// On Gmail, a message in any label is in All Mail too, once.
func (s *Server) storeAs(data []byte, flags map[string]bool, date time.Time, path string, emailID uint64) (uint32, bool) {
	f := s.folders[path]
	if f == nil {
		return 0, false
	}
	if emailID == 0 {
		s.nextEmailID++
		emailID = 1_000_000 + s.nextEmailID
	}
	if s.gmail {
		if uid, ok := s.findEmail(path, emailID); ok {
			return uid, true
		}
		if all := s.folders[key(gmailAllMail)]; all != nil && path != key(gmailAllMail) && !gmailOutsideAllMail[path] {
			if _, ok := s.findEmail(key(gmailAllMail), emailID); !ok {
				s.appendStored(all, data, flags, date, emailID)
			}
		}
	}
	return s.appendStored(f, data, flags, date, emailID), true
}

func (s *Server) appendStored(f *folder, data []byte, flags map[string]bool, date time.Time, emailID uint64) uint32 {
	uid := f.uidNext
	f.uidNext++
	f.highestModSeq++
	own := make(map[string]bool, len(flags))
	for flag := range flags {
		own[flag] = true
	}
	f.messages = append(f.messages, stored{uid: uid, flags: own, data: data, internalDate: date, modSeq: f.highestModSeq,
		emailID: emailID})
	return uid
}

func (s *Server) removeMessages(id int, path string, shouldRemove func(stored) bool) {
	f := s.folders[path]
	if f == nil {
		return
	}
	for index := len(f.messages) - 1; index >= 0; index-- {
		if !shouldRemove(f.messages[index]) {
			continue
		}
		uid := f.messages[index].uid
		f.messages = slices.Delete(f.messages, index, index+1)
		modSeq := s.nextModSeq(path)
		f.expunged = append(f.expunged, expunged{uid: uid, modSeq: modSeq})
		if n := len(f.expunged); n > expungedKept {
			f.expunged = slices.Delete(f.expunged, 0, n-expungedKept)
		}
		if sess := s.sessions[id]; sess != nil {
			s.reply(id, expungeNotice(sess, uid, index+1))
		}
		for other, sess := range s.sessions {
			if other != id && sess.idleTag != "" && sess.selected == path {
				sess.out.send(wireLine(expungeNotice(sess, uid, index+1)))
			}
		}
	}
}

func sortedFlags(flags map[string]bool) []string {
	out := make([]string, 0, len(flags))
	for flag := range flags {
		out = append(out, flag)
	}
	slices.Sort(out)
	return out
}

func sameFlags(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for flag := range a {
		if !b[flag] {
			return false
		}
	}
	return true
}

func u32(n uint32) string { return strconv.FormatUint(uint64(n), 10) }

func u64(n uint64) string { return strconv.FormatUint(n, 10) }
