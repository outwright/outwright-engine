// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"maps"
	"slices"
	"strconv"
	"strings"
)

// The pieces commands are built from, and what their answers are read with.

// failure is the error of a command that ended NO or BAD.
func failure(done *completion) error {
	if done.status == statusBad {
		return &Error{Kind: KindBad, Text: done.text}
	}
	code := responseCode(done.code, done.hasCode)
	if code == "UNAVAILABLE" || code == "SERVERBUG" {
		return &Error{Kind: KindUnavailable, Text: done.text, Code: code}
	}
	return &Error{Kind: KindNo, Text: done.text, Code: code}
}

// responseCode is a response code's name, upper case; empty for none or one past maxCode.
func responseCode(code string, hasCode bool) string {
	if ws := words(code); hasCode && len(ws) > 0 && len(ws[0]) <= maxCode {
		return upper(ws[0])
	}
	return ""
}

// maxCode is the longest response code a NO keeps.
const maxCode = 64

// check fails for NO and BAD; a NO that says the folder is missing is KindFolderMissing.
func check(done *completion, folder string) error {
	if done.status == statusOK {
		return nil
	}
	if done.status == statusNo && done.hasCode {
		if ws := words(done.code); len(ws) > 0 && (upper(ws[0]) == "TRYCREATE" || upper(ws[0]) == "NONEXISTENT") {
			return &Error{Kind: KindFolderMissing, Text: folder}
		}
	}
	return failure(done)
}

// fetched is the FETCH responses by message, the parts of one message merged, in order.
func fetched(responses []response) []fetchItemsMap {
	bySequence := map[uint32]fetchItemsMap{}
	var order []uint32
	for _, r := range responses {
		if r.kind != respData || !r.hasNumber || r.keyword != "FETCH" {
			continue
		}
		items := fetchItems(r.values)
		if existing, ok := bySequence[r.number]; ok {
			existing.merge(items)
			continue
		}
		bySequence[r.number] = items
		order = append(order, r.number)
	}
	out := make([]fetchItemsMap, 0, len(order))
	for _, n := range order {
		out = append(out, bySequence[n])
	}
	return out
}

// isChange is a response that says the selected folder changed; VANISHED is QRESYNC's EXPUNGE.
func isChange(r response) bool {
	if r.kind != respData {
		return false
	}
	if r.hasNumber {
		switch r.keyword {
		case "EXISTS", "EXPUNGE", "FETCH", "RECENT":
			return true
		}
		return false
	}
	return r.keyword == "VANISHED"
}

// isFlag is a flag: `\` and an atom, or a keyword atom.
func isFlag(flag string) bool {
	body := strings.TrimPrefix(flag, `\`)
	if body == "" || len(body) > 100 {
		return false
	}
	for i := 0; i < len(body); i++ {
		b := body[i]
		if b <= 0x20 || b >= 0x7f || strings.IndexByte(`(){ %*"\]`, b) >= 0 {
			return false
		}
	}
	return true
}

// validFlags are the flags given that are flags, sorted, each once.
func validFlags(flags []string) []string {
	var out []string
	for _, f := range flags {
		if isFlag(f) && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	slices.Sort(out)
	return out
}

func quoted(text string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(text, `\`, `\\`), `"`, `\"`) + `"`
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// chunks are the UIDs, each once and sorted, in runs of at most size.
func chunks(uids []uint32, size int) [][]uint32 {
	unique := slices.Compact(slices.Sorted(slices.Values(uids)))
	var out [][]uint32
	for start := 0; start < len(unique); start += size {
		out = append(out, unique[start:min(start+size, len(unique))])
	}
	return out
}

// uidSetText is `1:3,7` for 1, 2, 3 and 7; uids sorted.
func uidSetText(uids []uint32) string {
	var b strings.Builder
	for i := 0; i < len(uids); i++ {
		first, last := uids[i], uids[i]
		for i+1 < len(uids) && last != ^uint32(0) && uids[i+1] == last+1 {
			i++
			last = uids[i]
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(uint64(first), 10))
		if last != first {
			b.WriteByte(':')
			b.WriteString(strconv.FormatUint(uint64(last), 10))
		}
	}
	return b.String()
}

func sortedUIDs(set map[uint32]bool) []uint32 {
	return slices.Sorted(maps.Keys(set))
}

// words are the parts of s between spaces, empty ones left out.
func words(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ' ' })
}

func upper(s string) string { return strings.ToUpper(s) }

// decimal is a number of at most digits decimal digits; false for anything else.
func decimal(s string, digits int) (uint64, bool) {
	if s == "" || len(s) > digits {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}
