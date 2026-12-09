// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// The tests of Tests/OutwrightIMAPTests/ParserTests.swift.

func mustParse(t *testing.T, s string) response {
	t.Helper()
	r, err := parseResponse([]byte(s))
	if err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	return r
}

func TestParsesLiteralsAndQuotedStrings(t *testing.T) {
	r := mustParse(t, "* 3 FETCH (UID 42 FLAGS (\\Seen $Label1) INTERNALDATE \"06-Nov-2026 10:00:00 +0100\" "+
		"RFC822.SIZE 12 BODY[HEADER] {12}\r\nSubject: x\r\n BODY[TEXT]<0> \"a \\\"q\\\" b\")")
	if r.kind != respData || !r.hasNumber || r.number != 3 || r.keyword != "FETCH" {
		t.Fatalf("got %+v", r)
	}
	s, ok := fetchItems(r.values).summary()
	if !ok || s.UID != 42 || !slices.Equal(sorted(s.Flags), []string{"$Label1", "\\Seen"}) || s.Size != 12 ||
		string(s.Headers) != "Subject: x\r\n" || string(s.PartialText) != `a "q" b` || s.InternalDate.Unix() != 1_793_955_600 {
		t.Fatalf("summary %+v", s)
	}
}

func sorted(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}

func TestRejectsOversizedLiteral(t *testing.T) {
	if _, _, err := literalLength([]byte("* 1 FETCH (BODY[] {70000000}")); !errors.Is(err, ErrProtocolViolation) {
		t.Errorf("length: %v", err)
	}
	for _, s := range []string{"* 1 FETCH (BODY[] {70000000}\r\nshort)", "* 1 FETCH (BODY[] {20}\r\nshort)"} {
		if _, err := parseResponse([]byte(s)); !errors.Is(err, ErrProtocolViolation) {
			t.Errorf("%q: %v", s, err)
		}
	}
	if n, ok, err := literalLength([]byte("* 1 FETCH (BODY[] {5}")); err != nil || !ok || n != 5 {
		t.Errorf("{5}: %d %v %v", n, ok, err)
	}
	if _, ok, err := literalLength([]byte("* OK done")); err != nil || ok {
		t.Errorf("none: %v %v", ok, err)
	}
}

func TestAbsurdLiteralIsRefusedUnread(t *testing.T) {
	for _, s := range []string{"* 1 FETCH (BODY[] {4294967295}", "* 1 FETCH (BODY[] {67108865}", "* 1 FETCH (BODY[] {99999999999999999999}"} {
		if _, _, err := literalLength([]byte(s)); !errors.Is(err, ErrProtocolViolation) {
			t.Errorf("%q: %v", s, err)
		}
	}
}

func TestDeepListIsBounded(t *testing.T) {
	deep := "* 1 FETCH (BODYSTRUCTURE " + strings.Repeat("(", 1000) + strings.Repeat(")", 1000) + " UID 5)"
	r, err := parseResponse([]byte(deep))
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := fetchItems(r.values).summary(); !ok || s.UID != 5 {
		t.Fatalf("the rest of the response was lost: %+v", s)
	}
	if _, err := parseResponse([]byte("* 1 FETCH " + strings.Repeat("(", 1000))); !errors.Is(err, ErrProtocolViolation) {
		t.Fatalf("unclosed: %v", err)
	}
}

func TestParsesListWithSpecialUse(t *testing.T) {
	f, ok := folderFrom(mustParse(t, `* LIST (\HasNoChildren \Sent) "/" "Sent"`))
	if !ok || f.Role != RoleSent || f.Path != "Sent" || f.Name != "Sent" || !f.Selectable {
		t.Errorf("sent %+v", f)
	}
	f, ok = folderFrom(mustParse(t, `* LIST () "." INBOX.Skr&AOQ-ppost`))
	if !ok || f.Role != RoleJunk || f.Name != "Skräppost" || f.Path != "INBOX.Skr&AOQ-ppost" {
		t.Errorf("junk %+v", f)
	}
	f, ok = folderFrom(mustParse(t, `* LIST (\Noselect) NIL inbox`))
	if !ok || f.Role != RoleInbox || f.Selectable {
		t.Errorf("inbox %+v", f)
	}
	f, ok = folderFrom(mustParse(t, "* LIST () \"/\" {11}\r\nDeleted Ite"))
	if !ok || f.Name != "Deleted Ite" || f.Role != RoleOther {
		t.Errorf("literal %+v", f)
	}
}

