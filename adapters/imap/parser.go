// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"bytes"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// maxLiteral is the largest literal read: the message limit.
	maxLiteral = 64 << 20
	// maxDepth is the deepest list kept; deeper ones are read past and kept empty.
	maxDepth = 32
	// maxResponse is the largest response, literals included.
	maxResponse = 72 << 20
	// maxLiterals is the most literals in one response.
	maxLiterals = 1024
	// maxLine is the longest response line.
	maxLine = 1 << 20
)

type valueKind byte

const (
	kindAtom valueKind = iota
	kindString
	kindList
)

// value is one value of a server response: an atom (numbers, flags, NIL and section names such
// as BODY[TEXT]<0> included), a string (quoted or literal) or a parenthesised list.
type value struct {
	kind valueKind
	atom string
	str  []byte
	list []value
}

func atomValue(s string) value   { return value{kind: kindAtom, atom: s} }
func stringValue(b []byte) value { return value{kind: kindString, str: b} }
func listValue(l []value) value  { return value{kind: kindList, list: l} }

// text is an atom or string as text; false for NIL and lists.
func (v value) text() (string, bool) {
	switch v.kind {
	case kindAtom:
		if strings.ToUpper(v.atom) == "NIL" {
			return "", false
		}
		return v.atom, true
	case kindString:
		return lossyText(v.str), true
	}
	return "", false
}

// data is an atom or string as bytes; false for NIL and lists.
func (v value) data() ([]byte, bool) {
	switch v.kind {
	case kindAtom:
		if strings.ToUpper(v.atom) == "NIL" {
			return nil, false
		}
		return []byte(v.atom), true
	case kindString:
		return v.str, true
	}
	return nil, false
}

// number is an atom as a 32-bit number.
func (v value) number() (uint32, bool) {
	if v.kind != kindAtom || len(v.atom) > 10 {
		return 0, false
	}
	n, err := strconv.ParseUint(v.atom, 10, 32)
	return uint32(n), err == nil
}

type statusKind byte

const (
	statusOK statusKind = iota + 1
	statusNo
	statusBad
	statusBye
	statusPreauth
)

type respKind byte

const (
	respContinuation respKind = iota + 1
	respStatus
	respData
)

// response is one server response, literals included. A status has a tag ("" for untagged), a
// kind, the code between brackets and its text; data has an optional number, a keyword and values.
type response struct {
	kind      respKind
	tag       string
	status    statusKind
	code      string
	hasCode   bool
	text      string
	number    uint32
	hasNumber bool
	keyword   string
	values    []value
}

// lossyText is bytes from a server as text, invalid UTF-8 replaced: a hostile answer never fails here.
func lossyText(b []byte) string { return strings.ToValidUTF8(string(b), string(utf8.RuneError)) }

// literalLength is the length of the literal a line ends with ({12} or {12+}); false when it
// ends with none. A literal over maxLiteral is a protocol violation.
func literalLength(line []byte) (int, bool, error) { return literalLengthWithin(line, maxLiteral) }

// literalLengthWithin is literalLength with literals over limit refused.
func literalLengthWithin(line []byte, limit int) (int, bool, error) {
	if len(line) == 0 || line[len(line)-1] != '}' {
		return 0, false, nil
	}
	open := bytes.LastIndexByte(line, '{')
	if open < 0 {
		return 0, false, nil
	}
	digits := bytes.TrimSuffix(line[open+1:len(line)-1], []byte("+"))
	if len(digits) == 0 {
		return 0, false, nil
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false, nil
		}
	}
	if len(digits) > 10 {
		return 0, false, ErrProtocolViolation
	}
	n, err := strconv.Atoi(string(digits))
	if err != nil || n > limit {
		return 0, false, ErrProtocolViolation
	}
	return n, true, nil
}

// allowsLiterals is whether a response starting with line may carry literals: data responses
// may; a status or a continuation may not, whatever its text ends with.
func allowsLiterals(line []byte) bool {
	words := bytes.SplitN(line, []byte(" "), 3)
	if string(words[0]) == "+" {
		return false
	}
	if len(words) < 2 {
		return true
	}
	_, isStatus := statusOf(lossyText(words[1]))
	return !isStatus
}

func statusOf(word string) (statusKind, bool) {
	switch strings.ToUpper(word) {
	case "OK":
		return statusOK, true
	case "NO":
		return statusNo, true
	case "BAD":
		return statusBad, true
	case "BYE":
		return statusBye, true
	case "PREAUTH":
		return statusPreauth, true
	}
	return 0, false
}

