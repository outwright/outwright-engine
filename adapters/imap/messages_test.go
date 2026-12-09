// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// The message tests of Tests/OutwrightIMAPTests/ClientTests.swift, the append hook of
// MetadataTests.swift, and the message limits.

func inbox(t *testing.T, s *imapserver.Server) *Client {
	t.Helper()
	c := signedIn(t, s)
	if _, err := c.Select(bg, "INBOX"); err != nil {
		t.Fatal(err)
	}
	return c
}

func uidsOf(ms []imapserver.Message) []uint32 {
	var out []uint32
	for _, m := range ms {
		out = append(out, m.UID)
	}
	return out
}

func sameUIDs(t *testing.T, what string, got []uint32, err error, want ...uint32) {
	t.Helper()
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("%s: got %v, %v; want %v", what, got, err, want)
	}
}

func TestFindsMailBetweenTwoDays(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	older := s.Deliver(mail("older", "Mon, 06 Jan 2020 10:00:00 +0000", "x"), "INBOX")
	middle := s.Deliver(mail("middle", "Wed, 03 Jun 2026 10:00:00 +0000", "x"), "INBOX")
	s.Deliver(message("newest"), "INBOX")
	c := inbox(t, s)
	since := utc(2026, 5, 1)
	got, err := c.UIDsBetween(bg, &since, utc(2026, 7, 1))
	sameUIDs(t, "between", got, err, middle)
	got, err = c.UIDsBetween(bg, nil, utc(2026, 7, 1))
	sameUIDs(t, "before", got, err, older, middle)
	got, err = c.UIDsBetween(bg, nil, utc(2019, 1, 1))
	sameUIDs(t, "before 2019", got, err)
}

func TestFetchesSummariesSinceDate(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	oldMessage := mail("old", "Mon, 06 Jan 2020 10:00:00 +0000", "Hello there")
	newMessage := mail("new", recent, strings.Repeat("abcdefgh", 1000))
	old := s.Deliver(oldMessage, "INBOX")
	fresh := s.Deliver(newMessage, "INBOX", `\Seen`)
	c := inbox(t, s)
	got, err := c.UIDsSince(bg, utc(2026, 10, 1))
	sameUIDs(t, "since October", got, err, fresh)
	got, err = c.UIDsSince(bg, time.Time{})
	sameUIDs(t, "since ever", got, err, old, fresh)

	summaries, err := c.Summaries(bg, []uint32{old, fresh})
	if err != nil || len(summaries) != 2 {
		t.Fatalf("summaries %+v, %v", summaries, err)
	}
	sum := summaries[1]
	if sum.UID != fresh || !slices.Equal(sum.Flags, []string{`\Seen`}) || !bytes.Contains(sum.Headers, []byte("Subject: new")) ||
		len(sum.PartialText) != 4096 || sum.Size != len(newMessage) || !sum.InternalDate.Equal(time.Unix(1_793_959_200, 0)) {
		t.Fatalf("summary %+v", sum)
	}
	body, err := c.Body(bg, old)
	if err != nil || !bytes.Equal(body, oldMessage) {
		t.Fatalf("body %q, %v", body, err)
	}
	if none, err := c.Summaries(bg, nil); err != nil || len(none) != 0 {
		t.Fatalf("none: %v, %v", none, err)
	}
	if _, err := c.Body(bg, 99); kindOf(err) != KindNo {
		t.Fatalf("a missing body: %v", err)
	}
}

// A message's size is the server's RFC822.SIZE, asked alone, without its body; a server that gives
// none says nothing of it, and a message not there is ErrMessageGone.
func TestSizeIsTheMessagesOwn(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	big := mail("big", recent, strings.Repeat("abcdefgh", 1000))
	uid := s.Deliver(big, "INBOX")
	c := inbox(t, s)
	if n, ok, err := c.Size(bg, uid); err != nil || !ok || n != len(big) {
		t.Fatalf("size %d %v, %v; want %d", n, ok, err, len(big))
	}
	if _, _, err := c.Size(bg, 99); !errors.Is(err, ErrMessageGone) {
		t.Fatalf("a missing message's size: %v", err)
	}
	s.OmitSizes()
	if _, ok, err := c.Size(bg, uid); err != nil || ok {
		t.Fatalf("a server giving no size: %v %v", ok, err)
	}
}

