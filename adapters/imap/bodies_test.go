// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
)

// Bodies of a set come in one FETCH, each handed over as it arrives, in the server's order and
// byte for byte.
func TestFetchBodiesStreamsEach(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	var uids []uint32
	var sent [][]byte
	for i := range 5 {
		raw := mail("body "+string(rune('a'+i)), recent, strings.Repeat("line\r\n", 10*(i+1)))
		uids = append(uids, s.Deliver(raw, "INBOX"))
		sent = append(sent, raw)
	}
	c := inbox(t, s)
	s.ForgetServedCommands()
	var got []uint32
	err := c.FetchBodies(bg, uids, func(uid uint32, raw []byte) error {
		i := slices.Index(uids, uid)
		if i < 0 || !bytes.Equal(raw, sent[i]) {
			t.Errorf("uid %d: %q", uid, raw)
		}
		got = append(got, uid)
		return nil
	})
	if err != nil || !slices.Equal(got, uids) {
		t.Fatalf("handed %v, %v; want %v", got, err, uids)
	}
	fetches := 0
	for _, cmd := range s.ServedCommands() {
		if strings.Contains(strings.ToUpper(cmd), "FETCH") {
			fetches++
		}
	}
	if fetches != 1 {
		t.Errorf("%d FETCH commands for one set", fetches)
	}
}