// lineReader reads a connection by lines and counts, each read waiting at most perRead and the
// whole response at most until deadline.
type lineReader interface {
	ReadLineWithin(maxBytes int, perRead time.Duration, deadline time.Time) ([]byte, error)
	ReadFullWithin(dst []byte, perRead time.Duration, deadline time.Time) error
}

// readResponse reads one response with its literals, every size bounded, within budget plus time
// for its literals (bytesPerSecond each), and answers its size on the wire too.
func readResponse(r lineReader, perRead, budget time.Duration, bytesPerSecond int) (response, int, error) {
	return readResponseWith(r, perRead, budget, bytesPerSecond, readLimits{})
}

// readLimits are the sizes a response is held to; a zero field is the constant (maxLiteral, maxResponse,
// maxLiterals).
type readLimits struct {
	literal, response, literals int
}

func (l readLimits) literalLimit() int {
	if l.literal > 0 {
		return l.literal
	}
	return maxLiteral
}

func (l readLimits) responseLimit() int {
	if l.response > 0 {
		return l.response
	}
	return maxResponse
}

func (l readLimits) literalsLimit() int {
	if l.literals > 0 {
		return l.literals
	}
	return maxLiterals
}

// readResponseWith is readResponse within limits.
func readResponseWith(r lineReader, perRead, budget time.Duration, bytesPerSecond int, limits readLimits) (response, int, error) {
	deadline := time.Now().Add(budget)
	var raw []byte
	literals := 0
	first, mayHaveLiterals := true, true
	for {
		line, err := r.ReadLineWithin(maxLine, perRead, deadline)
		if err != nil {
			return response{}, 0, netError(err)
		}
		raw = append(raw, line...)
		if first {
			mayHaveLiterals, first = allowsLiterals(line), false
		}
		if !mayHaveLiterals {
			break
		}
		n, ok, err := literalLengthWithin(line, limits.literalLimit())
		if err != nil {
			return response{}, 0, err
		}
		if !ok {
			break
		}
		literals++
		if literals > limits.literalsLimit() || len(raw)+n > limits.responseLimit() {
			return response{}, 0, ErrProtocolViolation
		}
		deadline = deadline.Add(time.Duration(n/max(1, bytesPerSecond)+1) * time.Second)
		// The literal read straight into the response, its room made once (n is bounded above).
		raw = slices.Grow(raw, 2+n)
		raw = append(raw, '\r', '\n')
		start := len(raw)
		raw = raw[:start+n]
		if err := r.ReadFullWithin(raw[start:], perRead, deadline); err != nil {
			return response{}, 0, netError(err)
		}
	}
	resp, err := parseResponse(raw)
	return resp, len(raw) + 2, err
}

// parseResponse reads one response (RFC 3501 sections 7 and 9) from its bytes, literals inline.
func parseResponse(b []byte) (response, error) {
	c := &cursor{b: b}
	tag := c.word()
	if tag == "" {
		return response{}, ErrProtocolViolation
	}
	if tag == "+" {
		c.skipSpace()
		return response{kind: respContinuation, text: c.rest()}, nil
	}
	if !c.skipSpace() {
		return response{}, ErrProtocolViolation
	}
	word := c.word()
	if kind, ok := statusOf(word); ok {
		r := response{kind: respStatus, status: kind}
		if tag != "*" {
			r.tag = tag
		}
		c.skipSpace()
		r.code, r.hasCode = c.bracketed()
		c.skipSpace()
		r.text = c.rest()
		return r, nil
	}
	if tag != "*" || word == "" {
		return response{}, ErrProtocolViolation
	}
	if len(word) <= 10 {
		if n, err := strconv.ParseUint(word, 10, 32); err == nil {
			if !c.skipSpace() {
				return response{}, ErrProtocolViolation
			}
			keyword := strings.ToUpper(c.word())
			if keyword == "" {
				return response{}, ErrProtocolViolation
			}
			values, err := c.values(0)
			if err != nil {
				return response{}, err
			}
			return response{kind: respData, number: uint32(n), hasNumber: true, keyword: keyword, values: values}, nil
		}
	}
	values, err := c.values(0)
	if err != nil {
		return response{}, err
	}
	return response{kind: respData, keyword: strings.ToUpper(word), values: values}, nil
}