// A body is read in ranges: each range its bytes from offset, short at the end, empty past it.
func TestABodyIsReadInRanges(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	whole := mail("ranges", recent, strings.Repeat("abcdefgh", 100))
	uid := s.Deliver(whole, "INBOX")
	c := inbox(t, s)
	var got []byte
	for offset := 0; offset <= len(whole); offset += 300 {
		part, all, err := c.BodyRange(bg, uid, offset, 300)
		if err != nil || all {
			t.Fatalf("range at %d: %v %v", offset, all, err)
		}
		if want := whole[offset:min(len(whole), offset+300)]; !bytes.Equal(part, want) {
			t.Fatalf("range at %d: %d bytes, want %d", offset, len(part), len(want))
		}
		got = append(got, part...)
	}
	if !bytes.Equal(got, whole) {
		t.Fatal("the ranges are not the body")
	}
	if _, _, err := c.BodyRange(bg, 99, 0, 300); !errors.Is(err, ErrMessageGone) {
		t.Fatalf("a missing message's range: %v", err)
	}
}

// A server that answers the whole message for a range says so; one that answers a range from
// another place than asked is refused for that message.
func TestARangeTheServerDoesNotKeepToIsToldApart(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	whole := mail("ranges", recent, strings.Repeat("abcdefgh", 100))
	uid := s.Deliver(whole, "INBOX")
	c := inbox(t, s)
	s.IgnoreRanges()
	if part, all, err := c.BodyRange(bg, uid, 0, 300); err != nil || !all || !bytes.Equal(part, whole) {
		t.Fatalf("the whole for a first range: %d bytes, %v %v", len(part), all, err)
	}
	if _, _, err := c.BodyRange(bg, uid, 300, 300); !errors.Is(err, ErrNo) {
		t.Fatalf("the whole for a later range: %v", err)
	}
	s2 := imapserver.Start(t, imapserver.Options{})
	uid = s2.Deliver(whole, "INBOX")
	c = inbox(t, s2)
	s2.AnswerRangesFromTheStart()
	if _, _, err := c.BodyRange(bg, uid, 300, 300); !errors.Is(err, ErrNo) {
		t.Fatalf("a range from another place: %v", err)
	}
}

func TestSetsClearsAndReadsFlags(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	uid := s.Deliver(message("flag me"), "INBOX")
	other := s.Deliver(message("leave me"), "INBOX", "$Label1")
	c := inbox(t, s)
	if err := c.SetFlags(bg, []string{`\Seen`, `\Flagged`, "not a flag", ""}, []uint32{uid}, true); err != nil {
		t.Fatal(err)
	}
	if f := s.Messages("INBOX")[0].Flags; !slices.Equal(f, []string{`\Flagged`, `\Seen`}) {
		t.Fatalf("flags %v", f)
	}
	if err := c.SetFlags(bg, []string{`\Flagged`}, []uint32{uid}, false); err != nil {
		t.Fatal(err)
	}
	if f := s.Messages("INBOX")[0].Flags; !slices.Equal(f, []string{`\Seen`}) {
		t.Fatalf("flags %v", f)
	}
	flags, err := c.Flags(bg, []uint32{uid, other})
	if err != nil || len(flags) != 2 || !slices.Equal(flags[uid], []string{`\Seen`}) || !slices.Equal(flags[other], []string{"$Label1"}) {
		t.Fatalf("flags %v, %v", flags, err)
	}
	if none, err := c.Flags(bg, nil); err != nil || len(none) != 0 {
		t.Fatalf("none: %v, %v", none, err)
	}
}

func TestMovesWithAndWithoutMoveExtension(t *testing.T) {
	for _, offersMove := range []bool{true, false} {
		s := imapserver.Start(t, imapserver.Options{NoMove: !offersMove})
		s.AddFolder("Archive", `\Archive`)
		s.Deliver(message("already archived"), "Archive")
		keep := s.Deliver(message("keep"), "INBOX")
		first := s.Deliver(message("move 1"), "INBOX")
		second := s.Deliver(message("move 2"), "INBOX")
		c := inbox(t, s)
		if c.Capabilities()["MOVE"] != offersMove {
			t.Fatalf("MOVE %v: %v", offersMove, c.Capabilities())
		}
		moved, err := c.Move(bg, []uint32{first, second}, "Archive")
		if err != nil || !maps.Equal(moved, map[uint32]uint32{first: 2, second: 3}) {
			t.Fatalf("MOVE %v: moved %v, %v", offersMove, moved, err)
		}
		if got := uidsOf(s.Messages("INBOX")); !slices.Equal(got, []uint32{keep}) {
			t.Fatalf("MOVE %v: inbox %v", offersMove, got)
		}
		archived := s.Messages("Archive")
		if len(archived) != 3 || !bytes.Equal(archived[2].Data, message("move 2")) {
			t.Fatalf("MOVE %v: archive %+v", offersMove, archived)
		}
		for _, m := range archived {
			if slices.Contains(m.Flags, `\Deleted`) {
				t.Fatalf("MOVE %v: %+v deleted", offersMove, m)
			}
		}
		if _, err := c.Move(bg, []uint32{keep}, "Nowhere"); !is(err, KindFolderMissing, "Nowhere") {
			t.Fatalf("MOVE %v: nowhere: %v", offersMove, err)
		}
	}
}