func TestNamesGiveARoleOnlyAtTheTopOrUnderInbox(t *testing.T) {
	for line, want := range map[string]FolderRole{
		`* LIST () "/" Trash`: RoleTrash, `* LIST () "/" INBOX/Trash`: RoleTrash, `* LIST () "/" Projects/Trash`: RoleOther,
		`* LIST () "/" INBOX/Old/Sent`: RoleOther, `* LIST (\Sent) "/" Projects/Outbox`: RoleSent,
	} {
		if f, _ := folderFrom(mustParse(t, line)); f.Role != want {
			t.Errorf("%s: %s", line, f.Role)
		}
	}
}

func TestParsesTaggedStatusWithCode(t *testing.T) {
	r := mustParse(t, "A0001 NO [TRYCREATE] No such mailbox (really")
	if r.kind != respStatus || r.tag != "A0001" || r.status != statusNo || r.code != "TRYCREATE" || r.text != "No such mailbox (really" {
		t.Fatalf("got %+v", r)
	}
}

func TestReadsThePersonalNamespace(t *testing.T) {
	for _, c := range []struct{ line, prefix, delim string }{
		{`* NAMESPACE (("INBOX." ".")) NIL NIL`, "INBOX.", "."}, {`* NAMESPACE (("" "/")) NIL NIL`, "", "/"},
		{`* NAMESPACE (("INBOX" ".")) NIL NIL`, "INBOX.", "."}, {`* NAMESPACE (("" NIL)) NIL NIL`, "", ""},
	} {
		if ns, ok := namespaceFrom(mustParse(t, c.line)); !ok || ns.Prefix != c.prefix || ns.Delimiter != c.delim {
			t.Errorf("%s: %+v %v", c.line, ns, ok)
		}
	}
}

func TestRefusesANamespaceThatIsNoPlaceForFolders(t *testing.T) {
	for _, line := range []string{
		`* NAMESPACE NIL NIL NIL`, `* NAMESPACE (()) NIL NIL`, `* NAMESPACE ("INBOX.") NIL NIL`,
		`* NAMESPACE (("a*b" "/")) NIL NIL`, `* NAMESPACE (("a%" "/")) NIL NIL`, `* NAMESPACE (("INBOX." "..")) NIL NIL`,
		`* NAMESPACE (("` + strings.Repeat("x", 300) + `" "/")) NIL NIL`, `* LIST () "/" INBOX`,
	} {
		if ns, ok := namespaceFrom(mustParse(t, line)); ok {
			t.Errorf("%.40s: %+v", line, ns)
		}
	}
}

func TestSurvivesArbitraryBytes(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x5EED1A9, 0))
	alphabet := []byte("* ()[]{}<>\"\\\r\n0123456789AFETCHLIST NIL")
	for range 3000 {
		noise := make([]byte, rng.IntN(120))
		for i := range noise {
			if rng.IntN(2) == 0 {
				noise[i] = alphabet[rng.IntN(len(alphabet))]
			} else {
				noise[i] = byte(rng.IntN(256))
			}
		}
		if r, err := parseResponse(noise); err == nil {
			folderFrom(r)
			namespaceFrom(r)
			if r.kind == respData {
				fetchItems(r.values).summary()
			}
		}
		_, _, _ = literalLength(noise)
		allowsLiterals(noise)
	}
}

func TestLiteralsOnlyWhereTheGrammarAllowsThem(t *testing.T) {
	for line, want := range map[string]bool{
		"* 1 FETCH (BODY[] {5}": true, `* LIST () "/" {3}`: true, "* OK [ALERT] see {5}": false,
		"* BYE going {5}": false, "A0001 NO [TRYCREATE] {3}": false, "+ go ahead {9}": false,
	} {
		if allowsLiterals([]byte(line)) != want {
			t.Errorf("%q", line)
		}
	}
}

func TestUnreadableInternalDateFallsBackToNow(t *testing.T) {
	before := time.Now()
	s, ok := fetchItems(mustParse(t, `* 1 FETCH (UID 7 INTERNALDATE "yesterday-ish")`).values).summary()
	after := time.Now()
	if !ok || s.InternalDate.Before(before.Add(-time.Second)) || s.InternalDate.After(after.Add(time.Second)) {
		t.Fatalf("got %v, read between %v and %v", s.InternalDate, before, after)
	}
}

func TestSearchDatesHaveFourDigitYears(t *testing.T) {
	if got := searchDate(time.Date(-5, 1, 1, 0, 0, 0, 0, time.UTC)); got != "1-Jan-0001" {
		t.Errorf("before the era: %q", got)
	}
	if got := searchDate(time.Unix(1_793_959_200, 0)); got != "6-Nov-2026" {
		t.Errorf("got %q", got)
	}
}