// A failure of the caller's stops the handing over and is returned; the connection still serves
// the next command.
func TestFetchBodiesStopsOnEachError(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	var uids []uint32
	for i := range 4 {
		uids = append(uids, s.Deliver(message("m"+string(rune('a'+i))), "INBOX"))
	}
	c := inbox(t, s)
	stop := errors.New("full")
	calls := 0
	err := c.FetchBodies(bg, uids, func(uint32, []byte) error {
		calls++
		if calls == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || calls != 2 {
		t.Fatalf("err %v after %d calls", err, calls)
	}
	if b, err := c.Body(bg, uids[3]); err != nil || len(b) == 0 {
		t.Errorf("the connection after: %q %v", b, err)
	}
}

// A small message whose text came whole with its list facts is held whole from them: only when
// the text came back shorter than asked and header and text add up to the size the server gave.
func TestSummaryWholeOnlyWhenShortAndSized(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	small := message("small")
	exactly := mail("exactly", recent, strings.Repeat("x", sampleBytes-2))
	smallUID, exactUID := s.Deliver(small, "INBOX"), s.Deliver(exactly, "INBOX")
	c := inbox(t, s)
	got, err := c.Summaries(bg, []uint32{smallUID, exactUID})
	if err != nil || len(got) != 2 {
		t.Fatalf("summaries %v %v", got, err)
	}
	if !bytes.Equal(got[0].Whole, small) {
		t.Errorf("a small message whole: %q", got[0].Whole)
	}
	if got[1].Whole != nil {
		t.Errorf("text of exactly the sample's size held whole (%d bytes)", len(got[1].Whole))
	}
	// A server that gives a larger size than the bytes it sends: the message is not held cut short.
	s.ReportSizesAs(len(small) + 100)
	got, err = c.Summaries(bg, []uint32{smallUID})
	if err != nil || len(got) != 1 || got[0].Whole != nil {
		t.Errorf("a message whose size does not add up held whole: %v %v", got, err)
	}
}

const structureMessage = "From: bo@example.org\r\nTo: jk@example.org\r\nSubject: minutes\r\nMIME-Version: 1.0\r\n" +
	"Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nThe minutes.\r\n" +
	"--b\r\nContent-Type: application/pdf; name=minutes.pdf\r\nContent-Disposition: attachment; filename=minutes.pdf\r\n" +
	"Content-Transfer-Encoding: base64\r\n\r\nJVBERi0xLjQK\r\n--b--\r\n"

const encryptedMessage = "From: bo@example.org\r\nTo: jk@example.org\r\nSubject: ...\r\nMIME-Version: 1.0\r\n" +
	"Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=e\r\n\r\n" +
	"--e\r\nContent-Type: application/pgp-encrypted\r\n\r\nVersion: 1\r\n" +
	"--e\r\nContent-Type: application/octet-stream; name=encrypted.asc\r\n\r\n-----BEGIN PGP MESSAGE-----\r\nx\r\n-----END PGP MESSAGE-----\r\n--e--\r\n"

// A message's structure names each part by section: its type, name, encoding and size, and
// whether it is protected (what is encrypted or signed is read only by opening it whole).
func TestStructureReadsAttachmentsAndProtection(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	plain := s.Deliver([]byte(structureMessage), "INBOX")
	encrypted := s.Deliver([]byte(encryptedMessage), "INBOX")
	c := inbox(t, s)
	got, err := c.Summaries(bg, []uint32{plain, encrypted})
	if err != nil || len(got) != 2 {
		t.Fatalf("summaries %v %v", got, err)
	}
	i := slices.IndexFunc(got[0].Structure, func(p StructurePart) bool { return p.Section == "2" })
	if i < 0 {
		t.Fatalf("no part 2 in %+v", got[0].Structure)
	}
	pdf := got[0].Structure[i]
	if pdf.Type != "application" || pdf.Subtype != "pdf" || pdf.Name != "minutes.pdf" || pdf.Disposition != "attachment" ||
		!strings.EqualFold(pdf.Encoding, "base64") || pdf.Size <= 0 || pdf.Protected {
		t.Errorf("the PDF %+v", pdf)
	}
	if !slices.ContainsFunc(got[1].Structure, func(p StructurePart) bool { return p.Protected }) {
		t.Errorf("an encrypted message's structure %+v", got[1].Structure)
	}
	if slices.ContainsFunc(got[0].Structure, func(p StructurePart) bool { return p.Protected }) {
		t.Errorf("a plain message marked protected %+v", got[0].Structure)
	}
}

// Every keyword a message carries comes with its list facts; the system flags are not keywords.
func TestKeywordsFromFlags(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	uid := s.Deliver(message("flagged"), "INBOX", "$Junk", "$Phishing", `\Seen`)
	c := inbox(t, s)
	got, err := c.Summaries(bg, []uint32{uid})
	if err != nil || len(got) != 1 {
		t.Fatalf("summaries %v %v", got, err)
	}
	if k := got[0].Keywords; !slices.Equal(k, []string{"$Junk", "$Phishing"}) {
		t.Errorf("keywords %v", k)
	}
}

// Several parts and their MIME headers in one FETCH, and the structure alone, without marking the
// message read.
func TestPartsAndStructure(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	uid := s.Deliver([]byte(structureMessage), "INBOX")
	c := inbox(t, s)
	s.ForgetServedCommands()
	got, err := c.Parts(bg, uid, []string{"1.MIME", "1"})
	if err != nil || !strings.Contains(strings.ToLower(string(got["1.MIME"].Data)), "content-type: text/plain") ||
		!strings.Contains(string(got["1"].Data), "The minutes.") {
		t.Errorf("part 1 and its header %+v %v", got, err)
	}
	if n := len(s.ServedCommands()); n != 1 {
		t.Errorf("%d commands for two sections", n)
	}
	if _, err := c.Parts(bg, uid, []string{"1]\r\nA LOGOUT"}); err == nil {
		t.Error("a section that is no section was sent")
	}
	parts, err := c.Structure(bg, uid)
	if err != nil || !slices.ContainsFunc(parts, func(p StructurePart) bool { return p.Section == "2" && p.Subtype == "pdf" }) {
		t.Errorf("structure %+v %v", parts, err)
	}
	if m := s.Messages("INBOX"); slices.Contains(m[0].Flags, `\Seen`) {
		t.Error("reading parts marked the message read")
	}
}

// A set's answer is bounded by what was asked: bytes past the sizes given (and a little slack) are
// a protocol violation, and the connection is let go.
func TestFetchBodiesKeepsToWhatWasAsked(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	var uids []uint32
	for i := range 3 {
		uids = append(uids, s.Deliver(mail("big "+string(rune('a'+i)), recent, strings.Repeat("line of text\r\n", 20_000)), "INBOX"))
	}
	c := inbox(t, s)
	err := c.FetchBodiesWithin(bg, uids, 10_000, func(uint32, []byte) error { return nil })
	if kindOf(err) != KindProtocolViolation {
		t.Fatalf("an answer far past what was asked: %v", err)
	}
	if !c.Broken() {
		t.Error("the connection was kept after the violation")
	}
}

// Once the caller stops, the rest of a large set is not downloaded: the command is ended by letting
// the connection go, as nothing else stops a FETCH the server is streaming. The server holds the
// rest of the set after the first body, so a client that read on would never return.
func TestFetchBodiesStopsDownloadingTheRestOfALargeSet(t *testing.T) {
	s := imapserver.Start(t, imapserver.Options{})
	var uids []uint32
	within := 0
	for i := range 5 {
		raw := mail("big "+string(rune('a'+i)), recent, strings.Repeat("line of text\r\n", 20_000))
		uids = append(uids, s.Deliver(raw, "INBOX"))
		within += len(raw)
	}
	c := inbox(t, s)
	s.HoldFetchAfter(1)
	stop := errors.New("give way")
	var err error
	wait.Returns(t, "the FETCH the caller stopped to end", func() {
		err = c.FetchBodiesWithin(bg, uids, within, func(uint32, []byte) error { return stop })
	})
	if !errors.Is(err, stop) {
		t.Fatalf("err %v", err)
	}
	if !c.Broken() {
		t.Error("the connection was kept with the rest of the set still coming")
	}
}