func TestMovesByCopyWithoutUIDPlusLeavingOriginalsDeleted(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{NoMove: true, NoUIDPlus: true})
	s.AddFolder("Archive", `\Archive`)
	keep := s.Deliver(message("keep"), "INBOX")
	gone := s.Deliver(message("move"), "INBOX")
	c := inbox(t, s)
	if moved, err := c.Move(bg, []uint32{gone}, "Archive"); err != nil || len(moved) != 0 {
		t.Fatalf("moved %v, %v", moved, err)
	}
	in := s.Messages("INBOX")
	if !slices.Equal(uidsOf(in), []uint32{keep, gone}) || !slices.Contains(in[1].Flags, `\Deleted`) {
		t.Fatalf("inbox %+v", in)
	}
	if n := len(s.Messages("Archive")); n != 1 {
		t.Fatalf("%d archived", n)
	}
}

func TestExpungesOnlyTheNamedMessages(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	first := s.Deliver(message("one"), "INBOX", `\Deleted`)
	second := s.Deliver(message("two"), "INBOX", `\Deleted`)
	c := inbox(t, s)
	if err := c.Expunge(bg, []uint32{first}); err != nil {
		t.Fatal(err)
	}
	if got := uidsOf(s.Messages("INBOX")); !slices.Equal(got, []uint32{second}) {
		t.Fatalf("inbox %v", got)
	}
}

func TestExpungeNeedsUIDPlus(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{NoUIDPlus: true})
	uid := s.Deliver(message("one"), "INBOX", `\Deleted`)
	c := inbox(t, s)
	if err := c.Expunge(bg, []uint32{uid}); kindOf(err) != KindExtensionMissing {
		t.Fatalf("got %v", err)
	}
	if n := len(s.Messages("INBOX")); n != 1 {
		t.Fatalf("%d left", n)
	}
}

// Without UIDPLUS, ExpungeAlone expunges only while the named messages are the only ones marked
// \Deleted, and takes nothing else.
func TestExpungeAloneWithoutUIDPlus(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{NoUIDPlus: true})
	first := s.Deliver(message("one"), "INBOX", `\Deleted`)
	c := inbox(t, s)
	if alone, err := c.ExpungeAlone(bg, []uint32{first}); err != nil || !alone || len(s.Messages("INBOX")) != 0 {
		t.Fatalf("alone %v, %v, %d left", alone, err, len(s.Messages("INBOX")))
	}
	mine := s.Deliver(message("mine"), "INBOX", `\Deleted`)
	theirs := s.Deliver(message("theirs"), "INBOX", `\Deleted`)
	if alone, err := c.ExpungeAlone(bg, []uint32{mine}); err != nil || alone {
		t.Fatalf("alone %v, %v", alone, err)
	}
	if got := uidsOf(s.Messages("INBOX")); !slices.Equal(got, []uint32{mine, theirs}) {
		t.Fatalf("inbox %v", got)
	}
}

func TestAppendsToDrafts(t *testing.T) {
	for _, offersUIDPlus := range []bool{true, false} {
		s := imapserver.Start(t, imapserver.Options{NoUIDPlus: !offersUIDPlus})
		s.AddFolder("Drafts", `\Drafts`)
		c := signedIn(t, s)
		draft := message("draft with åäö")
		uid, ok, err := c.Append(bg, draft, "Drafts", []string{`\Draft`, `\Seen`})
		if err != nil || ok != offersUIDPlus || (ok && uid != 1) {
			t.Fatalf("UIDPLUS %v: %d %v %v", offersUIDPlus, uid, ok, err)
		}
		stored := s.Messages("Drafts")
		if len(stored) != 1 || !bytes.Equal(stored[0].Data, draft) || !slices.Equal(stored[0].Flags, []string{`\Draft`, `\Seen`}) {
			t.Fatalf("UIDPLUS %v: stored %+v", offersUIDPlus, stored)
		}
		if _, _, err := c.Append(bg, draft, "Nowhere", nil); !is(err, KindFolderMissing, "Nowhere") {
			t.Fatalf("UIDPLUS %v: nowhere: %v", offersUIDPlus, err)
		}
	}
}

