// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/imapserver"
)

// The tests of Tests/OutwrightIMAPTests/ResyncTests.swift, and the CONDSTORE and QRESYNC tests
// of ScriptedServerTests.swift.

// resyncScripted is a scripted server offering capabilities that ends an IDLE with its own tag.
func resyncScripted(t *testing.T, capabilities string, respond func(tag, line string) []string) lineconn.Endpoint {
	t.Helper()
	l := fakes.Listen(t, fakes.Options{}, func(c *fakes.Conn) {
		if c.WriteLine("* OK [CAPABILITY IMAP4rev1 "+capabilities+"] Ready") != nil {
			return
		}
		idleTag := ""
		for {
			line, err := c.ReadLine()
			if err != nil {
				return
			}
			if line == "DONE" {
				if c.WriteLine(idleTag+" OK idle done") != nil {
					return
				}
				continue
			}
			tag, _, _ := strings.Cut(line, " ")
			if strings.HasSuffix(line, " IDLE") {
				idleTag = tag
			}
			for _, answer := range respond(tag, line) {
				if c.WriteLine(answer) != nil {
					return
				}
			}
		}
	})
	return lineconn.Endpoint{Host: l.Host(), Port: l.Port(), Security: lineconn.PlainLoopbackOnly}
}

func flagsEqual(a, b map[uint32][]string) bool { return maps.EqualFunc(a, b, slices.Equal) }

func vanishedUIDs(r *ResyncChanges) []uint32 {
	var out []uint32
	for _, span := range r.Vanished {
		for u := span[0]; ; u++ {
			out = append(out, u)
			if u == span[1] {
				break
			}
		}
	}
	return out
}

func TestEnablesQResyncWhenOffered(t *testing.T) {
	if mode := signedIn(t, imapserver.Start(t, imapserver.Options{})).ResyncMode(); mode != ResyncQResync {
		t.Fatalf("QRESYNC offered: %v", mode)
	}
	condstore := imapserver.Start(t, imapserver.Options{})
	condstore.OfferCondstoreOnly()
	if mode := signedIn(t, condstore).ResyncMode(); mode != ResyncCondStore {
		t.Fatalf("CONDSTORE offered: %v", mode)
	}
	neither := imapserver.Start(t, imapserver.Options{})
	neither.OfferNoCondstore()
	if mode := signedIn(t, neither).ResyncMode(); mode != ResyncNone {
		t.Fatalf("neither offered: %v", mode)
	}
	if countServed(neither, "ENABLE") != 0 {
		t.Fatal("ENABLE sent with nothing to enable")
	}
}

func TestSelectReportsHighestModSeq(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.Deliver(message("one"), "INBOX")
	c := signedIn(t, s)
	status, err := c.Select(bg, "INBOX")
	if err != nil || status.HighestModSeq != s.HighestModSeq("INBOX") || status.HighestModSeq == 0 {
		t.Fatalf("status %+v, %v", status, err)
	}
	s.WithholdModSeq("INBOX")
	if withheld, err := c.Select(bg, "INBOX"); err != nil || withheld.HighestModSeq != 0 {
		t.Fatalf("withheld %+v, %v", withheld, err)
	}
}

// changedSinceMark selects the Inbox of three messages, runs change, and selects from the mark.
func changedSinceMark(t *testing.T, s *imapserver.Server, known [2]uint32, change func(c *Client)) (FolderStatus, *ResyncChanges) {
	t.Helper()
	for _, subject := range []string{"a", "b", "c"} {
		s.Deliver(message(subject), "INBOX")
	}
	c := signedIn(t, s)
	mark, err := c.Select(bg, "INBOX")
	if err != nil || mark.HighestModSeq == 0 {
		t.Fatalf("mark %+v, %v", mark, err)
	}
	change(c)
	status, changes, err := c.SelectFrom(bg, "INBOX", &QResyncPoint{UIDValidity: 1, ModSeq: mark.HighestModSeq, Known: &known})
	if err != nil {
		t.Fatal(err)
	}
	return status, changes
}

