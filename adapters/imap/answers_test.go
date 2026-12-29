// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"
)

// Hostile server answers, read as the fuzz targets of this package read them (they fuzz from
// these): counts past any integer, literals for folder names, ranges written backwards, a UID
// past 32 bits, a body given as NIL, an encrypted structure, broken modified UTF-7.
var (
	trickyResponses = []string{
		"* 3 FETCH (UID 42 BODY[HEADER] {12}\r\nSubject: x\r\n FLAGS (\\Seen))\r\n",
		"* 1 FETCH (BODY[] {4294967295}\r\n",
		"* LIST () \"/\" {3}\r\nabc\r\n",
		"* STATUS \"Work\" (MESSAGES 3 UIDNEXT 9)\r\n",
		"* STATUS Work (MESSAGES 99999999999999999999)\r\n",
		"* 1 FETCH (UID 5 X-GM-MSGID 1278455344230334865 EMAILID (M6d99ac3275bb4e))\r\n",
	}
	trickyStructures = []string{
		`* 1 FETCH (UID 9 BODYSTRUCTURE (("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 12 1)` +
			`("APPLICATION" "PDF" ("NAME" "a.pdf") NIL NIL "BASE64" 300 NIL ("ATTACHMENT" ("FILENAME" "a.pdf")) NIL) "MIXED"))`,
		`* 1 FETCH (UID 9 BODYSTRUCTURE ((("TEXT" "PLAIN" NIL NIL NIL "7BIT" 1 1) "ENCRYPTED") "MIXED"))`,
		`* 1 FETCH (UID 9 BODYSTRUCTURE ("TEXT" "CALENDAR" ("METHOD" "REQUEST") NIL NIL "7BIT" 300 9))`,
	}
	// trickyAfterLogout is what a server sends after LOGOUT's answer, before it closes.
	trickyAfterLogout = []string{
		"",
		"* BYE again\r\n* OK still here\r\n",
		"* 1 FETCH (BODY[] {4294967295}\r\n",
		"no line end",
		strings.Repeat("* OK x\r\n", 40),
	}
	trickyBodies = []string{
		"* 1 FETCH (UID 4 BODY[] {5}\r\nhello)\r\n* 2 FETCH (UID 5 BODY[] {0}\r\n)\r\n",
		"* 1 FETCH (BODY[] NIL UID 4)\r\n* 2 FETCH (UID 99999999999 BODY[] {3}\r\nabc)\r\n",
	}
	trickyNotifications = []string{
		"* STATUS \"Work\" (MESSAGES 3 UIDNEXT 9 UIDVALIDITY 4)\r\n",
		"* STATUS Work (MESSAGES 99999999999999999999 UIDNEXT)\r\n",
		"* STATUS {4}\r\nWork (UIDNEXT 2)\r\n",
		"* STATUS \"Work\" UIDNEXT 2\r\n",
	}
	trickyESearches = [][2]string{
		{"* ESEARCH (TAG \"A0001\") UID ALL 1:3,5,9:7\r\n", "A0001"},
		{"* ESEARCH (TAG \"A0001\") UID COUNT 3 ALL 4294967295:1\r\n", "A0001"},
		{"* ESEARCH UID ALL *\r\n", "A0002"},
		{"* ESEARCH (TAG \"A0003\") UID\r\n", "A0003"},
	}
	trickyMetadataAndID = []string{
		`* METADATA "" (/private/a "1" /private/b NIL)`,
		`* METADATA "" (/private/a {3}` + "\r\nabc)",
		`* ID ("name" "Dovecot" "version" NIL)`,
		`* ID NIL`,
	}
	trickyUTF7 = []string{"Skr&AOQ-ppost", "&&--&,,-"}
	// trickySections are answers to a FETCH of parts, whole or by a range: a range's origin that is
	// not a number, one never closed, a part given as NIL, a literal8.
	trickySections = []string{
		"* 1 FETCH (UID 4 BODY[2]<0> {3}\r\nabc BINARY[1]<0> ~{2}\r\nxy)\r\n",
		"* 1 FETCH (UID 4 BODY[2]<x> {1}\r\na BODY[2]< NIL BODY[1]<0 {0}\r\n)\r\n",
		"* 1 FETCH (UID 4 BODY[2]<0> NIL BINARY[1] {99999999999}\r\n",
	}
)

func TestHostileAnswersReadWithinBounds(t *testing.T) {
	for _, s := range trickyResponses {
		checkReadResponse(t, []byte(s))
	}
	for _, s := range trickyStructures {
		checkStructure(t, []byte(s))
	}
	for _, s := range trickyBodies {
		checkFetchBodies(t, []byte(s))
	}
	for _, s := range trickyNotifications {
		checkNotifyAnswer(t, []byte(s))
	}
	for _, c := range trickyESearches {
		checkESearch(t, []byte(c[0]), c[1])
	}
	for _, s := range trickyMetadataAndID {
		checkMetadataAndID(t, []byte(s))
	}
	for _, s := range trickyUTF7 {
		checkUTF7(t, s)
	}
	for _, s := range trickySections {
		checkSections(t, []byte(s))
	}
	for _, s := range trickyAfterLogout {
		checkReadUntilClosed(t, []byte(s))
	}
}