func TestAppendHookSeesInboxAppend(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	var mu sync.Mutex
	var seen []string
	s.OnAppend(func(path string, data []byte) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, path+":"+string(data))
	})
	c := signedIn(t, s)
	if _, _, err := c.Append(bg, []byte("Subject: hi\r\n\r\nx\r\n"), "INBOX", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(seen, []string{"INBOX:Subject: hi\r\n\r\nx\r\n"}) {
		t.Fatalf("seen %q", seen)
	}
}

func TestAMessageOverTheLimitIsNotAppended(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	c := signedIn(t, s)
	big := make([]byte, mime.DefaultLimits().MessageBytes+1)
	if _, _, err := c.Append(bg, big, "INBOX", nil); kindOf(err) != KindNo {
		t.Fatalf("got %v", err)
	}
	if countServed(s, "APPEND") != 0 {
		t.Fatal("sent")
	}
}

func TestSearchesByPersonAndAge(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	m := func(from, to, cc, date string) []byte {
		return []byte("From: " + from + "\r\nTo: " + to + "\r\nCc: " + cc + "\r\nSubject: x\r\nDate: " + date + "\r\n\r\nHello\r\n")
	}
	nobody := "nobody@example.org"
	fromBo := s.Deliver(m("bo@example.org", "jk@example.org", nobody, recent), "INBOX", `\Seen`)
	toBo := s.Deliver(m("jk@example.org", "bo@example.org", nobody, recent), "INBOX")
	ccBo := s.Deliver(m("jk@example.org", "x@example.org", "bo@example.org", recent), "INBOX", `\Flagged`)
	oldFromBo := s.Deliver(m("bo@example.org", "jk@example.org", nobody, "Mon, 06 Jan 2020 10:00:00 +0000"), "INBOX")
	c := inbox(t, s)
	before := utc(2026, 1, 1)
	yes, no := true, false
	for _, q := range []struct {
		what string
		s    Search
		want []uint32
	}{
		{"from", Search{From: []string{"bo@example.org"}}, []uint32{fromBo, oldFromBo}},
		{"to", Search{To: "bo@example.org"}, []uint32{toBo}},
		{"cc", Search{Cc: "bo@example.org"}, []uint32{ccBo}},
		{"from before", Search{From: []string{"bo@example.org"}, Before: &before}, []uint32{oldFromBo}},
		{"text and from", Search{Text: []string{"hello"}, From: []string{"bo@example.org\r\n"}}, []uint32{fromBo, oldFromBo}},
		{"every text", Search{Text: []string{"hello", "nowhere"}}, nil},
		{"subject", Search{Subject: []string{"x"}, Since: &before}, []uint32{fromBo, toBo, ccBo}},
		{"subject is not the text", Search{Subject: []string{"hello"}}, nil},
		{"unseen", Search{Seen: &no, From: []string{"bo@example.org"}}, []uint32{oldFromBo}},
		{"flagged", Search{Flagged: &yes}, []uint32{ccBo}},
		{"no criteria asks nothing", Search{}, nil},
	} {
		got, err := c.Search(bg, q.s)
		sameUIDs(t, q.what, got, err, q.want...)
	}
}

func TestFindsMessagesByMessageID(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	withID := func(id, subject string) []byte {
		return []byte("From: bo@example.org\r\nMessage-ID: <" + id + ">\r\nSubject: " + subject + "\r\n\r\nNames <b@example.org>\r\n")
	}
	s.Deliver(withID("a@example.org", "first"), "INBOX")
	wanted := s.Deliver(withID("b@example.org", "second"), "INBOX")
	c := inbox(t, s)
	for _, id := range []string{"b@example.org", "<b@example.org>"} {
		got, err := c.UIDsWithMessageID(bg, id)
		sameUIDs(t, id, got, err, wanted)
	}
	for _, id := range []string{"c@example.org", "\r\n"} {
		got, err := c.UIDsWithMessageID(bg, id)
		sameUIDs(t, id, got, err)
	}
}

