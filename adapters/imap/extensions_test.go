// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/imapserver"
)

// NOTIFY (RFC 5465), COMPRESS=DEFLATE (RFC 4978), ESEARCH (RFC 4731) and BINARY (RFC 3516), each
// used only where the server offers it.

func servedWith(s *imapserver.Server, word string) []string {
	var out []string
	for _, c := range s.ServedCommands() {
		if strings.Contains(c, word) {
			out = append(out, c)
		}
	}
	return out
}

// With ESEARCH, a search asks for its answer as ranges, and the UIDs are read from them.
func TestESearchRanges(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.OfferESearch()
	var want []uint32
	for i := range 6 {
		subject := "invoice"
		if i == 3 {
			subject = "other"
		}
		uid := s.Deliver(mail(subject, recent, "Hello"), "INBOX")
		if subject == "invoice" {
			want = append(want, uid)
		}
	}
	c := inbox(t, s)
	s.ForgetServedCommands()
	got, err := c.Search(bg, Search{Subject: []string{"invoice"}})
	sameUIDs(t, "ranges", got, err, want...)
	if asked := servedWith(s, "RETURN (ALL)"); len(asked) != 1 {
		t.Errorf("not asked for ranges: %v", s.ServedCommands())
	}
	got, err = c.Search(bg, Search{Subject: []string{"nothing like it"}})
	sameUIDs(t, "none", got, err)
}

// Without ESEARCH, a search is the plain UID SEARCH it always was.
func TestSearchWithoutESearchIsUnchanged(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	uid := s.Deliver(mail("invoice", recent, "Hello"), "INBOX")
	c := inbox(t, s)
	s.ForgetServedCommands()
	got, err := c.Search(bg, Search{Subject: []string{"invoice"}})
	sameUIDs(t, "plain", got, err, uid)
	if asked := servedWith(s, "RETURN"); len(asked) != 0 {
		t.Errorf("ESEARCH asked of a server without it: %v", asked)
	}
	if served := s.ServedCommands(); len(served) != 1 || !strings.Contains(served[0], `UID SEARCH SUBJECT "INVOICE"`) {
		t.Errorf("served %v", served)
	}
}

// With BINARY, a part comes decoded and is marked so; its MIME header comes as sent.
func TestBinaryPartMarkedDecoded(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.OfferBinary()
	uid := s.Deliver([]byte(structureMessage), "INBOX")
	c := inbox(t, s)
	s.ForgetServedCommands()
	got, err := c.Parts(bg, uid, []string{"2.MIME", "2"})
	if err != nil {
		t.Fatal(err)
	}
	if p := got["2"]; !p.Decoded || string(p.Data) != "%PDF-1.4\n" {
		t.Errorf("part 2 %+v", p)
	}
	if p := got["2.MIME"]; p.Decoded || !strings.Contains(strings.ToLower(string(p.Data)), "content-transfer-encoding: base64") {
		t.Errorf("part 2's header %+v", p)
	}
	if asked := servedWith(s, "BINARY.PEEK[2]"); len(asked) != 1 {
		t.Errorf("not asked by BINARY: %v", s.ServedCommands())
	}
	if m := s.Messages("INBOX"); slices.Contains(m[0].Flags, `\Seen`) {
		t.Error("reading a part marked the message read")
	}
}

// A part BINARY cannot decode (the server answers UNKNOWN-CTE) comes as sent, not marked.
func TestBinaryUnknownEncodingComesAsSent(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.OfferBinary()
	raw := strings.Replace(structureMessage, "Content-Transfer-Encoding: base64", "Content-Transfer-Encoding: x-unknown", 1)
	uid := s.Deliver([]byte(raw), "INBOX")
	c := inbox(t, s)
	got, err := c.Parts(bg, uid, []string{"2.MIME", "2"})
	if err != nil {
		t.Fatal(err)
	}
	if p := got["2"]; p.Decoded || !strings.Contains(string(p.Data), "JVBERi0xLjQK") {
		t.Errorf("part 2 %+v", p)
	}
}

// Without BINARY, parts come as sent by BODY.PEEK, none marked decoded.
func TestPartsWithoutBinaryAreAsSent(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	uid := s.Deliver([]byte(structureMessage), "INBOX")
	c := inbox(t, s)
	s.ForgetServedCommands()
	got, err := c.Parts(bg, uid, []string{"1.MIME", "1", "2"})
	if err != nil {
		t.Fatal(err)
	}
	if p := got["2"]; p.Decoded || !strings.Contains(string(p.Data), "JVBERi0xLjQK") {
		t.Errorf("part 2 %+v", p)
	}
	if p := got["1"]; p.Decoded || !strings.Contains(string(p.Data), "The minutes.") {
		t.Errorf("part 1 %+v", p)
	}
	if asked := servedWith(s, "BINARY"); len(asked) != 0 {
		t.Errorf("BINARY asked of a server without it: %v", asked)
	}
	if served := s.ServedCommands(); len(served) != 1 || !strings.Contains(served[0], "(UID BODY.PEEK[1.MIME] BODY.PEEK[1] BODY.PEEK[2])") {
		t.Errorf("served %v", served)
	}
}