// checkSections reads b as answers to a FETCH of parts 1 and 2, whole or by a range: no part is
// longer than the answer that held it.
func checkSections(t *testing.T, b []byte) {
	r := bytesReader{bytes.NewReader(b)}
	for range 50 {
		resp, n, err := readResponse(r, time.Second, time.Second, 1<<16)
		if err != nil {
			return
		}
		items := fetchItems(resp.values)
		for _, name := range []string{"BODY[1]", "BODY[2]", "BINARY[1]", "BINARY[2]"} {
			if data, ok := items.exactSection(name); ok && len(data) > n {
				t.Fatalf("%s is %d bytes of an answer of %d", name, len(data), n)
			}
		}
	}
}

// checkReadUntilClosed: whatever the server sends after LOGOUT's answer, the wait for its close
// ends.
func checkReadUntilClosed(_ *testing.T, after []byte) {
	readUntilClosed(bytesReader{bytes.NewReader(after)}, timing{perRead: time.Second, response: time.Second, literalBytesPerSecond: 1 << 16})
}

func checkReadResponse(t *testing.T, b []byte) {
	r := bytesReader{bytes.NewReader(b)}
	for range 50 {
		resp, _, err := readResponse(r, time.Second, time.Second, 1<<16)
		if err != nil {
			return
		}
		folderFrom(resp)
		namespaceFrom(resp)
		if n, ok := statusMessages(resp); ok && n < 0 {
			t.Fatalf("a negative count %d", n)
		}
		if resp.kind == respData {
			fetchItems(resp.values).summary()
		}
	}
}

func checkStructure(t *testing.T, b []byte) {
	if r, err := parseResponse(b); err == nil && r.kind == respData {
		if s, _ := fetchItems(r.values).summary(); len(s.Structure) > maxOutlineParts || len(s.CalendarParts) > maxCalendarParts {
			t.Fatal("too many parts")
		}
	}
}

func checkFetchBodies(t *testing.T, b []byte) {
	r := bytesReader{bytes.NewReader(b)}
	for range 50 {
		resp, _, err := readResponse(r, 0, 0, 1<<16)
		if err != nil {
			return
		}
		if uid, raw, ok := bodyOf(resp); ok && (uid == 0 || raw == nil) {
			t.Fatalf("a body handed over without a uid or bytes: %d %q", uid, raw)
		}
	}
}

func checkNotifyAnswer(t *testing.T, b []byte) {
	r := bytesReader{bytes.NewReader(b)}
	watched := map[string]bool{"Work": true, "INBOX": true}
	for range 50 {
		resp, _, err := readResponse(r, time.Second, time.Second, 1<<16)
		if err != nil {
			return
		}
		path, st, ok := notificationOf(resp, watched)
		if ok && !watched[path] {
			t.Fatalf("told of %q, not watched", path)
		}
		if !ok && (st != NotifiedStatus{}) {
			t.Fatalf("a status without a folder %+v", st)
		}
	}
}

func checkESearch(t *testing.T, b []byte, tag string) {
	r := bytesReader{bytes.NewReader(b)}
	for range 50 {
		resp, _, err := readResponse(r, time.Second, time.Second, 1<<16)
		if err != nil {
			return
		}
		uids, _, err := esearchOf(resp, tag)
		if err != nil {
			continue
		}
		if len(uids) > maxESearchUIDs {
			t.Fatalf("%d UIDs", len(uids))
		}
		for i := 1; i < len(uids); i++ {
			if uids[i] <= uids[i-1] {
				t.Fatalf("not sorted and once each: %v", uids[:i+1])
			}
		}
		if slices.Contains(uids, 0) {
			t.Fatal("UID 0")
		}
	}
}

func checkMetadataAndID(t *testing.T, b []byte) {
	r, err := parseResponse(b)
	if err != nil {
		return
	}
	entries := metadataEntries([]response{r})
	if n := len(entries); n > maxMetadataEntries {
		t.Fatalf("%d METADATA entries", n)
	}
	// What is kept under a prefix starts with it, whatever case either has.
	for name := range entries {
		if underEntry(name, "/Private/Vendor") && !strings.HasPrefix(strings.ToLower(name), "/private/vendor") {
			t.Fatalf("%q kept under /private/vendor", name)
		}
	}
	if n := len(idFields([]response{r})); n > maxIDFields {
		t.Fatalf("%d ID fields", n)
	}
}

func checkUTF7(t *testing.T, s string) {
	if name, ok := DecodeUTF7(s); ok {
		if back, ok := DecodeUTF7(EncodeUTF7(name)); !ok || back != name {
			t.Fatalf("%q round-tripped to %q", name, back)
		}
	}
}

// bytesReader reads lines and counts from a buffer, as a connection does.
type bytesReader struct{ b *bytes.Reader }

func (r bytesReader) ReadLineWithin(max int, _ time.Duration, _ time.Time) ([]byte, error) {
	var line []byte
	for {
		c, err := r.b.ReadByte()
		if err != nil {
			return nil, err
		}
		if c == '\n' {
			return bytes.TrimSuffix(line, []byte("\r")), nil
		}
		if len(line) >= max {
			return nil, ErrProtocolViolation
		}
		line = append(line, c)
	}
}

func (r bytesReader) ReadFullWithin(dst []byte, _ time.Duration, _ time.Time) error {
	if _, err := r.b.Read(dst); err != nil && len(dst) > 0 {
		return err
	}
	return nil
}
