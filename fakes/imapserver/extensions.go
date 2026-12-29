// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime/quotedprintable"
	"strconv"
	"strings"
	"sync/atomic"
)

// NOTIFY (RFC 5465), COMPRESS=DEFLATE (RFC 4978), ESEARCH (RFC 4731) and BINARY (RFC 3516), each
// offered only once a test asks for it.

// extensions is which of them the server offers, and the compressed bytes counted.
type extensions struct {
	notify, compress, esearch, binary bool
	compressedIn, compressedOut       atomic.Int64
}

// OfferNotify makes the server offer NOTIFY (RFC 5465): a session that sets it is told of new mail
// in the mailboxes it names (a STATUS with MESSAGES and UIDNEXT) as it comes, and, with the STATUS
// indicator, of each one's status at once.
func (s *Server) OfferNotify() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ext.notify = true
}

// OfferCompress makes the server offer COMPRESS=DEFLATE (RFC 4978); CompressedBytes counts what
// went compressed.
func (s *Server) OfferCompress() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ext.compress = true
}

// OfferESearch makes the server offer ESEARCH (RFC 4731): a SEARCH with RETURN (ALL) is answered
// by an ESEARCH response, its UIDs as ranges.
func (s *Server) OfferESearch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ext.esearch = true
}

// OfferBinary makes the server offer BINARY (RFC 3516): BINARY.PEEK[<section>] answers the part's
// body with its transfer encoding undone (base64, quoted-printable), as a literal8; a part in any
// other encoding is NO [UNKNOWN-CTE].
func (s *Server) OfferBinary() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ext.binary = true
}

// NotifyingSessions is how many sessions have a NOTIFY set naming mailboxes.
func (s *Server) NotifyingSessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, sess := range s.sessions {
		if len(sess.notify) > 0 {
			n++
		}
	}
	return n
}

// CompressedBytes is the compressed bytes read from clients (in) and written to them (out), on
// every session that negotiated COMPRESS=DEFLATE.
func (s *Server) CompressedBytes() (in, out int) {
	return int(s.ext.compressedIn.Load()), int(s.ext.compressedOut.Load())
}

// extensionCapabilities is what the extensions add to the capability list.
func (s *Server) extensionCapabilities() []string {
	var out []string
	if s.ext.notify {
		out = append(out, "NOTIFY")
	}
	if s.ext.compress {
		out = append(out, "COMPRESS=DEFLATE")
	}
	if s.ext.esearch {
		out = append(out, "ESEARCH")
	}
	if s.ext.binary {
		out = append(out, "BINARY")
	}
	return out
}

// notifySet answers NOTIFY SET [STATUS] (filter events)... and NOTIFY NONE: the mailboxes a
// `mailboxes` filter names are those the session is told of; the selected filter is the IDLE's own
// telling, as before.
func (s *Server) notifySet(id int, tag string, arguments []token) {
	sess := s.sessions[id]
	if s.refuses(id, tag, "NOTIFY", "") {
		return
	}
	if len(arguments) == 1 && strings.EqualFold(arguments[0].textOr(), "NONE") {
		sess.notify = nil
		s.reply(id, tag+" OK NOTIFY completed")
		return
	}
	if len(arguments) < 2 || !strings.EqualFold(arguments[0].textOr(), "SET") {
		s.reply(id, tag+" BAD NOTIFY needs SET or NONE")
		return
	}
	rest := arguments[1:]
	status := false
	if strings.EqualFold(rest[0].textOr(), "STATUS") {
		status, rest = true, rest[1:]
	}
	watched := map[string]bool{}
	for _, group := range rest {
		if group.kind != listToken || len(group.list) < 2 {
			s.reply(id, tag+" BAD An event group is a list")
			return
		}
		switch strings.ToLower(group.list[0].textOr()) {
		case "selected", "selected-delayed":
			continue
		case "mailboxes":
		default:
			s.reply(id, tag+" BAD [BADEVENT] Only selected and mailboxes are served")
			return
		}
		if len(group.list) != 3 {
			s.reply(id, tag+" BAD mailboxes needs its mailboxes and events")
			return
		}
		names := []token{group.list[1]}
		if group.list[1].kind == listToken {
			names = group.list[1].list
		}
		for _, n := range names {
			if text, ok := n.text(); ok {
				watched[key(text)] = true
			}
		}
	}
	sess.notify = watched
	if status {
		for _, path := range s.folderOrder {
			if f := s.folders[path]; watched[path] && f != nil {
				s.reply(id, "* STATUS "+quoted(path)+" (MESSAGES "+itoa(len(f.messages))+" UIDNEXT "+u32(f.uidNext)+
					" UIDVALIDITY "+u32(f.uidValidity)+")")
			}
		}
	}
	s.reply(id, tag+" OK NOTIFY completed")
}