// RFC 3501's date-day-fixed pads a day of one digit with a space.
func TestASpacePaddedDayIsRead(t *testing.T) {
	d, ok := parseInternalDate(" 6-Nov-2026 10:00:00 +0100")
	if !ok || !d.Equal(time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("got %v %v", d, ok)
	}
}

// literalReader answers one line and fails the test if a literal is read.
type literalReader struct {
	t    *testing.T
	line string
}

func (r literalReader) ReadLineWithin(int, time.Duration, time.Time) ([]byte, error) {
	return []byte(r.line), nil
}

func (r literalReader) ReadFullWithin(dst []byte, _ time.Duration, _ time.Time) error {
	r.t.Fatalf("read a literal of %d bytes", len(dst))
	return nil
}

func TestAnAbsurdLiteralIsNeverRead(t *testing.T) {
	for _, line := range []string{"* 1 FETCH (BODY[] {4294967295}", "* 1 FETCH (BODY[] {67108865}"} {
		if _, _, err := readResponse(literalReader{t, line}, time.Second, time.Second, 1<<16); !errors.Is(err, ErrProtocolViolation) {
			t.Fatalf("%s: %v", line, err)
		}
	}
}

// RFC 6154's \All, \Flagged and \Important are roles of their own; what they mean to an account
// is the mail service's to say.
func TestRoleForSpecialUseAllFlaggedImportant(t *testing.T) {
	for line, want := range map[string]FolderRole{
		`* LIST (\All \HasNoChildren) "/" "[Gmail]/All Mail"`:        RoleAll,
		`* LIST (\Flagged \HasNoChildren) "/" "[Gmail]/Starred"`:     RoleFlagged,
		`* LIST (\HasNoChildren \Important) "/" "[Gmail]/Important"`: RoleImportant,
	} {
		if f, ok := folderFrom(mustParse(t, line)); !ok || f.Role != want {
			t.Errorf("%s: %+v", line, f)
		}
	}
}

// A summary carries the server's id of the mail across folders: Gmail's X-GM-MSGID, else RFC
// 8474's EMAILID, else none.
func TestSummaryReadsTheEmailID(t *testing.T) {
	for line, want := range map[string]string{
		`* 1 FETCH (UID 5 X-GM-MSGID 1278455344230334865 FLAGS ())`: "gm:1278455344230334865",
		`* 1 FETCH (UID 5 EMAILID (M6d99ac3275bb4e) FLAGS ())`:      "oid:M6d99ac3275bb4e",
		`* 1 FETCH (UID 5 FLAGS ())`:                                "",
		`* 1 FETCH (UID 5 X-GM-MSGID "x y" EMAILID ())`:             "",
		`* 1 FETCH (UID 5 EMAILID (M6d99ac3275bb4e) X-GM-MSGID 42)`: "gm:42",
	} {
		r, err := parseResponse([]byte(line))
		if err != nil {
			t.Fatal(err)
		}
		if s, ok := fetchItems(r.values).summary(); !ok || s.EmailID != want {
			t.Errorf("%s: %+v", line, s)
		}
	}
}

// A [ that opens no section (a folder named a[b, a keyword todo[x) is an atom's own character:
// the response is read, never refused as a whole and never read on past its closing ).
func TestAtomWithUnbalancedBracket(t *testing.T) {
	f, ok := folderFrom(mustParse(t, `* LIST () "/" a[b`))
	if !ok || f.Path != "a[b" {
		t.Errorf("folder %+v", f)
	}
	r := mustParse(t, `* 1 FETCH (FLAGS (\Seen todo[x) UID 7)`)
	s, ok := fetchItems(r.values).summary()
	if !ok || s.UID != 7 || !slices.Equal(sorted(s.Flags), []string{"\\Seen", "todo[x"}) {
		t.Errorf("summary %+v", s)
	}
	// A section is still kept whole, spaces and parentheses included.
	r = mustParse(t, "* 2 FETCH (UID 8 BODY.PEEK[HEADER.FIELDS (SUBJECT)] {12}\r\nSubject: y\r\n)")
	if len(r.values) != 1 || r.values[0].kind != kindList || len(r.values[0].list) != 4 {
		t.Fatalf("section %+v", r.values)
	}
	if name, ok := r.values[0].list[2].text(); !ok || name != "BODY.PEEK[HEADER.FIELDS (SUBJECT)]" {
		t.Errorf("section named %q", name)
	}
}