// SEARCH HEADER matches a substring: a Message-ID inside another is not taken for it.
func TestAMessageIDInsideAnotherIsNotAMatch(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	withID := func(id string) []byte {
		return []byte("From: bo@example.org\r\nMessage-ID: <" + id + ">\r\nSubject: x\r\n\r\nx\r\n")
	}
	s.Deliver(withID("5123@example.org"), "INBOX")
	wanted := s.Deliver(withID("123@example.org"), "INBOX")
	s.Deliver(withID("123@example.org.uk"), "INBOX")
	c := inbox(t, s)
	got, err := c.UIDsWithMessageID(bg, "<123@example.org>")
	sameUIDs(t, "123", got, err, wanted)
}

// The calls waiting for the turn are counted, in line behind the one that has it, and leave the
// count as they get it.
func TestTheCallsWaitingForTheTurnAreCounted(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	uid := s.Deliver([]byte("Subject: Hi\r\n\r\nHello\r\n"), "INBOX")
	c := inbox(t, s)
	s.HoldFetches()
	errs := make(chan error, 3)
	go func() {
		_, err := c.Body(bg, uid)
		errs <- err
	}()
	wait.Until(t, "the FETCH to be held at the server", func() bool { return s.Held() == 1 })
	for range 2 {
		go func() {
			_, err := c.ListFolders(bg)
			errs <- err
		}()
	}
	wait.Until(t, "two calls to wait for the turn", func() bool { return c.waitingForTurn() == 2 })
	s.ReleaseFetches()
	for range 3 {
		if err := wait.Recv(t, "the calls to end", errs); err != nil {
			t.Fatal(err)
		}
	}
	if n := c.waitingForTurn(); n != 0 {
		t.Fatalf("%d still counted as waiting", n)
	}
}

func TestACommandCancelledWhileWaitingForItsTurnSendsNothing(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	uid := s.Deliver([]byte("Subject: Hi\r\n\r\nHello\r\n"), "INBOX")
	c := inbox(t, s)
	s.HoldFetches()
	var slowDone atomic.Bool
	slow := make(chan error, 1)
	go func() {
		_, err := c.Body(bg, uid)
		slowDone.Store(true)
		slow <- err
	}()
	wait.Until(t, "the FETCH to be held at the server", func() bool { return s.Held() == 1 })
	ctx, cancel := context.WithCancel(bg)
	waiting := make(chan error, 1)
	go func() {
		_, err := c.ListFolders(ctx)
		waiting <- err
	}()
	wait.Until(t, "the LIST to wait for its turn", func() bool { return c.waitingForTurn() == 1 })
	cancel()
	if err := wait.Recv(t, "the cancelled LIST to end", waiting); kindOf(err) != KindCancelled {
		t.Fatalf("got %v", err)
	}
	// Ended while the command ahead of it still ran, not once it was done.
	if slowDone.Load() {
		t.Fatal("the LIST ended only once the FETCH ahead of it was done")
	}
	s.ReleaseFetches()
	if err := wait.Recv(t, "the FETCH to end", slow); err != nil {
		t.Fatal(err)
	}
	if countServed(s, "LIST") != 0 {
		t.Fatal("the cancelled LIST was sent")
	}
	if st, err := c.Select(bg, "INBOX"); err != nil || st.Exists != 1 {
		t.Fatalf("select %+v, %v", st, err)
	}
}

// A logout whose context has ended waits for its turn all the same, keeping its place in line:
// the command ahead of it finishes, and the one behind it finds the connection closed.
func TestALogoutCancelledWhileWaitingForItsTurnLetsTheCommandFinish(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	uid := s.Deliver([]byte("Subject: Hi\r\n\r\nHello\r\n"), "INBOX")
	c := inbox(t, s)
	s.HoldFetches()
	type result struct {
		body []byte
		err  error
	}
	slow := make(chan result, 1)
	go func() {
		b, err := c.Body(bg, uid)
		slow <- result{b, err}
	}()
	wait.Until(t, "the FETCH to be held at the server", func() bool { return s.Held() == 1 })
	ctx, cancel := context.WithCancel(bg)
	cancel()
	loggedOut := make(chan struct{})
	go func() {
		c.Logout(ctx)
		close(loggedOut)
	}()
	wait.Until(t, "the LOGOUT to wait for its turn", func() bool { return c.waitingForTurn() == 1 })
	// Next in line after the logout: it must not get a turn while the fetch has it.
	after := make(chan error, 1)
	go func() {
		_, err := c.ListFolders(bg)
		after <- err
	}()
	wait.Until(t, "the LIST to wait behind the LOGOUT", func() bool { return c.waitingForTurn() == 2 })
	s.ReleaseFetches()
	if r := wait.Recv(t, "the FETCH to end", slow); r.err != nil || !bytes.Contains(r.body, []byte("Hello")) {
		t.Fatalf("body %q, %v", r.body, r.err)
	}
	wait.Recv(t, "the LOGOUT to end", loggedOut)
	if err := wait.Recv(t, "the LIST to end", after); !isClosed(err) {
		t.Fatalf("after: %v", err)
	}
}

