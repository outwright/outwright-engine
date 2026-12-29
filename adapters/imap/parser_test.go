// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"errors"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestParserAndStructure is what the client reads from the wire, with no connection: every size of an answer
// bounded, the folder, status and message lines read, the body structure's attachments, files and names
// seen without the body, and arbitrary bytes never a crash. Sizes are crossed with tiny limits.
func TestParserAndStructure(t *testing.T) {
	if !t.Run("an answer is read within its limits: a literal, its count, the whole, the depth of a list", func(t *testing.T) {
		limits := readLimits{literal: 64, response: 150, literals: 3}
		read := func(lines []string, literal string) error {
			_, _, err := readResponseWith(&wireReader{lines: bytesOf(lines), literal: []byte(literal)}, time.Second, time.Second, 1<<20, limits)
			return err
		}
		if err := read([]string{"* 1 FETCH (UID 7 BODY[] {64}", ")"}, strings.Repeat("x", 64)); err != nil {
			t.Errorf("a literal at the limit: %v", err)
		}
		if err := read([]string{"* 1 FETCH (UID 7 BODY[] {65}", ")"}, strings.Repeat("x", 65)); !errors.Is(err, ErrProtocolViolation) {
			t.Errorf("a literal over the limit: %v", err)
		}
		if err := read([]string{"* 1 FETCH (BODY[1] {1}", " BODY[2] {1}", " BODY[3] {1}", " BODY[4] {1}", ")"}, "x"); !errors.Is(err, ErrProtocolViolation) {
			t.Errorf("more literals than allowed: %v", err)
		}
		if err := read([]string{"* 1 FETCH (BODY[1] {60}", " BODY[2] {60}", " BODY[3] {60}", ")"}, strings.Repeat("x", 60)); !errors.Is(err, ErrProtocolViolation) {
			t.Errorf("a response over its total: %v", err)
		}
		for _, line := range []string{"* 1 FETCH (BODY[] {4294967295}", "* 1 FETCH (BODY[] {67108865}", "* 1 FETCH (BODY[] {99999999999999999999}"} {
			if _, _, err := literalLength([]byte(line)); !errors.Is(err, ErrProtocolViolation) {
				t.Errorf("%q: %v", line, err)
			}
			if _, _, err := readResponse(&literalReader{t, line}, time.Second, time.Second, 1<<16); !errors.Is(err, ErrProtocolViolation) {
				t.Errorf("%q read: %v", line, err)
			}
		}
		if n, ok, err := literalLength([]byte("* 1 FETCH (BODY[] {5}")); err != nil || !ok || n != 5 {
			t.Errorf("{5}: %d %v %v", n, ok, err)
		}
		if _, ok, err := literalLength([]byte("* OK done")); err != nil || ok {
			t.Errorf("none: %v %v", ok, err)
		}
		for _, s := range []string{"* 1 FETCH (BODY[] {70000000}\r\nshort)", "* 1 FETCH (BODY[] {20}\r\nshort)"} {
			if _, err := parseResponse([]byte(s)); !errors.Is(err, ErrProtocolViolation) {
				t.Errorf("%q: %v", s, err)
			}
		}
		for line, want := range map[string]bool{"* 1 FETCH (BODY[] {5}": true, `* LIST () "/" {3}`: true, "* OK [ALERT] see {5}": false,
			"* BYE going {5}": false, "A0001 NO [TRYCREATE] {3}": false, "+ go ahead {9}": false} {
			if allowsLiterals([]byte(line)) != want {
				t.Errorf("literals allowed in %q: %v", line, !want)
			}
		}
		deep := "* 1 FETCH (BODYSTRUCTURE " + strings.Repeat("(", maxDepth+8) + strings.Repeat(")", maxDepth+8) + " UID 5)"
		r, err := parseResponse([]byte(deep))
		if s, ok := fetchItems(r.values).summary(); err != nil || !ok || s.UID != 5 {
			t.Errorf("the rest of a deeply nested response was lost: %+v %v", s, err)
		}
		if _, err := parseResponse([]byte("* 1 FETCH " + strings.Repeat("(", maxDepth+8))); !errors.Is(err, ErrProtocolViolation) {
			t.Errorf("unclosed: %v", err)
		}
	}) {
		return
	}

	if !t.Run("lines are read: fetch items, folders and their roles, status, namespaces, dates and ids", func(t *testing.T) {
		r := mustParse(t, "* 3 FETCH (UID 42 FLAGS (\\Seen $Label1) INTERNALDATE \"06-Nov-2026 10:00:00 +0100\" "+
			"RFC822.SIZE 12 BODY[HEADER] {12}\r\nSubject: x\r\n BODY[TEXT]<0> \"a \\\"q\\\" b\")")
		s, ok := fetchItems(r.values).summary()
		if r.kind != respData || r.number != 3 || r.keyword != "FETCH" || !ok || s.UID != 42 || !slices.Equal(sorted(s.Flags), []string{"$Label1", "\\Seen"}) ||
			s.Size != 12 || string(s.Headers) != "Subject: x\r\n" || string(s.PartialText) != `a "q" b` || s.InternalDate.Unix() != 1_793_955_600 {
			t.Fatalf("summary %+v", s)
		}
		if d, _ := fetchItems(mustParse(t, `* 1 FETCH (UID 7 INTERNALDATE "yesterday-ish")`).values).summary(); d.InternalDate.Year() < 2026 {
			t.Errorf("an unreadable date: %v", d.InternalDate)
		}
		if d, ok := parseInternalDate(" 6-Nov-2026 10:00:00 +0100"); !ok || !d.Equal(time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)) {
			t.Errorf("a space-padded day: %v %v", d, ok)
		}
		if got := searchDate(time.Date(-5, 1, 1, 0, 0, 0, 0, time.UTC)); got != "1-Jan-0001" || searchDate(time.Unix(1_793_959_200, 0)) != "6-Nov-2026" {
			t.Errorf("search dates: %q", got)
		}
		for line, want := range map[string]string{
			`* 1 FETCH (UID 5 X-GM-MSGID 1278455344230334865 FLAGS ())`: "gm:1278455344230334865", `* 1 FETCH (UID 5 EMAILID (M6d99ac3275bb4e) FLAGS ())`: "oid:M6d99ac3275bb4e",
			`* 1 FETCH (UID 5 FLAGS ())`: "", `* 1 FETCH (UID 5 X-GM-MSGID "x y" EMAILID ())`: "", `* 1 FETCH (UID 5 EMAILID (M6d99ac3275bb4e) X-GM-MSGID 42)`: "gm:42",
		} {
			if s, ok := fetchItems(mustParse(t, line).values).summary(); !ok || s.EmailID != want {
				t.Errorf("%s: %+v", line, s)
			}
		}
		if s, ok := fetchItems(mustParse(t, `* 1 FETCH (FLAGS (\Seen todo[x) UID 7)`).values).summary(); !ok || s.UID != 7 || !slices.Equal(sorted(s.Flags), []string{"\\Seen", "todo[x"}) {
			t.Errorf("an atom with an unbalanced bracket: %+v", s)
		}
		sect := mustParse(t, "* 2 FETCH (UID 8 BODY.PEEK[HEADER.FIELDS (SUBJECT)] {12}\r\nSubject: y\r\n)")
		if name, ok := sect.values[0].list[2].text(); len(sect.values) != 1 || !ok || name != "BODY.PEEK[HEADER.FIELDS (SUBJECT)]" {
			t.Errorf("a section named %q", name)
		}

		f, ok := folderFrom(mustParse(t, `* LIST (\HasNoChildren \Sent) "/" "Sent"`))
		if !ok || f.Role != RoleSent || f.Path != "Sent" || !f.Selectable {
			t.Errorf("sent %+v", f)
		}
		if f, ok := folderFrom(mustParse(t, `* LIST () "." INBOX.Skr&AOQ-ppost`)); !ok || f.Role != RoleJunk || f.Name != "Skräppost" || f.Path != "INBOX.Skr&AOQ-ppost" {
			t.Errorf("junk %+v", f)
		}
		if f, ok := folderFrom(mustParse(t, `* LIST (\Noselect) NIL inbox`)); !ok || f.Role != RoleInbox || f.Selectable {
			t.Errorf("inbox %+v", f)
		}
		if f, ok := folderFrom(mustParse(t, "* LIST () \"/\" {11}\r\nDeleted Ite")); !ok || f.Name != "Deleted Ite" || f.Role != RoleOther {
			t.Errorf("literal %+v", f)
		}
		if f, ok := folderFrom(mustParse(t, `* LIST () "/" a[b`)); !ok || f.Path != "a[b" {
			t.Errorf("a[b: %+v", f)
		}
		for line, want := range map[string]FolderRole{
			`* LIST () "/" Trash`: RoleTrash, `* LIST () "/" INBOX/Trash`: RoleTrash, `* LIST () "/" Projects/Trash`: RoleOther, `* LIST () "/" INBOX/Old/Sent`: RoleOther,
			`* LIST (\Sent) "/" Projects/Outbox`: RoleSent, `* LIST (\All \HasNoChildren) "/" "[Gmail]/All Mail"`: RoleAll,
			`* LIST (\Flagged \HasNoChildren) "/" "[Gmail]/Starred"`: RoleFlagged, `* LIST (\HasNoChildren \Important) "/" "[Gmail]/Important"`: RoleImportant,
		} {
			if f, _ := folderFrom(mustParse(t, line)); f.Role != want {
				t.Errorf("%s: %s", line, f.Role)
			}
		}
		if st := mustParse(t, "A0001 NO [TRYCREATE] No such mailbox (really"); st.kind != respStatus || st.tag != "A0001" || st.status != statusNo || st.code != "TRYCREATE" || st.text != "No such mailbox (really" {
			t.Errorf("status %+v", st)
		}
		for _, c := range []struct{ line, prefix, delim string }{{`* NAMESPACE (("INBOX." ".")) NIL NIL`, "INBOX.", "."}, {`* NAMESPACE (("" "/")) NIL NIL`, "", "/"},
			{`* NAMESPACE (("INBOX" ".")) NIL NIL`, "INBOX.", "."}, {`* NAMESPACE (("" NIL)) NIL NIL`, "", ""}} {
			if ns, ok := namespaceFrom(mustParse(t, c.line)); !ok || ns.Prefix != c.prefix || ns.Delimiter != c.delim {
				t.Errorf("%s: %+v %v", c.line, ns, ok)
			}
		}
		for _, line := range []string{`* NAMESPACE NIL NIL NIL`, `* NAMESPACE (()) NIL NIL`, `* NAMESPACE ("INBOX.") NIL NIL`, `* NAMESPACE (("a*b" "/")) NIL NIL`,
			`* NAMESPACE (("a%" "/")) NIL NIL`, `* NAMESPACE (("INBOX." "..")) NIL NIL`, `* NAMESPACE (("` + strings.Repeat("x", 300) + `" "/")) NIL NIL`, `* LIST () "/" INBOX`} {
			if ns, ok := namespaceFrom(mustParse(t, line)); ok {
				t.Errorf("%.40s: %+v", line, ns)
			}
		}
		status := func(lines ...string) FolderStatus {
			rs := []response{mustParse(t, "* OK [UIDVALIDITY 7] v")}
			for _, l := range lines {
				rs = append(rs, mustParse(t, l))
			}
			st, err := folderStatus(rs)
			if err != nil {
				t.Fatal(err)
			}
			return st
		}
		if st := status(`* OK [PERMANENTFLAGS (\Seen \Flagged \*)] x`); !st.Keeps("$Junk") || !st.Keeps("$Phishing") {
			t.Error(`\* keeps no keyword`)
		}
		if st := status(`* OK [PERMANENTFLAGS (\Seen $junk)] x`); !st.Keeps("$Junk") || st.Keeps("$NotJunk") || status(`* OK [PERMANENTFLAGS (\Seen)] x`).Keeps("$Junk") ||
			status(`* OK [PERMANENTFLAGS ()] x`).Keeps("$Junk") || !status().Keeps("$Junk") {
			t.Error("the keywords a folder keeps")
		}
		for _, line := range []string{"* OK [PERMANENTFLAGS (" + strings.Repeat(`$k `, maxPermanentFlags+50) + `\*)] x`, `* OK [PERMANENTFLAGS (\Seen] x`, `* OK [PERMANENTFLAGS] x`} {
			if st := status(line); len(st.PermanentFlags) > maxPermanentFlags {
				t.Errorf("%d flags kept", len(st.PermanentFlags))
			}
		}
		if got := status("* OK [HIGHESTMODSEQ 18446744073709551615] m").HighestModSeq; got != math.MaxUint64 {
			t.Errorf("max modseq: %d", got)
		}
		for _, code := range []string{"HIGHESTMODSEQ 18446744073709551616", "HIGHESTMODSEQ 000000000000000000001", "HIGHESTMODSEQ x", "NOMODSEQ"} {
			if got := status("* OK [" + code + "] m").HighestModSeq; got != 0 {
				t.Errorf("%q: %d", code, got)
			}
		}
		if _, err := folderStatus([]response{mustParse(t, "* 3 EXISTS")}); kindOf(err) != KindProtocolViolation {
			t.Errorf("without UIDVALIDITY: %v", err)
		}
	}) {
		return
	}

	if !t.Run("the body structure shows invitations, files and names without the body", func(t *testing.T) {
		got := outlineOf(t, `* 1 FETCH (UID 9 BODYSTRUCTURE (("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 20 1 NIL NIL NIL)`+
			`("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "QUOTED-PRINTABLE" 90000 900 NIL NIL NIL)`+
			`("text" "calendar" ("charset" "utf-8" "method" "REQUEST") NIL NIL "BASE64" 2400 31 NIL NIL NIL) "ALTERNATIVE" ("BOUNDARY" "b1") NIL NIL))`)
		if len(got) != 1 || got[0].Method != "REQUEST" {
			t.Errorf("an invitation: %+v", got)
		}
		if got := outlineOf(t, `* 1 FETCH (UID 9 BODYSTRUCTURE (("TEXT" "PLAIN" NIL NIL NIL "7BIT" 20 1)`+
			`("MESSAGE" "RFC822" NIL NIL NIL "7BIT" 900 (NIL "Fwd" NIL NIL NIL NIL NIL NIL NIL NIL) ("TEXT" "CALENDAR" ("METHOD" "REQUEST") NIL NIL "7BIT" 400 10) 30) "MIXED"))`); len(got) != 0 {
			t.Errorf("a calendar in an attached message: %+v", got)
		}
		if got := outlineOf(t, `* 1 FETCH (UID 9 BODYSTRUCTURE ("TEXT" "CALENDAR" NIL NIL NIL "7BIT" 300 9))`); len(got) != 1 || got[0].Method != "" {
			t.Errorf("only a calendar: %+v", got)
		}
		if got := outlineOf(t, `* 1 FETCH (UID 9 FLAGS ())`); len(got) != 0 {
			t.Errorf("no structure: %+v", got)
		}
		rng := rand.New(rand.NewPCG(0xB0D7, 0))
		words := []string{"TEXT", "CALENDAR", "text", "calendar", "MESSAGE", "RFC822", "METHOD", "REQUEST", "NIL", "12", "-1", "99999999999", "ALTERNATIVE", ""}
		var tree func(depth int) value
		tree = func(depth int) value {
			pick := rng.IntN(10)
			if depth > 0 && pick < 4 {
				var l []value
				for range rng.IntN(12) {
					l = append(l, tree(depth-1))
				}
				return listValue(l)
			}
			if w := words[rng.IntN(len(words))]; pick < 7 {
				return atomValue(w)
			} else {
				return stringValue([]byte(w))
			}
		}
		for range 300 {
			if s, _ := fetchItems([]value{listValue([]value{atomValue("UID"), atomValue("1"), atomValue("BODYSTRUCTURE"), tree(8)})}).summary(); len(s.CalendarParts) > maxCalendarParts {
				t.Fatalf("%d parts", len(s.CalendarParts))
			}
		}

		csv := `("TEXT" "CSV" ("CHARSET" "utf-8" "NAME" "data.csv") NIL NIL "BASE64" 200 3 NIL ("ATTACHMENT" ("FILENAME" "data.csv")) NIL NIL)`
		signed := `((` + plainPart + csv + ` "MIXED" ("BOUNDARY" "m") NIL NIL)` + signaturePart + signedTail
		for name, c := range map[string]struct {
			structure string
			file      bool
			text      bool
		}{
			"a signed message's file":       {signed, true, true},
			"a signature":                   {`(` + plainPart + signaturePart + signedTail, false, true},
			"related pictures":              {`(("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "7BIT" 200 4 NIL NIL NIL NIL)("IMAGE" "PNG" ("NAME" "a.png") "<pic1@example.org>" NIL "BASE64" 5000 NIL ("INLINE" ("FILENAME" "a.png")) NIL NIL) "RELATED" ("BOUNDARY" "r") NIL NIL)`, false, true},
			"inline in mixed":               {`(` + plainPart + `("IMAGE" "JPEG" NIL NIL NIL "BASE64" 5000 NIL ("INLINE" NIL) NIL NIL) "MIXED")`, false, true},
			"alternatives":                  {`(` + plainPart + `("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "7BIT" 200 4) "ALTERNATIVE")`, false, true},
			"an invitation":                 {`(` + plainPart + `("text" "calendar" ("method" "REQUEST") NIL NIL "BASE64" 2400 31 NIL NIL NIL NIL) "ALTERNATIVE")`, false, true},
			"one text":                      {plainPart, false, true},
			"a pdf without a disposition":   {`(` + plainPart + `("APPLICATION" "PDF" ("NAME" "a.pdf") NIL NIL "BASE64" 9000) "MIXED")`, true, true},
			"a named text":                  {`(` + plainPart + `("TEXT" "PLAIN" ("NAME" "notes.txt") NIL NIL "7BIT" 20 1) "MIXED")`, true, true},
			"an attached message":           {`(` + plainPart + `("MESSAGE" "RFC822" NIL NIL NIL "7BIT" 900 (NIL "Fwd" NIL NIL NIL NIL NIL NIL NIL NIL) ("TEXT" "PLAIN" NIL NIL NIL "7BIT" 400 10) 30) "MIXED")`, true, true},
			"a message that is one file":    {`("APPLICATION" "ZIP" NIL NIL NIL "BASE64" 9000)`, true, true},
			"a calendar named by name*":     {`(` + plainPart + `("TEXT" "CALENDAR" ("NAME*" "utf-8''m%C3%B6te.ics") NIL NIL "7BIT" 200 4) "MIXED")`, true, true},
			"a calendar named by filename*": {`(` + plainPart + `("TEXT" "CALENDAR" NIL NIL NIL "7BIT" 200 4 NIL ("INLINE" ("FILENAME*0*" "utf-8''m%C3%B6te" "FILENAME*1" ".ics")) NIL NIL) "MIXED")`, true, true},
			"an encrypted message":          {`(("APPLICATION" "PGP-ENCRYPTED" NIL NIL "PGP/MIME version identification" "7BIT" 11 NIL NIL NIL NIL)("APPLICATION" "OCTET-STREAM" ("NAME" "encrypted.asc") NIL "OpenPGP encrypted message" "7BIT" 5000 NIL ("INLINE" ("FILENAME" "encrypted.asc")) NIL NIL) "ENCRYPTED" ("PROTOCOL" "application/pgp-encrypted" "BOUNDARY" "e") NIL NIL)`, false, true},
			"an S/MIME message":             {`("APPLICATION" "PKCS7-MIME" ("SMIME-TYPE" "enveloped-data" "NAME" "smime.p7m") NIL NIL "BASE64" 9000 NIL ("ATTACHMENT" ("FILENAME" "smime.p7m")) NIL NIL)`, false, true},
			"an inline attached message":    {`(` + plainPart + `("MESSAGE" "RFC822" NIL NIL NIL "7BIT" 900 (NIL "Fwd" NIL NIL NIL NIL NIL NIL NIL NIL) ("TEXT" "PLAIN" NIL NIL NIL "7BIT" 400 10) 30 NIL ("INLINE" NIL) NIL NIL) "MIXED")`, true, true},
			"a picture by its id alone":     {`(` + plainPart + `("IMAGE" "PNG" NIL "<p1@example.org>" NIL "BASE64" 5000) "RELATED")`, false, true},
			"a pdf by its id alone":         {`(` + plainPart + `("APPLICATION" "PDF" NIL "<d1@example.org>" NIL "BASE64" 5000) "RELATED")`, false, true},
			"a named pdf sent inline":       {`(` + plainPart + `("APPLICATION" "PDF" ("NAME" "a.pdf") NIL NIL "BASE64" 9000 NIL ("INLINE" ("FILENAME" "a.pdf")) NIL NIL) "MIXED")`, true, true},
			"a signature in a mixed":        {`(` + plainPart + signaturePart + ` "MIXED")`, true, true},
			"a second text":                 {`(` + plainPart + plainPart + ` "MIXED")`, true, true},
			"a second text inline":          {`(` + plainPart + `("TEXT" "PLAIN" NIL NIL NIL "7BIT" 20 1 NIL ("INLINE" NIL) NIL NIL) "MIXED")`, false, true},
			"a named calendar":              {`(` + plainPart + `("TEXT" "CALENDAR" ("NAME" "trip.ics") NIL NIL "7BIT" 300 9) "MIXED")`, true, true},
			"a NIL structure":               {`NIL`, false, false},
			"an empty structure":            {`()`, false, false},
		} {
			has, structured := fileOf(t, `* 1 FETCH (UID 9 BODYSTRUCTURE `+c.structure+`)`)
			if has != c.file || structured != c.text {
				t.Errorf("%s: file %v, structured %v", name, has, structured)
			}
		}
		if has, structured := fileOf(t, `* 1 FETCH (UID 9 FLAGS ())`); has || structured {
			t.Errorf("no structure: has %v, structured %v", has, structured)
		}

		named, ok := fetchItems(mustParse(t, `* 1 FETCH (UID 9 BODYSTRUCTURE (`+
			`("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 20 1 NIL NIL NIL)`+
			`("MESSAGE" "RFC822" ("NAME" "=?UTF-8?Q?=C3=85rets_julkalender.eml?=") NIL NIL "7BIT" 100 NIL NIL NIL NIL ("ATTACHMENT" ("FILENAME" "=?UTF-8?Q?=C3=85rets_julkalender_=C3=A4r_h=C3=A4r!.eml?=")) NIL NIL)`+
			`("APPLICATION" "PDF" NIL NIL NIL "BASE64" 100 NIL ("ATTACHMENT" ("FILENAME*" "utf-8''%C3%A5r.pdf")) NIL NIL)`+
			`("APPLICATION" "PDF" NIL NIL NIL "BASE64" 100 NIL ("ATTACHMENT" ("FILENAME*0*" "utf-8''%C3%A5" "FILENAME*1" "rsbok.pdf")) NIL NIL)`+
			`("APPLICATION" "PDF" ("NAME*" "iso-8859-1''l%E5n.pdf") NIL NIL "BASE64" 100 NIL NIL NIL NIL)`+
			` "MIXED" ("BOUNDARY" "b1") NIL NIL))`).values).summary()
		var names []string
		for _, p := range named.Structure {
			if p.Name != "" {
				names = append(names, p.Name)
			}
		}
		if want := []string{"Årets julkalender är här!.eml", "år.pdf", "årsbok.pdf", "lån.pdf"}; !ok || !slices.Equal(names, want) {
			t.Errorf("names %q, want %q", names, want)
		}
		pdf := `("APPLICATION" "PDF" ("NAME" "a.pdf") NIL NIL "BASE64" 200 NIL ("ATTACHMENT" ("FILENAME" "a.pdf")) NIL NIL)`
		html := `("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "7BIT" 9000 90 NIL NIL NIL NIL)`
		if s, ok := fetchItems(mustParse(t, `* 1 FETCH (UID 9 BODYSTRUCTURE (`+pdf+html+` "MIXED" ("BOUNDARY" "m") NIL NIL))`).values).summary(); !ok || s.PreviewPart == nil || s.PreviewPart.Section != "2" || !s.HasFile {
			t.Errorf("the HTML after a file is the preview part: %+v", s)
		}
	}) {
		return
	}

	t.Run("sets and ranges the server names are bounded, and arbitrary bytes never crash a reader", func(t *testing.T) {
		for _, c := range []struct {
			uids []uint32
			want string
		}{{[]uint32{1, 2, 3, 7}, "1:3,7"}, {[]uint32{5}, "5"}, {[]uint32{4294967294, 4294967295}, "4294967294:4294967295"}, {nil, ""}} {
			if got := uidSetText(c.uids); got != c.want {
				t.Errorf("%v: %q", c.uids, got)
			}
		}
		if got := chunks([]uint32{3, 1, 3, 2, 9}, 2); len(got) != 2 || !slices.Equal(got[0], []uint32{1, 2}) || !slices.Equal(got[1], []uint32{3, 9}) {
			t.Errorf("chunks %v", got)
		}
		if got, ok := uidSet("4:6,9"); !ok || !slices.Equal(got, []uint32{4, 5, 6, 9}) {
			t.Errorf("a COPYUID set %v", got)
		}
		for _, bad := range []string{"1:20000", "a", "1::2", "4294967296", ""} {
			if got, ok := uidSet(bad); ok && len(got) > 0 {
				t.Errorf("%q: %v", bad, got)
			}
		}
		for _, c := range []struct {
			text string
			want [][2]uint32
		}{{"1,3:5,9", [][2]uint32{{1, 1}, {3, 5}, {9, 9}}}, {"5:3", [][2]uint32{{3, 5}}}, {"1:4294967295", [][2]uint32{{1, math.MaxUint32}}}} {
			if got, ok := uidRanges(c.text, maxVanishedRanges); !ok || !slices.Equal(got, c.want) {
				t.Errorf("%q: %v", c.text, got)
			}
		}
		for _, bad := range []string{"0", "1:*", "", "1,,2", "a", "1:2:3", "4294967296", "-1"} {
			if got, ok := uidRanges(bad, maxVanishedRanges); ok {
				t.Errorf("%q: %v", bad, got)
			}
		}
		if _, ok := uidRanges(evenUIDs(maxVanishedRanges+1), maxVanishedRanges); ok {
			t.Error("more ranges than the limit taken")
		}
		if r, err := parseResponse([]byte("* ID NIL")); err != nil || len(idFields([]response{r})) != 0 {
			t.Errorf("ID NIL: %v", err)
		}
		var responses []response
		for _, line := range []string{`* METADATA "" (/private/a "1" /private/b NIL)`, `* METADATA "INBOX" (/private/c "2")`, `* METADATA "" (/private/d)`} {
			responses = append(responses, mustParse(t, line))
		}
		if got := metadataEntries(responses); len(got) != 1 || got["/private/a"] != "1" {
			t.Errorf("metadata entries %v", got)
		}

		rng := rand.New(rand.NewPCG(0x5EED1A9, 0))
		alphabet := "* ()[]{}<>\"\\\r\n0123456789AFETCHLISTUIDMODSEQEARLIER NIL"
		for range 300 {
			b := noise(rng, alphabet, rng.IntN(100))
			if r, err := parseResponse(b); err == nil {
				folderFrom(r)
				namespaceFrom(r)
				if r.kind == respData {
					fetchItems(r.values).summary()
				}
				_, _ = folderStatus([]response{r})
				_, _ = resyncChanges([]response{r})
			}
			_, _, _ = literalLength(b)
			allowsLiterals(b)
			if ranges, ok := uidRanges(string(b), maxVanishedRanges); ok {
				for _, span := range ranges {
					if span[0] == 0 || span[0] > span[1] {
						t.Fatalf("%q: %v", b, ranges)
					}
				}
			}
		}
	})
}

func bytesOf(lines []string) [][]byte {
	out := make([][]byte, len(lines))
	for i, l := range lines {
		out[i] = []byte(l)
	}
	return out
}