// COMPRESS=DEFLATE: once negotiated, everything after goes compressed both ways, and works.
func TestCompressNegotiated(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.OfferCompress()
	raw := mail("compressed", recent, strings.Repeat("The same line again and again.\r\n", 2000))
	uid := s.Deliver(raw, "INBOX")
	c := signedIn(t, s)
	if err := c.Compress(bg); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Select(bg, "INBOX"); err != nil {
		t.Fatal(err)
	}
	body, err := c.Body(bg, uid)
	if err != nil || !bytes.Equal(body, raw) {
		t.Fatalf("the body through the compressed stream: %d bytes, %v", len(body), err)
	}
	in, out := s.CompressedBytes()
	if in == 0 || out == 0 || out >= len(raw) {
		t.Errorf("compressed bytes: from the client %d, to it %d (the body is %d)", in, out, len(raw))
	}
}

// Without COMPRESS=DEFLATE offered, Compress refuses and sends nothing.
func TestCompressNotOfferedSendsNothing(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	c := signedIn(t, s)
	s.ForgetServedCommands()
	if err := c.Compress(bg); kindOf(err) != KindNo {
		t.Errorf("got %v", err)
	}
	if served := s.ServedCommands(); len(served) != 0 {
		t.Errorf("served %v", served)
	}
	if _, err := c.Select(bg, "INBOX"); err != nil {
		t.Fatal(err)
	}
}

// NOTIFY: the server tells the status of other folders at once, and their new mail while the
// connection idles in the selected one.
func TestNotifyTellsOtherFolders(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.OfferNotify()
	s.AddFolder("Family", "")
	s.AddFolder("Work", "")
	s.Deliver(message("one"), "Family")
	c := inbox(t, s)
	if err := c.Notify(bg, []string{"Family", "Work"}); err != nil {
		t.Fatal(err)
	}
	told := c.Notified()
	if f, ok := told["Family"]; !ok || !f.HasMessages || f.Messages != 1 || !f.HasUIDNext || f.UIDNext != 2 {
		t.Errorf("Family %+v", told)
	}
	if w, ok := told["Work"]; !ok || w.Messages != 0 || w.UIDNext != 1 {
		t.Errorf("Work %+v", told)
	}
	if len(c.Notified()) != 0 {
		t.Error("what was told is told twice")
	}
	go func() {
		s.WaitUntilIdling()
		s.Deliver(message("two"), "Work")
	}()
	changed, err := c.Idle(bg, 10*time.Second)
	if err != nil || !changed {
		t.Fatalf("the IDLE: %v %v", changed, err)
	}
	if w, ok := c.Notified()["Work"]; !ok || w.UIDNext != 2 || w.Messages != 1 {
		t.Errorf("Work after the delivery %+v", w)
	}
	if err := c.Notify(bg, nil); err != nil {
		t.Fatal(err)
	}
	if asked := servedWith(s, "NOTIFY NONE"); len(asked) != 1 {
		t.Errorf("not ended: %v", s.ServedCommands())
	}
}

// Without NOTIFY offered, Notify refuses and sends nothing; IDLE is as it always was.
func TestNotifyNotOfferedSendsNothing(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.AddFolder("Family", "")
	c := inbox(t, s)
	s.ForgetServedCommands()
	if err := c.Notify(bg, []string{"Family"}); kindOf(err) != KindNo {
		t.Errorf("got %v", err)
	}
	if served := s.ServedCommands(); len(served) != 0 {
		t.Errorf("served %v", served)
	}
}

// A folder name that cannot be quoted in a NOTIFY list is never sent.
func TestNotifyRefusesAPathItCannotQuote(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	s.OfferNotify()
	c := inbox(t, s)
	s.ForgetServedCommands()
	for _, bad := range []string{"", "Fam\r\nA LOGOUT", "Fämily"} {
		if err := c.Notify(bg, []string{bad}); err == nil {
			t.Errorf("%q sent", bad)
		}
	}
	if served := s.ServedCommands(); len(served) != 0 {
		t.Errorf("served %v", served)
	}
}