// tellNotified tells the sessions whose NOTIFY names the folder, and which have not it selected,
// its new status at once (RFC 5465 §5.2). s.mu is held.
func (s *Server) tellNotified(path string) {
	f := s.folders[path]
	if f == nil {
		return
	}
	for _, sess := range s.sessions {
		if sess.notify[path] && sess.selected != path {
			sess.out.send(wireLine("* STATUS " + quoted(path) + " (MESSAGES " + itoa(len(f.messages)) + " UIDNEXT " +
				u32(f.uidNext) + ")"))
		}
	}
}

// compressStart answers COMPRESS DEFLATE, and compresses the session once the answer is out.
func (s *Server) compressStart(id int, tag string, arguments []token) outcome {
	sess := s.sessions[id]
	switch {
	case len(arguments) != 1 || !strings.EqualFold(arguments[0].textOr(), "DEFLATE"):
		s.reply(id, tag+" BAD Only DEFLATE")
		return keepOpen
	case sess.compressed:
		s.reply(id, tag+" NO [COMPRESSIONACTIVE] Already compressed")
		return keepOpen
	}
	sess.compressed = true
	s.reply(id, tag+" OK DEFLATE active")
	return outcome{after: func() bool {
		sess.out.flush()
		return sess.conn.Compress(&s.ext.compressedIn, &s.ext.compressedOut) != nil
	}}
}

// esearchAsked is whether a SEARCH's arguments start with RETURN (...), and the arguments after it.
func esearchAsked(arguments []token) ([]token, bool) {
	if len(arguments) >= 2 && strings.EqualFold(arguments[0].textOr(), "RETURN") && arguments[1].kind == listToken {
		return arguments[2:], true
	}
	return arguments, false
}

// esearchAnswer is the ESEARCH response for the command tagged tag finding found (ascending): them
// as ranges after ALL, nothing after UID when none was found.
func esearchAnswer(tag string, found []uint32, byUID bool) string {
	line := "* ESEARCH (TAG " + quoted(tag) + ")"
	if byUID {
		line += " UID"
	}
	if len(found) == 0 {
		return line
	}
	var b strings.Builder
	for i := 0; i < len(found); i++ {
		first, last := found[i], found[i]
		for i+1 < len(found) && found[i+1] == last+1 {
			i++
			last = found[i]
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(u32(first))
		if last != first {
			b.WriteString(":" + u32(last))
		}
	}
	return line + " ALL " + b.String()
}

// binarySection is the section a BINARY.PEEK[<section>] (or BINARY[<section>]) item asks for.
func binarySection(item string) (string, bool) {
	section, _, ok := binaryRange(item)
	return section, ok
}

// binaryRange is the section a BINARY.PEEK[<section>] item asks for, and the count of its range
// (BINARY.PEEK[<section>]<0.<count>>), -1 for none.
func binaryRange(item string) (string, int, bool) {
	rest, ok := strings.CutPrefix(item, "BINARY.PEEK[")
	if !ok {
		rest, ok = strings.CutPrefix(item, "BINARY[")
	}
	if !ok {
		return "", -1, false
	}
	section, partial, ranged := strings.Cut(rest, "]<0.")
	if !ranged {
		section, ok = strings.CutSuffix(rest, "]")
		return section, -1, ok
	}
	count, closed := strings.CutSuffix(partial, ">")
	n, err := strconv.Atoi(count)
	if !closed || err != nil || n < 0 {
		return "", -1, false
	}
	return section, n, true
}

// binaryItem answers BINARY.PEEK[<section>]: the part's body decoded, as a literal8; nil when the
// item is not one or the message has no such part, and known false when the part's encoding is
// not one the server can undo.
func binaryItem(item string, m stored) (answer []byte, known bool) {
	section, count, ok := binaryRange(item)
	if !ok {
		return nil, true
	}
	data, found := partAt(section, m.data)
	if !found {
		return nil, true
	}
	head, body := split(data)
	plain, known := decoded(headerFields(head)["content-transfer-encoding"], body)
	if !known {
		return nil, false
	}
	name := "BINARY[" + section + "]"
	if count >= 0 {
		name, plain = name+"<0>", plain[:min(len(plain), count)]
	}
	out := []byte(name + " ~{" + strconv.Itoa(len(plain)) + "}\r\n")
	return append(out, plain...), true
}

// decoded is body with its transfer encoding undone; false for an encoding not known.
func decoded(encoding string, body []byte) ([]byte, bool) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "7bit", "8bit", "binary":
		return body, true
	case "base64":
		clean := bytes.Map(func(r rune) rune {
			if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
				return -1
			}
			return r
		}, body)
		out, err := base64.StdEncoding.DecodeString(string(clean))
		return out, err == nil
	case "quoted-printable":
		out, err := io.ReadAll(quotedprintable.NewReader(bytes.NewReader(body)))
		return out, err == nil
	}
	return nil, false
}

// unknownEncoding is whether a FETCH of items asks BINARY for a part of a matched message in an
// encoding the server cannot undo.
func unknownEncoding(items []string, matches []matched) bool {
	for _, item := range items {
		if _, ok := binarySection(item); !ok {
			continue
		}
		for _, m := range matches {
			if _, known := binaryItem(item, m.message); !known {
				return true
			}
		}
	}
	return false
}
