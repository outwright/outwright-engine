// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// fetchItemsMap are the items of one FETCH response, by uppercased name.
type fetchItemsMap map[string]value

func fetchItems(values []value) fetchItemsMap {
	items := fetchItemsMap{}
	if len(values) == 0 || values[0].kind != kindList {
		return items
	}
	l := values[0].list
	for i := 0; i+1 < len(l); i += 2 {
		if l[i].kind == kindAtom {
			items[strings.ToUpper(l[i].atom)] = l[i+1]
		}
	}
	return items
}

func (f fetchItemsMap) merge(other fetchItemsMap) {
	for k, v := range other {
		f[k] = v
	}
}

func (f fetchItemsMap) uid() (uint32, bool) {
	v, ok := f["UID"]
	if !ok {
		return 0, false
	}
	return v.number()
}

func (f fetchItemsMap) flags() ([]string, bool) {
	v, ok := f["FLAGS"]
	if !ok || v.kind != kindList {
		return nil, false
	}
	var out []string
	for _, x := range v.list {
		if x.kind == kindAtom {
			out = append(out, x.atom)
		}
	}
	return out, true
}

// section is the data of the first section whose name starts with prefix, in name order so a
// response read twice answers the same.
func (f fetchItemsMap) section(prefix string) ([]byte, bool) {
	best := ""
	for k := range f {
		if strings.HasPrefix(k, prefix) && (best == "" || k < best) {
			best = k
		}
	}
	if best == "" {
		return nil, false
	}
	return f[best].data()
}

// exactSection is the data of the section named name, or of its partial answer (name<offset>).
func (f fetchItemsMap) exactSection(name string) ([]byte, bool) {
	if v, ok := f[name]; ok {
		return v.data()
	}
	for k, v := range f {
		if rest, ok := strings.CutPrefix(k, name+"<"); ok && strings.HasSuffix(rest, ">") {
			return v.data()
		}
	}
	return nil, false
}

func (f fetchItemsMap) summary() (MessageSummary, bool) {
	uid, ok := f.uid()
	if !ok {
		return MessageSummary{}, false
	}
	s := MessageSummary{UID: uid, InternalDate: time.Now()}
	s.Flags, _ = f.flags()
	if v, ok := f["INTERNALDATE"]; ok {
		if t, ok := v.text(); ok {
			if d, ok := parseInternalDate(t); ok {
				s.InternalDate = d
			}
		}
	}
	if v, ok := f["RFC822.SIZE"]; ok {
		if n, ok := v.number(); ok {
			s.Size = int(n)
		}
	}
	s.Headers, _ = f.section("BODY[HEADER]")
	s.PartialText, _ = f.section("BODY[TEXT]")
	if v, ok := f["BODYSTRUCTURE"]; ok && v.kind == kindList && len(v.list) > 0 {
		s.CalendarParts, s.HasFile, s.PreviewPart = outline(v)
		s.Structure = structureOf(v)
		s.Structured = true
	}
	s.EmailID = f.emailID()
	s.Keywords = keywordsOf(s.Flags)
	s.Whole = whole(s)
	return s, true
}

// whole is the message whole from its summary, when it came whole: its text answered shorter than
// the sample asked (so all of it), and its header and text adding up to the size the server
// gave. A server whose size is off is never taken at its sample's word: nil, and the body is
// fetched.
func whole(s MessageSummary) []byte {
	if s.Size <= 0 || len(s.Headers) == 0 || s.PartialText == nil || len(s.PartialText) >= sampleBytes ||
		len(s.Headers)+len(s.PartialText) != s.Size {
		return nil
	}
	out := make([]byte, 0, s.Size)
	return append(append(out, s.Headers...), s.PartialText...)
}

// maxObjectID is the longest object id RFC 8474 allows.
const maxObjectID = 255

// emailID is the mail's id across folders: Gmail's X-GM-MSGID (a 64-bit number), else RFC 8474's
// EMAILID (1 to 255 letters, digits, "-" and "_"); "" for neither or one not well formed.
func (f fetchItemsMap) emailID() string {
	if v, ok := f["X-GM-MSGID"]; ok && v.kind == kindAtom {
		if _, err := strconv.ParseUint(v.atom, 10, 64); err == nil {
			return "gm:" + v.atom
		}
	}
	if v, ok := f["EMAILID"]; ok && v.kind == kindList && len(v.list) == 1 && v.list[0].kind == kindAtom {
		if id := v.list[0].atom; len(id) > 0 && len(id) <= maxObjectID && objectIDChars(id) {
			return "oid:" + id
		}
	}
	return ""
}

func objectIDChars(id string) bool {
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

var internalMonths = []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}

// parseInternalDate reads IMAP's date-time, "06-Nov-2026 10:00:00 +0100".
func parseInternalDate(s string) (time.Time, bool) {
	// Fields, not Split: date-day-fixed pads a one-digit day with a space.
	parts := strings.Fields(s)
	if len(parts) != 3 {
		return time.Time{}, false
	}
	day, clock, zone := strings.Split(parts[0], "-"), strings.Split(parts[1], ":"), parts[2]
	if len(day) != 3 || len(clock) != 3 || len(zone) != 5 || (zone[0] != '+' && zone[0] != '-') {
		return time.Time{}, false
	}
	month := -1
	for i, m := range internalMonths {
		if strings.ToLower(day[1]) == m {
			month = i
		}
	}
	n := func(s string, lo, hi int) (int, bool) {
		v, err := strconv.Atoi(s)
		return v, err == nil && v >= lo && v <= hi
	}
	d, ok1 := n(day[0], 1, 31)
	y, ok2 := n(day[2], 0, 9999)
	h, ok3 := n(clock[0], 0, 23)
	mi, ok4 := n(clock[1], 0, 59)
	se, ok5 := n(clock[2], 0, 60)
	zh, ok6 := n(zone[1:3], 0, 23)
	zm, ok7 := n(zone[3:5], 0, 59)
	if month < 0 || !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6 && ok7) {
		return time.Time{}, false
	}
	offset := time.Duration(zh*60+zm) * time.Minute
	local := time.Date(y, time.Month(month+1), d, h, mi, se, 0, time.UTC)
	if zone[0] == '+' {
		return local.Add(-offset), true
	}
	return local.Add(offset), true
}

// searchDate is "d-Mon-yyyy" of t in UTC, as SEARCH SINCE takes it.
func searchDate(t time.Time) string {
	u := t.UTC()
	if u.Year() < 1 {
		return "1-Jan-0001"
	}
	m := internalMonths[u.Month()-1]
	return fmt.Sprintf("%d-%s-%04d", u.Day(), strings.ToUpper(m[:1])+m[1:], min(u.Year(), 9999))
}