func TestALiteralOverTheMessageLimitIsRefused(t *testing.T) {
	limit := mime.DefaultLimits().MessageBytes
	e := scripted(t, []string{"* OK [CAPABILITY IMAP4rev1] Ready"}, func(tag, line string) []string {
		if strings.Contains(line, "UID FETCH") {
			// The claim alone: the bytes never come, and must never be waited for.
			return []string{"* 1 FETCH (UID 1 BODY[] {" + strconv.Itoa(limit+1) + "}"}
		}
		return []string{tag + " OK done"}
	})
	// The read timeouts outlast the test's wait: a client waiting for the bytes never returns.
	c := scriptedClient(t, e, quick())
	var err error
	wait.Returns(t, "the FETCH of a literal over the limit", func() { _, err = c.Body(bg, 1) })
	if kindOf(err) != KindProtocolViolation {
		t.Fatalf("got %v", err)
	}
	if _, err := c.ListFolders(bg); !isClosed(err) {
		t.Fatalf("after: %v", err)
	}
}

func TestASplitUIDSetCoversEveryUID(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Archive", `\Archive`)
	s.KeepDovecotLimits(0, 0)
	for i := range 20_000 {
		s.Deliver([]byte("Subject: "+strconv.Itoa(i)+"\r\n\r\nx\r\n"), "INBOX")
	}
	var scattered []uint32
	for uid := uint32(2); uid <= 20_000; uid += 2 {
		scattered = append(scattered, uid)
	}
	c := inbox(t, s)
	moved, err := c.Move(bg, scattered, "Archive")
	if err != nil || len(moved) != len(scattered) {
		t.Fatalf("moved %d, %v", len(moved), err)
	}
	for _, uid := range scattered {
		if _, ok := moved[uid]; !ok {
			t.Fatalf("%d not moved", uid)
		}
	}
	if n := len(s.Messages("Archive")); n != len(scattered) {
		t.Fatalf("%d archived", n)
	}
	for _, uid := range uidsOf(s.Messages("INBOX")) {
		if uid%2 == 0 {
			t.Fatalf("%d left in the inbox", uid)
		}
	}
}

func TestUIDSetTextJoinsRuns(t *testing.T) {
	for _, c := range []struct {
		uids []uint32
		want string
	}{
		{[]uint32{1, 2, 3, 7}, "1:3,7"},
		{[]uint32{5}, "5"},
		{[]uint32{4294967294, 4294967295}, "4294967294:4294967295"},
		{nil, ""},
	} {
		if got := uidSetText(c.uids); got != c.want {
			t.Fatalf("%v: %q", c.uids, got)
		}
	}
	if got := chunks([]uint32{3, 1, 3, 2, 9}, 2); len(got) != 2 || !slices.Equal(got[0], []uint32{1, 2}) || !slices.Equal(got[1], []uint32{3, 9}) {
		t.Fatalf("chunks %v", got)
	}
}

func TestUIDSetOfCopyUIDIsBounded(t *testing.T) {
	if got, ok := uidSet("4:6,9"); !ok || !slices.Equal(got, []uint32{4, 5, 6, 9}) {
		t.Fatalf("got %v", got)
	}
	for _, bad := range []string{"1:20000", "a", "1::2", "4294967296", ""} {
		if got, ok := uidSet(bad); ok && len(got) > 0 {
			t.Fatalf("%q: %v", bad, got)
		}
	}
}

// A range a server answers NIL for is ErrRangeNil.
func TestARangeAnsweredNilIsToldApart(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	whole := mail("ranges", recent, "short")
	uid := s.Deliver(whole, "INBOX")
	c := inbox(t, s)
	s.NilFromTheEnd(0)
	if _, _, err := c.BodyRange(bg, uid, len(whole), 300); !errors.Is(err, ErrRangeNil) {
		t.Fatalf("NIL past the end: %v", err)
	}
}