func seenAndExpunged(t *testing.T) func(c *Client) {
	return func(c *Client) {
		if err := c.SetFlags(bg, []string{`\Seen`}, []uint32{1}, true); err != nil {
			t.Fatal(err)
		}
		if err := c.SetFlags(bg, []string{`\Deleted`}, []uint32{2}, true); err != nil {
			t.Fatal(err)
		}
		if err := c.Expunge(bg, []uint32{2}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestQResyncSelectBringsChangesSincePoint(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	status, changes := changedSinceMark(t, s, [2]uint32{1, 3}, seenAndExpunged(t))
	if status.HighestModSeq != s.HighestModSeq("INBOX") {
		t.Fatalf("status %+v", status)
	}
	if changes == nil || !flagsEqual(changes.Flags, map[uint32][]string{1: {`\Seen`}}) || !slices.Equal(vanishedUIDs(changes), []uint32{2}) {
		t.Fatalf("changes %+v", changes)
	}
}

// Stalwart v0.16 says what changed before [CLOSED] when another folder is selected: the folder
// is left first (UNSELECT), so nothing is said of one before the other.
func TestChangesSaidBeforeClosedStillCome(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AnswerResyncBeforeClosed()
	_, changes := changedSinceMark(t, s, [2]uint32{1, 3}, seenAndExpunged(t))
	if changes == nil || !flagsEqual(changes.Flags, map[uint32][]string{1: {`\Seen`}}) || !slices.Equal(vanishedUIDs(changes), []uint32{2}) {
		t.Fatalf("changes %+v", changes)
	}
}

// Without UNSELECT a folder already selected cannot be left without a [CLOSED], so no point is
// asked from: the answer says so, and the caller reconciles another way.
func TestWithoutUnselectNoPointIsAskedFromASelectedFolder(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AnswerResyncBeforeClosed()
	s.WithholdUnselect()
	s.Deliver(message("a"), "INBOX")
	c := signedIn(t, s)
	mark, err := c.Select(bg, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	_, changes, err := c.SelectFrom(bg, "INBOX", &QResyncPoint{UIDValidity: 1, ModSeq: mark.HighestModSeq, Known: &[2]uint32{1, 1}})
	if err != nil || changes != nil {
		t.Fatalf("changes %+v, %v", changes, err)
	}
}

func TestQResyncSelectKeepsToTheKnownRange(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	_, changes := changedSinceMark(t, s, [2]uint32{2, 3}, func(c *Client) {
		if err := c.SetFlags(bg, []string{`\Seen`}, []uint32{1, 3}, true); err != nil {
			t.Fatal(err)
		}
	})
	if changes == nil || !flagsEqual(changes.Flags, map[uint32][]string{3: {`\Seen`}}) {
		t.Fatalf("changes %+v", changes)
	}
}

func TestAPlainSelectBringsNoChanges(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.Deliver(message("a"), "INBOX")
	status, changes, err := signedIn(t, s).SelectFrom(bg, "INBOX", nil)
	if err != nil || status.HighestModSeq == 0 || changes != nil {
		t.Fatalf("status %+v, changes %+v, %v", status, changes, err)
	}
}

func TestChangedFlagsReturnsOnlyChanged(t *testing.T) {
	for _, within := range []*[2]uint32{nil, {2, 3}} {
		s := imapserver.Start(t, imapserver.Options{})
		s.OfferCondstoreOnly()
		for _, subject := range []string{"a", "b", "c"} {
			s.Deliver(message(subject), "INBOX")
		}
		c := signedIn(t, s)
		mark, err := c.Select(bg, "INBOX")
		if err != nil || mark.HighestModSeq == 0 {
			t.Fatalf("mark %+v, %v", mark, err)
		}
		flagged, want := []uint32{2}, map[uint32][]string{2: {`\Flagged`}}
		if within != nil {
			// Kept to the span given.
			flagged, want = []uint32{1, 3}, map[uint32][]string{3: {`\Flagged`}}
		}
		if err := c.SetFlags(bg, []string{`\Flagged`}, flagged, true); err != nil {
			t.Fatal(err)
		}
		if got, err := c.ChangedFlags(bg, mark.HighestModSeq, within); err != nil || !flagsEqual(got, want) {
			t.Fatalf("within %v: %v, %v", within, got, err)
		}
	}
}

func TestPresentUIDsOmitsExpunged(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	for _, subject := range []string{"a", "b", "c"} {
		s.Deliver(message(subject), "INBOX")
	}
	c := inbox(t, s)
	seenAndExpunged(t)(c)
	if got, err := c.PresentUIDs(bg, []uint32{1, 2, 3}); err != nil || !maps.Equal(got, map[uint32]bool{1: true, 3: true}) {
		t.Fatalf("got %v, %v", got, err)
	}
	if got, err := c.PresentUIDs(bg, nil); err != nil || len(got) != 0 {
		t.Fatalf("none: %v, %v", got, err)
	}
}

func TestUIDRangesReadsSetsAndRanges(t *testing.T) {
	for _, c := range []struct {
		text string
		want [][2]uint32
	}{
		{"1,3:5,9", [][2]uint32{{1, 1}, {3, 5}, {9, 9}}},
		{"5:3", [][2]uint32{{3, 5}}},
		{"1:4294967295", [][2]uint32{{1, math.MaxUint32}}},
	} {
		if got, ok := uidRanges(c.text, maxVanishedRanges); !ok || !slices.Equal(got, c.want) {
			t.Fatalf("%q: %v", c.text, got)
		}
	}
	for _, bad := range []string{"0", "1:*", "", "1,,2", "a", "1:2:3", "4294967296", "-1"} {
		if got, ok := uidRanges(bad, maxVanishedRanges); ok {
			t.Fatalf("%q: %v", bad, got)
		}
	}
	if _, ok := uidRanges(evenUIDs(10_001), maxVanishedRanges); ok {
		t.Fatal("more ranges than the limit taken")
	}
}

// evenUIDs is 2,4,6,… n of them.
func evenUIDs(n int) string {
	parts := make([]string, n)
	for i := range parts {
		parts[i] = strconv.Itoa((i + 1) * 2)
	}
	return strings.Join(parts, ",")
}

func TestHighestModSeqParsesTwentyDigitsAtMost(t *testing.T) {
	status := func(code string) FolderStatus {
		st, err := folderStatus([]response{mustParse(t, "* OK [UIDVALIDITY 7] v"), mustParse(t, "* OK ["+code+"] m")})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	if got := status("HIGHESTMODSEQ 18446744073709551615").HighestModSeq; got != math.MaxUint64 {
		t.Fatalf("max: %d", got)
	}
	for _, code := range []string{"HIGHESTMODSEQ 18446744073709551616", "HIGHESTMODSEQ 000000000000000000001", "HIGHESTMODSEQ x", "NOMODSEQ"} {
		if got := status(code).HighestModSeq; got != 0 {
			t.Fatalf("%q: %d", code, got)
		}
	}
	if _, err := folderStatus([]response{mustParse(t, "* 3 EXISTS")}); kindOf(err) != KindProtocolViolation {
		t.Fatalf("without UIDVALIDITY: %v", err)
	}
}

func TestUIDRangesNeverPanicOnArbitraryBytes(t *testing.T) {
	r := rand.New(rand.NewPCG(0x7162, 0))
	for range 5000 {
		text := string(noise(r, "0123456789:,*  ", r.IntN(60)))
		if ranges, ok := uidRanges(text, maxVanishedRanges); ok {
			for _, span := range ranges {
				if span[0] == 0 || span[0] > span[1] {
					t.Fatalf("%q: %v", text, ranges)
				}
			}
		}
	}
}

func TestResyncChangesNeverPanicOnArbitraryResponses(t *testing.T) {
	r := rand.New(rand.NewPCG(0x7164, 0))
	for range 5000 {
		prefix := "* 3 FETCH "
		if r.IntN(2) == 0 {
			prefix = "* VANISHED "
		}
		if resp, err := parseResponse(append([]byte(prefix), noise(r, "0123456789:,* ()UIDFLAGSMODSEQEARLIER\\Seen", r.IntN(80))...)); err == nil {
			_, _ = resyncChanges([]response{resp})
		}
	}
}

func TestSelectStatusNeverPanicsOnArbitraryCodes(t *testing.T) {
	r := rand.New(rand.NewPCG(0x7163, 0))
	for range 5000 {
		line := append(append([]byte("* OK ["), noise(r, "0123456789 HIGHESTMODSEQNOMODSEQUIDVALIDITY[]", r.IntN(60))...), "] x"...)
		if resp, err := parseResponse(line); err == nil {
			_, _ = folderStatus([]response{resp})
			_, _ = resyncChanges([]response{resp})
		}
	}
}

func TestOversizedVanishedIsRefused(t *testing.T) {
	many := evenUIDs(10_001)
	e := resyncScripted(t, "ENABLE QRESYNC CONDSTORE", func(tag, line string) []string {
		switch {
		case strings.Contains(line, "ENABLE"):
			return []string{"* ENABLED QRESYNC", tag + " OK enabled"}
		case strings.Contains(line, "SELECT"):
			return []string{"* OK [UIDVALIDITY 1] v", "* OK [HIGHESTMODSEQ 40] m", "* VANISHED (EARLIER) " + many, tag + " OK selected"}
		}
		return []string{tag + " OK done"}
	})
	c := scriptedClient(t, e, quick())
	if _, _, err := c.SelectFrom(bg, "INBOX", &QResyncPoint{UIDValidity: 1, ModSeq: 3}); kindOf(err) != KindProtocolViolation {
		t.Fatalf("got %v", err)
	}
}

func TestPresentUIDsSplitsLongSets(t *testing.T) {
	e := resyncScripted(t, "ENABLE CONDSTORE", func(tag, line string) []string {
		_, set, found := strings.Cut(line, "UID SEARCH UID ")
		if !found {
			return []string{tag + " OK done"}
		}
		answer := "* SEARCH"
		if len(line) >= 65_536 {
			answer += " TOO-LONG"
		}
		for _, part := range strings.Split(set, ",") {
			if n, _ := strconv.Atoi(part); n%4 == 0 {
				answer += " " + part
			}
		}
		return []string{answer, tag + " OK searched"}
	})
	c := scriptedClient(t, e, quick())
	var uids []uint32
	want := map[uint32]bool{}
	for i := uint32(1); i <= 12_000; i++ {
		uids = append(uids, i*2)
		if i*2%4 == 0 {
			want[i*2] = true
		}
	}
	if got, err := c.PresentUIDs(bg, uids); err != nil || !maps.Equal(got, want) {
		t.Fatalf("got %d present, %v", len(got), err)
	}
}

func TestChangesBeforeClosedBelongToTheFolderLeft(t *testing.T) {
	e := resyncScripted(t, "ENABLE QRESYNC CONDSTORE", func(tag, line string) []string {
		switch {
		case strings.Contains(line, "ENABLE"):
			return []string{"* ENABLED QRESYNC", tag + " OK enabled"}
		case strings.Contains(line, "SELECT"):
			return []string{
				"* VANISHED 12", `* 4 FETCH (UID 12 FLAGS (\Seen) MODSEQ (30))`, "* OK [CLOSED] left",
				"* 9 EXISTS", "* OK [UIDVALIDITY 1] v", "* OK [HIGHESTMODSEQ 40] m",
				"* VANISHED (EARLIER) 7", `* 4 FETCH (UID 5 FLAGS (\Flagged) MODSEQ (39))`,
				tag + " OK selected",
			}
		}
		return []string{tag + " OK done"}
	})
	c := scriptedClient(t, e, quick())
	status, changes, err := c.SelectFrom(bg, "Archive", &QResyncPoint{UIDValidity: 1, ModSeq: 3})
	if err != nil || status.Exists != 9 || changes == nil {
		t.Fatalf("status %+v, changes %+v, %v", status, changes, err)
	}
	if !slices.Equal(changes.Vanished, [][2]uint32{{7, 7}}) || !flagsEqual(changes.Flags, map[uint32][]string{5: {`\Flagged`}}) {
		t.Fatalf("changes %+v", changes)
	}
}

// noise is n bytes, each from alphabet or any byte, as the Swift tests' generator makes them.
func noise(r *rand.Rand, alphabet string, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		if r.IntN(2) == 0 {
			out[i] = alphabet[r.IntN(len(alphabet))]
		} else {
			out[i] = byte(r.IntN(256))
		}
	}
	return out
}