// folderFrom is a folder from a LIST response; false for anything else.
func folderFrom(r response) (Folder, bool) {
	if r.kind != respData || r.hasNumber || r.keyword != "LIST" || len(r.values) != 3 || r.values[0].kind != kindList {
		return Folder{}, false
	}
	path, ok := r.values[2].text()
	if !ok || path == "" {
		return Folder{}, false
	}
	attributes := map[string]bool{}
	for _, a := range r.values[0].list {
		if t, ok := a.text(); ok {
			attributes[strings.ToUpper(t)] = true
		}
	}
	delimiter, _ := r.values[1].text()
	parts := []string{path}
	if delimiter != "" {
		parts = strings.Split(path, delimiter)
	}
	last := parts[len(parts)-1]
	name, ok := DecodeUTF7(last)
	if !ok {
		name = last
	}
	// A name tells the role only at the top or right under the Inbox, never deeper in a tree.
	nameCounts := len(parts) == 1 || (len(parts) == 2 && strings.ToUpper(parts[0]) == "INBOX")
	roleName := ""
	if nameCounts {
		roleName = name
	}
	role := roleFor(path, roleName, attributes)
	return Folder{Path: path, Name: name, Role: role, RoleByName: role != RoleOther && role != RoleInbox &&
		roleFor(path, "", attributes) == RoleOther,
		Selectable: !attributes["\\NOSELECT"] && !attributes["\\NONEXISTENT"], Delimiter: delimiter}, true
}

var namedRoles = map[string]FolderRole{
	"sent": RoleSent, "sent items": RoleSent, "sent messages": RoleSent, "skickat": RoleSent, "skickade": RoleSent,
	"drafts": RoleDrafts, "utkast": RoleDrafts,
	"trash": RoleTrash, "deleted items": RoleTrash, "deleted messages": RoleTrash, "borttaget": RoleTrash,
	"junk": RoleJunk, "spam": RoleJunk, "skräppost": RoleJunk, "junk e-mail": RoleJunk,
	"archive": RoleArchive, "arkiv": RoleArchive,
}

func roleFor(path, name string, attributes map[string]bool) FolderRole {
	if strings.ToUpper(path) == "INBOX" {
		return RoleInbox
	}
	for _, s := range []struct {
		attr string
		role FolderRole
	}{{"\\SENT", RoleSent}, {"\\DRAFTS", RoleDrafts}, {"\\TRASH", RoleTrash}, {"\\JUNK", RoleJunk}, {"\\ARCHIVE", RoleArchive},
		{"\\ALL", RoleAll}, {"\\FLAGGED", RoleFlagged}, {"\\IMPORTANT", RoleImportant}} {
		if attributes[s.attr] {
			return s.role
		}
	}
	if r, ok := namedRoles[strings.ToLower(name)]; ok && name != "" {
		return r
	}
	return RoleOther
}

// maxNamespacePrefix is the longest namespace prefix taken.
const maxNamespacePrefix = 255

// namespaceFrom is the personal namespace of a NAMESPACE response (RFC 2342); false for anything
// else. A prefix is taken only when a folder can be made under it: short, printable ASCII, no
// wildcards, with a one-character delimiter, and ended by it.
func namespaceFrom(r response) (Namespace, bool) {
	if r.kind != respData || r.keyword != "NAMESPACE" || len(r.values) == 0 || r.values[0].kind != kindList {
		return Namespace{}, false
	}
	personal := r.values[0].list
	if len(personal) == 0 || personal[0].kind != kindList || len(personal[0].list) < 2 {
		return Namespace{}, false
	}
	first := personal[0].list
	prefix, ok := first[0].text()
	if !ok {
		return Namespace{}, false
	}
	plain := func(s string) bool {
		for _, r := range s {
			if r < 0x20 || r > 0x7e || r == '*' || r == '%' {
				return false
			}
		}
		return true
	}
	if len(prefix) > maxNamespacePrefix || !plain(prefix) {
		return Namespace{}, false
	}
	delimiter, has := first[1].text()
	if has {
		if utf8.RuneCountInString(delimiter) != 1 || !plain(delimiter) {
			return Namespace{}, false
		}
		if prefix != "" && !strings.HasSuffix(prefix, delimiter) {
			prefix += delimiter
		}
	}
	return Namespace{Prefix: prefix, Delimiter: delimiter}, true
}
