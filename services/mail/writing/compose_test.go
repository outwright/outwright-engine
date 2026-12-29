// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// ComposeModelTests.replyQuotesAndPrefixesSv
func TestReplyQuotesAndPrefixesSv(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "Anna Andersson")
	original := b.add(anna, textMail(t, "Möte", "Ses i morgon klockan tio."), true)
	d := compose(t, b, Request{Kind: KindReply, From: original, Locale: "sv"})
	if d.Subject != "Sv: Möte" {
		t.Errorf("subject %q", d.Subject)
	}
	if got := modelEmails(d.To); !slices.Equal(got, []string{"bo@example.org"}) {
		t.Errorf("to %v", got)
	}
	text := parsed(t, d).TextBody
	sig, quote := strings.Index(text, "Anna Andersson"), strings.Index(text, "Ses i morgon klockan tio.")
	if sig < 0 || quote < 0 || sig > quote {
		t.Errorf("the signature is not above the quote: %q", text)
	}

	again := b.add(anna, textMail(t, "Sv: Möte", "Bra."), true)
	if d := compose(t, b, Request{Kind: KindReply, From: again, Locale: "sv-SE"}); d.Subject != "Sv: Möte" {
		t.Errorf("prefixes piled on: %q", d.Subject)
	}
	if d := compose(t, b, Request{Kind: KindReply, From: original, Locale: "en-GB"}); d.Subject != "Re: Möte" {
		t.Errorf("english subject %q", d.Subject)
	}
}

// The subject prefix is not piled on, whatever prefix the original carried.
func TestPrefixesAreNotPiledOn(t *testing.T) {
	cases := map[string]string{
		"Möte":                "Re: Möte",
		"Re: Sv: AW: Möte":    "Re: Möte",
		"  fwd:VB: Möte":      "Re: Möte",
		"Rebus":               "Re: Rebus",
		"":                    "Re: ",
		"Re: Re: Re: Re: Re:": "Re: ",
	}
	for in, want := range cases {
		if got := prefixed(in, "Re:"); got != want {
			t.Errorf("prefixed(%q) = %q, want %q", in, got, want)
		}
	}
}

// ComposeModelTests.replyFromAccountMessageCameTo
func TestReplyFromAccountMessageCameTo(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	carl := b.addAccount("carl@example.org", "")
	original := b.add(carl, textMail(t, "Hej", "Hej Carl"), true)
	if d := compose(t, b, Request{Kind: KindReply, From: original}); d.Account != carl.ID {
		t.Errorf("a reply goes from the account the message came to")
	}
	if d := compose(t, b, Request{Kind: KindNew, Account: carl.ID}); d.Account != carl.ID {
		t.Errorf("a new message goes from the account asked for")
	}
	if d := compose(t, b, Request{Kind: KindNew}); d.Account != anna.ID {
		t.Errorf("a new message without an account goes from the first")
	}
}

// ComposeModelTests.defaultAccountIsUsedForNewMailInAllAccounts
func TestDefaultAccountIsUsedForNewMail(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	bo := b.addAccount("bo@other.example", "")
	deps := b.deps()
	deps.DefaultAccount = bo.ID
	ctx := context.Background()
	if d, err := Compose(ctx, deps, Request{Kind: KindNew}); err != nil || d.Account != bo.ID {
		t.Errorf("the default account is not used: %v", err)
	}
	if d, err := Compose(ctx, deps, Request{Kind: KindNew, Account: anna.ID}); err != nil || d.Account != anna.ID {
		t.Errorf("the account asked for does not win over the default: %v", err)
	}
	deps.DefaultAccount = model.NewAccountID()
	if d, err := Compose(ctx, deps, Request{Kind: KindNew}); err != nil || d.Account != anna.ID {
		t.Errorf("a default that is gone is used: %v", err)
	}
	if _, err := Compose(ctx, deps, Request{Kind: KindNew, Account: model.NewAccountID()}); !errors.Is(err, store.ErrNoSuchAccount) {
		t.Errorf("an account that is not there: %v", err)
	}
	empty := newBox(t)
	if _, err := Compose(ctx, empty.deps(), Request{Kind: KindNew}); !errors.Is(err, ErrNoAccount) {
		t.Errorf("no account at all: %v", err)
	}
}

// ComposeModelTests.closingWithChangesSavesDraft, engine side: the message written.
func TestANewMessageIsWritten(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	d := compose(t, b, Request{Kind: KindNew, To: []string{"Bo <bo@example.org>"}, Subject: "Utkast", Text: "Hej Bo"})
	m := parsed(t, d)
	if !slices.Equal(emails(m.To), []string{"bo@example.org"}) || m.Subject != "Utkast" || !strings.Contains(m.TextBody, "Hej Bo") {
		t.Errorf("written: to %v subject %q text %q", emails(m.To), m.Subject, m.TextBody)
	}
	if len(m.From) != 1 || m.From[0].Email != anna.Email {
		t.Errorf("from %v", m.From)
	}
	if m.MessageID != d.MessageID || !strings.HasSuffix(d.MessageID, "@example.org") {
		t.Errorf("message id %q, draft says %q", m.MessageID, d.MessageID)
	}
	if !m.Date.Equal(testNow) || !d.Date.Equal(testNow) {
		t.Errorf("dated %v", m.Date)
	}
	if d.Thread != model.ThreadID(d.MessageID) || d.Preview != "Hej Bo" {
		t.Errorf("thread %q preview %q", d.Thread, d.Preview)
	}
	if m.HasHTML {
		t.Errorf("plain text went as HTML")
	}
}

// ComposeModelTests.sendQueuesSendAction, engine side: the draft keeps its Bcc.
func TestTheDraftKeepsItsBcc(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	d := compose(t, b, Request{Kind: KindNew, To: []string{"bo@example.org"}, Bcc: []string{"hemlig@example.org"}, Subject: "Skickas"})
	if got := emails(parsed(t, d).Bcc); !slices.Equal(got, []string{"hemlig@example.org"}) {
		t.Errorf("bcc %v", got)
	}
	if !slices.Equal(d.Recipients, []string{"bo@example.org", "hemlig@example.org"}) {
		t.Errorf("recipients %v", d.Recipients)
	}
}

// ComposeModelTests.messageIDFollowsTheChosenAccount
func TestMessageIDFollowsTheChosenAccount(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	bo := b.addAccount("bo@other.example", "")
	d := compose(t, b, Request{Kind: KindNew, Account: bo.ID, Subject: "Vem?"})
	if !strings.HasSuffix(d.MessageID, "@other.example") || !strings.HasSuffix(parsed(t, d).MessageID, "@other.example") {
		t.Errorf("message id %q", d.MessageID)
	}
	if again := compose(t, b, Request{Kind: KindNew, Account: bo.ID}); again.MessageID == d.MessageID {
		t.Errorf("two messages share an id")
	}
}

// ComposeModelTests.replyToOwnSentMessageGoesToItsRecipients
func TestReplyToOwnSentMessageGoesToItsRecipients(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	sent := b.add(anna, mailWith(t, anna.Email, []string{"carl@example.org", "dora@example.org"}, nil, nil), true)
	d := compose(t, b, Request{Kind: KindReply, From: sent})
	if got := modelEmails(d.To); !slices.Equal(got, []string{"carl@example.org", "dora@example.org"}) {
		t.Errorf("to %v", got)
	}
}

// ComposeModelTests.replyToMailFromAnotherOwnAccountGoesToThatAccount
func TestReplyToMailFromAnotherOwnAccountGoesToThatAccount(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	carl := b.addAccount("carl@example.org", "")
	id := b.add(carl, mailWith(t, anna.Email, []string{carl.Email}, []string{"dora@example.org"}, nil), true)
	reply := compose(t, b, Request{Kind: KindReply, From: id})
	if reply.Account != carl.ID || !slices.Equal(modelEmails(reply.To), []string{anna.Email}) {
		t.Errorf("reply from %v to %v", reply.Account, modelEmails(reply.To))
	}
	all := compose(t, b, Request{Kind: KindReplyAll, From: id})
	if !slices.Equal(modelEmails(all.To), []string{anna.Email}) || !slices.Equal(modelEmails(all.Cc), []string{"dora@example.org"}) {
		t.Errorf("reply all to %v cc %v", modelEmails(all.To), modelEmails(all.Cc))
	}
}

// ComposeModelTests.replyUsesEveryReplyToAddress
func TestReplyUsesEveryReplyToAddress(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, mailWith(t, "bo@example.org", []string{anna.Email}, nil, []string{"list@example.org", "bo@example.org"}), true)
	d := compose(t, b, Request{Kind: KindReply, From: id})
	if got := modelEmails(d.To); !slices.Equal(got, []string{"list@example.org", "bo@example.org"}) {
		t.Errorf("to %v", got)
	}
}

// ComposeModelTests.replyAllLeavesOutTheOwnerAndRepeats
func TestReplyAllLeavesOutTheOwnerAndRepeats(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, mailWith(t, "bo@example.org", []string{"ANNA@example.org", "carl@example.org", "bo@example.org"},
		[]string{"carl@example.org", "dora@example.org", anna.Email}, nil), true)
	d := compose(t, b, Request{Kind: KindReplyAll, From: id})
	if !slices.Equal(modelEmails(d.To), []string{"bo@example.org", "carl@example.org"}) || !slices.Equal(modelEmails(d.Cc), []string{"dora@example.org"}) {
		t.Errorf("to %v cc %v", modelEmails(d.To), modelEmails(d.Cc))
	}
}

// Reply all leaves out only the replying account's own addresses, as Outlook does: the owner's
// other accounts stay among the recipients, and the original's sender is never dropped (#157).
func TestReplyAllLeavesOutOnlyTheReplyingAccount(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	work := b.addAccount("anna@work.example", "")
	home := b.addAccount("Anna@Home.example", "")

	// To Anna and her other addresses, from Bo.
	id := b.add(anna, mailWith(t, "bo@example.org", []string{"ANNA@example.org", "anna@work.example", "carl@example.org"},
		[]string{"anna@home.example", "dora@example.org"}, nil), true)
	d := compose(t, b, Request{Kind: KindReplyAll, From: id})
	if !slices.Equal(modelEmails(d.To), []string{"bo@example.org", "anna@work.example", "carl@example.org"}) ||
		!slices.Equal(modelEmails(d.Cc), []string{"anna@home.example", "dora@example.org"}) {
		t.Errorf("to %v cc %v", modelEmails(d.To), modelEmails(d.Cc))
	}

	// Sent by Anna to Carl, copied to her own work and home addresses.
	sent := b.add(anna, mailWith(t, anna.Email, []string{"carl@example.org", work.Email}, []string{home.Email, "dora@example.org"}, nil), true)
	d = compose(t, b, Request{Kind: KindReplyAll, From: sent})
	if !slices.Equal(modelEmails(d.To), []string{"carl@example.org", work.Email}) || !slices.Equal(modelEmails(d.Cc), []string{home.Email, "dora@example.org"}) {
		t.Errorf("own message: to %v cc %v", modelEmails(d.To), modelEmails(d.Cc))
	}

	// From Anna's work account to her personal one and home: the sender stays, as anyone would.
	between := b.add(anna, mailWith(t, work.Email, []string{anna.Email, home.Email}, []string{"dora@example.org"}, nil), true)
	d = compose(t, b, Request{Kind: KindReplyAll, From: between})
	if !slices.Equal(modelEmails(d.To), []string{work.Email, home.Email}) || !slices.Equal(modelEmails(d.Cc), []string{"dora@example.org"}) {
		t.Errorf("between own accounts: to %v cc %v", modelEmails(d.To), modelEmails(d.Cc))
	}
	for _, list := range [][]model.Address{d.To, d.Cc} {
		for _, a := range list {
			if strings.EqualFold(a.Email, anna.Email) {
				t.Errorf("the replying account is a recipient: %v", a)
			}
		}
	}
}

// ComposeModelTests.typedRecipientsAreReadAsAddresses
func TestTypedRecipientsAreReadAsAddresses(t *testing.T) {
	if a, ok := parseAddress(" bo@example.org, "); !ok || a != (model.Address{Email: "bo@example.org"}) {
		t.Errorf("plain address: %v %v", a, ok)
	}
	if a, ok := parseAddress("Bo Ek <bo@example.org>"); !ok || a.Email != "bo@example.org" || a.Name != "Bo Ek" {
		t.Errorf("named address: %v", a)
	}
	for _, bad := range []string{"bo", "bo@", "a b@example.org", "bo@example.org\r\nBcc: x@example.org", "bo@example", "@example.org",
		strings.Repeat("a", 320) + "@example.org"} {
		if a, ok := parseAddress(bad); ok {
			t.Errorf("%q read as %v", bad, a)
		}
	}
}

// ComposeModelTests.addressesOnLinesOfTheirOwnAreSplit
func TestAddressesOnLinesOfTheirOwnAreSplit(t *testing.T) {
	found, rest := splitRecipients("a@example.org\nb@example.org\r\nc@example.org\rnot one")
	if !slices.Equal(modelEmails(found), []string{"a@example.org", "b@example.org", "c@example.org"}) || !slices.Equal(rest, []string{"not one"}) {
		t.Errorf("found %v rest %v", modelEmails(found), rest)
	}
}

// ComposeKeepingTests.pastedRecipientsAreAllSent
func TestPastedRecipientsAreAllSent(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	d := compose(t, b, Request{Kind: KindNew, Subject: "Två", To: []string{"a@x.example, b@y.example"}, Cc: []string{"Cy <c@z.example>;"}})
	m := parsed(t, d)
	if !slices.Equal(emails(m.To), []string{"a@x.example", "b@y.example"}) || !slices.Equal(emails(m.Cc), []string{"c@z.example"}) {
		t.Errorf("to %v cc %v", emails(m.To), emails(m.Cc))
	}
}

// ComposeKeepingTests.typedTextThatIsNoAddressRefusesTheSendAndNamesIt
func TestTypedTextThatIsNoAddressIsRefusedAndNamed(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	_, err := Compose(context.Background(), b.deps(), Request{Kind: KindNew, To: []string{"a@x.example, bo at work"}})
	var wrong *NotAnAddressError
	if !errors.As(err, &wrong) || wrong.Entry != "bo at work" || !errors.Is(err, ErrNotAnAddress) {
		t.Errorf("err %v", err)
	}
}

// ComposeModelTests.duplicateRecipientIsSkipped
func TestDuplicateRecipientIsSkipped(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	d := compose(t, b, Request{Kind: KindNew, To: []string{"bo@example.org"},
		Cc: []string{"BO@example.org", "carl@example.org", "carl@example.org"}, Bcc: []string{"bo@example.org, dora@example.org"}})
	m := parsed(t, d)
	if !slices.Equal(emails(m.To), []string{"bo@example.org"}) || !slices.Equal(emails(m.Cc), []string{"carl@example.org"}) ||
		!slices.Equal(emails(m.Bcc), []string{"dora@example.org"}) {
		t.Errorf("to %v cc %v bcc %v", emails(m.To), emails(m.Cc), emails(m.Bcc))
	}
}

// Recipients asked for are added to a reply's, once.
func TestRecipientsAskedForJoinAReply(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, textMail(t, "Hej", "Hej"), true)
	d := compose(t, b, Request{Kind: KindReply, From: id, To: []string{"bo@example.org"}, Cc: []string{"carl@example.org"}})
	if !slices.Equal(modelEmails(d.To), []string{"bo@example.org"}) || !slices.Equal(modelEmails(d.Cc), []string{"carl@example.org"}) {
		t.Errorf("to %v cc %v", modelEmails(d.To), modelEmails(d.Cc))
	}
}

// ComposeModelTests.quotedHeaderIsLocalised
func TestQuotedHeaderIsLocalised(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, mailWith(t, "bo@example.org", []string{anna.Email}, []string{"carl@example.org"}, nil), true)
	sv := parsed(t, compose(t, b, Request{Kind: KindReply, From: id, Locale: "sv_SE"})).TextBody
	for _, line := range []string{"Från: bo@example.org", "Skickat: fredag 15 januari 2027 8:00", "Till: anna@example.org",
		"Kopia: carl@example.org", "Ämne: Plan"} {
		if !strings.Contains(sv, line) {
			t.Errorf("no %q in %q", line, sv)
		}
	}
	en := parsed(t, compose(t, b, Request{Kind: KindReply, From: id, Locale: "en"})).TextBody
	for _, line := range []string{"From: bo@example.org", "Sent: Friday, January 15, 2027 at 8:00\u202fAM", "To: anna@example.org",
		"Cc: carl@example.org", "Subject: Plan"} {
		if !strings.Contains(en, line) {
			t.Errorf("no %q in %q", line, en)
		}
	}
}

// ComposeModelTests.aDraftWithAnUnwritableMessageIDIsSavedUnderANewOne
func TestADraftWithAnUnwritableMessageIDIsWrittenUnderANewOne(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	long := strings.Repeat("x", 1_000) + "@example.org"
	raw := []byte("From: anna@example.org\r\nTo: bo@example.org\r\nSubject: Utkast\r\nMessage-ID: <" + long + ">\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: text/plain\r\n\r\nHej\r\n")
	id := b.add(anna, raw, true)
	d := compose(t, b, Request{Kind: KindDraft, From: id})
	m := parsed(t, d)
	if m.MessageID == "" || m.MessageID == long || d.Replaces != id {
		t.Errorf("message id %q, replaces %v", m.MessageID, d.Replaces)
	}
}

// ComposeModelTests.aMessageTheWriterRefusesIsNotCalledTooLarge
func TestAMessageTheWriterRefusesIsNotCalledTooLarge(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	_, err := Compose(context.Background(), b.deps(), Request{Kind: KindNew, To: []string{strings.Repeat("a", 250) + "@example.org"}})
	if !errors.Is(err, ErrNotWritable) {
		t.Errorf("err %v", err)
	}
}

// ComposeModelTests.forwardKeepsInlineParts
func TestForwardKeepsInlineParts(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	picture := mime.Attachment{Filename: "pic.png", MIMEType: "image/png", ContentID: "pic1@example.org", Inline: true,
		Data: []byte{0x89, 0x50, 0x4E, 0x47, 1, 2, 3}}
	id := b.add(anna, htmlMail(t, `<p>Se <img src="cid:pic1@example.org"></p>`, picture), true)
	d := compose(t, b, Request{Kind: KindForward, From: id, To: []string{"carl@example.org"}})
	m := parsed(t, d)
	i := slices.IndexFunc(m.Attachments, func(a mime.Attachment) bool { return a.ContentID == "pic1@example.org" })
	if i < 0 || !m.Attachments[i].Inline || string(m.Attachments[i].Data) != string(picture.Data) {
		t.Fatalf("the inline picture is not kept: %+v", m.Attachments)
	}
	if !strings.Contains(m.HTMLBody, "cid:pic1@example.org") {
		t.Errorf("the quote does not show it: %q", m.HTMLBody)
	}
	if len(m.Attachments) != 1 {
		t.Errorf("the picture went twice: %d parts", len(m.Attachments))
	}
	if d.Subject != "Fw: Bild" {
		t.Errorf("subject %q", d.Subject)
	}
	if sv := compose(t, b, Request{Kind: KindForward, From: id, Locale: "sv"}); sv.Subject != "VB: Bild" {
		t.Errorf("swedish subject %q", sv.Subject)
	}
}

// A forward's files and a picture placed in a text message go along as attachments.
func TestAForwardCarriesTheOriginalsFiles(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	file := mime.Attachment{Filename: "notes.txt", MIMEType: "text/plain", Data: []byte("notes")}
	placed := mime.Attachment{Filename: "p.png", MIMEType: "image/png", ContentID: "p@x", Inline: true, Data: []byte{1, 2}}
	id := b.add(anna, written(t, mime.Outgoing{From: addr("bo@example.org"), To: addrs(anna.Email), TextBody: "x",
		Attachments: []mime.Attachment{file, placed}}), true)
	d := compose(t, b, Request{Kind: KindForward, From: id})
	m := parsed(t, d)
	if len(m.Attachments) != 2 || m.Attachments[0].Filename != "notes.txt" || m.Attachments[1].Inline {
		t.Errorf("attachments %+v", m.Attachments)
	}
	if !d.HasAttachment {
		t.Errorf("the draft does not say it has attachments")
	}
}

// ComposeModelTests.forwardedAttachmentsCountTowardsTheLimit
func TestForwardedAttachmentsCountTowardsTheLimit(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	big := mime.Attachment{Filename: "big.bin", MIMEType: "application/octet-stream", Data: make([]byte, 80<<10)}
	id := b.add(anna, written(t, mime.Outgoing{From: addr("bo@example.org"), To: addrs(anna.Email), Subject: "Stor",
		TextBody: "x", Attachments: []mime.Attachment{big}}), true)
	deps := b.deps()
	deps.AttachmentLimit = 100 << 10
	more := Attachment{Name: "more.bin", Type: "application/octet-stream", Data: make([]byte, 24<<10)}
	_, err := Compose(context.Background(), deps, Request{Kind: KindForward, From: id, To: []string{"carl@example.org"},
		Attachments: []Attachment{more}})
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("err %v", err)
	}
	d, err := Compose(context.Background(), deps, Request{Kind: KindForward, From: id})
	if err != nil || len(parsed(t, d).Attachments) != 1 {
		t.Errorf("the forward alone: %v", err)
	}
}

// ComposeModelTests.anOversizedInlinePartIsLeftOut and whatWasLeftOutIsSaidOnce, engine side.
func TestAnOversizedInlinePartIsLeftOut(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	file := mime.Attachment{Filename: "notes.bin", MIMEType: "application/octet-stream", Data: make([]byte, 60<<10)}
	small := mime.Attachment{Filename: "small.png", MIMEType: "image/png", ContentID: "small@example.org", Inline: true, Data: make([]byte, 10<<10)}
	big := mime.Attachment{Filename: "big.png", MIMEType: "image/png", ContentID: "big@example.org", Inline: true, Data: make([]byte, 60<<10)}
	html := `<p>A <img src="cid:small@example.org"> B <img src="cid:big@example.org"></p>`
	id := b.add(anna, htmlMail(t, html, file, small, big), true)
	deps := b.deps()
	deps.AttachmentLimit = 100 << 10
	d, err := Compose(context.Background(), deps, Request{Kind: KindForward, From: id, To: []string{"carl@example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	m := parsed(t, d)
	var names []string
	total := 0
	for _, a := range m.Attachments {
		names = append(names, a.Filename)
		total += len(a.Data)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"notes.bin", "small.png"}) || total > 100<<10 {
		t.Errorf("attachments %v, %d bytes", names, total)
	}
	if d.LeftOut != 1 {
		t.Errorf("left out %d", d.LeftOut)
	}
	if !strings.Contains(m.HTMLBody, "cid:small@example.org") || strings.Contains(m.HTMLBody, "cid:big@example.org") {
		t.Errorf("html %q", m.HTMLBody)
	}
	// The screen counts the quote's pictures kept with the files it adds (main's attachmentBytes).
	if d.Start.QuotePictures != len(small.Data) {
		t.Errorf("the quote's pictures take %d bytes", d.Start.QuotePictures)
	}
}

// ComposeModelTests.replyCarriesTheOriginalHTMLAsCite
func TestReplyCarriesTheOriginalHTMLAsCite(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	html := `<html><head><style>p{color:red}</style></head><body><p onclick="steal()">Hej <b>Anna</b></p>` +
		`<script>alert(1)</script><a href="javascript:steal()">x</a></body></html>`
	id := b.add(anna, htmlMail(t, html), true)
	d := compose(t, b, Request{Kind: KindReply, From: id, Text: "Tack!"})
	m := parsed(t, d)
	cite, own := strings.Index(m.HTMLBody, `<blockquote type="cite">`), strings.Index(m.HTMLBody, "Tack!")
	if cite < 0 || own < 0 || own > cite {
		t.Fatalf("html %q", m.HTMLBody)
	}
	if !strings.Contains(m.HTMLBody[cite:], "<b>Anna</b>") {
		t.Errorf("the original's HTML is not in the quote: %q", m.HTMLBody)
	}
	for _, unsafe := range []string{"<script", "onclick", "javascript:", "<style"} {
		if strings.Contains(strings.ToLower(m.HTMLBody), unsafe) {
			t.Errorf("%q in %q", unsafe, m.HTMLBody)
		}
	}
	if !strings.Contains(m.TextBody, "> Hej Anna") {
		t.Errorf("text %q", m.TextBody)
	}
	if !strings.HasPrefix(m.TextBody, "Tack!") {
		t.Errorf("the owner's text is not first: %q", m.TextBody)
	}
	if !slices.Equal(m.InReplyTo, []string{"html@example.org"}) || !slices.Equal(m.References, []string{"html@example.org"}) {
		t.Errorf("in reply to %v references %v", m.InReplyTo, m.References)
	}
	if d.Thread != b.rows[id].Thread {
		t.Errorf("the reply is not in the original's thread")
	}
}

// References carry the original's and its own id, at most 20.
func TestReferencesFollowTheOriginal(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	var refs []string
	for i := range 25 {
		refs = append(refs, "r"+strings.Repeat("x", i)+"@example.org")
	}
	id := b.add(anna, written(t, mime.Outgoing{From: addr("bo@example.org"), To: addrs(anna.Email), TextBody: "x",
		InReplyTo: refs[24], References: refs, MessageID: "own@example.org"}), true)
	m := parsed(t, compose(t, b, Request{Kind: KindReply, From: id}))
	if len(m.References) != 20 || m.References[19] != "own@example.org" || m.References[18] != refs[24] {
		t.Errorf("references %v", m.References)
	}
	if !slices.Equal(m.InReplyTo, []string{"own@example.org"}) {
		t.Errorf("in reply to %v", m.InReplyTo)
	}
}

// ComposeModelTests.aDraftKeepsItsQuoteUnderTheEditor
func TestADraftKeepsItsQuote(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, htmlMail(t, "<p>Hej <b>Anna</b></p>"), true)
	reply := compose(t, b, Request{Kind: KindReply, From: id, Text: "Utkast"})
	draft := b.add(anna, reply.Raw, true)

	again := compose(t, b, Request{Kind: KindDraft, From: draft})
	m := parsed(t, again)
	if !strings.HasPrefix(m.TextBody, "Utkast") || strings.Count(m.TextBody, "> Hej **Anna**") != 1 {
		t.Errorf("text %q", m.TextBody)
	}
	if again.MessageID != reply.MessageID || again.Replaces != draft {
		t.Errorf("the draft's id is not kept: %q, %q", again.MessageID, reply.MessageID)
	}

	done := compose(t, b, Request{Kind: KindDraft, From: draft, Text: "Utkast, klart"})
	m = parsed(t, done)
	if strings.Count(m.HTMLBody, `<blockquote type="cite">`) != 1 || !strings.Contains(m.HTMLBody, "<b>Anna</b>") {
		t.Errorf("html %q", m.HTMLBody)
	}
	if !strings.HasPrefix(m.TextBody, "Utkast, klart") || strings.Count(m.TextBody, "> Hej **Anna**") != 1 || strings.Contains(m.TextBody, "Utkast\n") {
		t.Errorf("text %q", m.TextBody)
	}
	if !slices.Equal(m.InReplyTo, []string{"html@example.org"}) || !slices.Equal(emails(m.To), []string{"bo@example.org"}) {
		t.Errorf("in reply to %v, to %v", m.InReplyTo, emails(m.To))
	}
}

// A draft written again with recipients given takes them in place of its own lists, so one can
// be taken off; a list not given stays as the draft had it.
func TestADraftsRecipientsGivenReplaceItsOwn(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, written(t, mime.Outgoing{From: addr(anna.Email), To: addrs("bo@example.org", "cy@example.org"),
		Cc: addrs("dag@example.org"), Bcc: addrs("eva@example.org"), Subject: "Utkast", TextBody: "x"}), true)
	m := parsed(t, compose(t, b, Request{Kind: KindDraft, From: id, To: []string{"bo@example.org"}, Cc: []string{"cy@example.org"}}))
	if !slices.Equal(emails(m.To), []string{"bo@example.org"}) || !slices.Equal(emails(m.Cc), []string{"cy@example.org"}) {
		t.Errorf("to %v, cc %v", emails(m.To), emails(m.Cc))
	}
	if !slices.Equal(emails(m.Bcc), []string{"eva@example.org"}) {
		t.Errorf("bcc not given yet changed: %v", emails(m.Bcc))
	}
}

// ComposeModelTests.reopenedDraftKeepsLinksAndSpaces and RichTextTests.listsAreSentAsHTMLLists,
// engine side: a draft written again keeps its own HTML.
func TestADraftWrittenAgainKeepsItsFormatting(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	html := `<div>Se &nbsp;sidan<a href="https://example.org/a">här</a><br><ul><li>Mjölk</li></ul></div>`
	id := b.add(anna, written(t, mime.Outgoing{From: addr(anna.Email), To: addrs("bo@example.org"), Subject: "Utkast",
		TextBody: "Se  sidanhär", HTMLBody: html}), true)
	m := parsed(t, compose(t, b, Request{Kind: KindDraft, From: id}))
	for _, kept := range []string{` &nbsp;sidan`, `<a href="https://example.org/a">här</a>`, `<ul><li>Mjölk</li></ul>`} {
		if !strings.Contains(m.HTMLBody, kept) {
			t.Errorf("no %q in %q", kept, m.HTMLBody)
		}
	}
	if m.TextBody != "Se  sidanhär" || m.Subject != "Utkast" {
		t.Errorf("text %q subject %q", m.TextBody, m.Subject)
	}
}

// ComposeModelTests.writingStartsAboveTheSignature, engine side: the owner's text is above it.
func TestTheOwnersTextIsAboveTheSignature(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "Anna Andersson")
	original := b.add(anna, textMail(t, "Möte", "Ses i morgon."), true)
	text := parsed(t, compose(t, b, Request{Kind: KindReply, From: original, Text: "Gärna."})).TextBody
	if !strings.HasPrefix(text, "Gärna.\n\nAnna Andersson\n") {
		t.Errorf("text %q", text)
	}
	fresh := parsed(t, compose(t, b, Request{Kind: KindNew, Text: "Hej Bo"})).TextBody
	if fresh != "Hej Bo\n\nAnna Andersson" {
		t.Errorf("text %q", fresh)
	}
}

// ComposeKeepingTests.draftWithoutStoredBodyIsFetchedNotTruncated
func TestADraftWithoutItsBodyIsFetchedNotTruncated(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	full := textMail(t, "Utkast", longText)
	id := b.add(anna, full, false)
	b.fetch = func(id model.MessageID) error {
		b.bodies[id] = full
		return nil
	}
	d := compose(t, b, Request{Kind: KindDraft, From: id})
	if !strings.Contains(parsed(t, d).TextBody, "Mening nummer 60.") {
		t.Errorf("the draft is cut")
	}
}

// ComposeKeepingTests.unfetchableDraftDoesNotOpen
func TestAnUnfetchableDraftIsNotWritten(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, textMail(t, "Utkast", longText), false)
	_, err := Compose(context.Background(), b.deps(), Request{Kind: KindDraft, From: id})
	// Fetched once more in case its body was let go of between the fetch and its reading.
	if !errors.Is(err, ErrOriginalUnavailable) || !slices.Equal(b.fetched, []model.MessageID{id, id}) {
		t.Errorf("err %v, fetched %v", err, b.fetched)
	}
}

// ComposeKeepingTests.replyQuotesTheFullBody
func TestReplyQuotesTheFullBody(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	full := textMail(t, "Lång", longText)
	id := b.add(anna, full, false)
	b.fetch = func(id model.MessageID) error {
		b.bodies[id] = full
		return nil
	}
	d := compose(t, b, Request{Kind: KindReply, From: id})
	if !strings.Contains(parsed(t, d).TextBody, "Mening nummer 60.") || !d.Quoted {
		t.Errorf("the quote is not the whole body")
	}
}

// ComposeKeepingTests.unfetchableReplyOpensWithoutQuote
func TestAnUnfetchableReplyGoesWithoutTheQuote(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, textMail(t, "Lång", longText), false)
	b.fetch = func(model.MessageID) error { return errors.New("offline") }
	for _, kind := range []Kind{KindReply, KindReplyAll} {
		d := compose(t, b, Request{Kind: kind, From: id})
		m := parsed(t, d)
		if d.Quoted || strings.Contains(m.TextBody, "preview") || strings.Contains(m.TextBody, "Mening") {
			t.Errorf("%s: quoted %q", kind, m.TextBody)
		}
		if !strings.HasSuffix(d.Subject, "Lång") || !slices.Equal(modelEmails(d.To), []string{"bo@example.org"}) {
			t.Errorf("%s: subject %q to %v", kind, d.Subject, modelEmails(d.To))
		}
		if !slices.Equal(m.InReplyTo, []string{"m@example.org"}) || !slices.Equal(m.References, []string{"m@example.org"}) {
			t.Errorf("%s: in reply to %v references %v", kind, m.InReplyTo, m.References)
		}
	}
}

// ComposeKeepingTests.unfetchableForwardDoesNotOpen, and the plan's: a forward never goes from
// the preview. A message whose body can't be had is not forwarded or written again as a draft;
// a reply goes on without the quote.
func TestAForwardNeverGoesFromThePreview(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, textMail(t, "Lång", longText), false)
	ctx := context.Background()
	for _, fetch := range []func(model.MessageID) error{
		func(model.MessageID) error { return errors.New("offline") },
		func(model.MessageID) error { return nil }, // fetched, yet nothing came
		func(id model.MessageID) error { b.bodies[id] = []byte("\x00not mail"); return nil },
	} {
		b.fetch = fetch
		for _, kind := range []Kind{KindForward, KindDraft} {
			if d, err := Compose(ctx, b.deps(), Request{Kind: kind, From: id}); !errors.Is(err, ErrOriginalUnavailable) {
				t.Errorf("%s went: %v %q", kind, err, d.Raw)
			}
		}
		d, err := Compose(ctx, b.deps(), Request{Kind: KindReply, From: id})
		if err != nil || d.Quoted || strings.Contains(string(d.Raw), "preview") {
			t.Errorf("reply: %v, quoted %v", err, d.Quoted)
		}
		delete(b.bodies, id)
	}
	deps := b.deps()
	deps.FetchBody = nil
	if _, err := Compose(context.Background(), deps, Request{Kind: KindForward, From: id}); !errors.Is(err, ErrOriginalUnavailable) {
		t.Errorf("without a fetch: %v", err)
	}
}

// A message that is not there is an error, never a guess.
func TestAMissingOriginalIsAnError(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	for _, kind := range []Kind{KindReply, KindReplyAll, KindForward, KindDraft} {
		if _, err := Compose(context.Background(), b.deps(), Request{Kind: kind, From: 42}); !errors.Is(err, store.ErrNoSuchMessage) {
			t.Errorf("%s: %v", kind, err)
		}
	}
	if _, err := Compose(context.Background(), b.deps(), Request{Kind: "resend"}); !errors.Is(err, ErrUnknownKind) {
		t.Errorf("an unknown kind: %v", err)
	}
}

// A hostile original (huge, deeply nested HTML) is quoted within bounds.
func TestAHostileOriginalIsQuotedWithinBounds(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	html := strings.Repeat("<div><b>", 50_000) + strings.Repeat("x", 300_000)
	id := b.add(anna, written(t, mime.Outgoing{From: addr("bo@example.org"), To: addrs(anna.Email), HTMLBody: html,
		TextBody: strings.Repeat("y\n", 150_000)}), true)
	d := compose(t, b, Request{Kind: KindReply, From: id})
	m := parsed(t, d)
	if n := strings.Count(m.TextBody, "> y"); n > maxQuotedCharacters/2 {
		t.Errorf("%d quoted lines", n)
	}
	if strings.Count(m.HTMLBody, "<div>") > maxDepth {
		t.Errorf("the quote is nested past the cap")
	}
}

var longText = func() string {
	var s []string
	for i := 1; i <= 60; i++ {
		s = append(s, "Mening nummer "+strconv.Itoa(i)+".")
	}
	return strings.Join(s, " ")
}()

// HTML the request sends is the owner's part, cleaned, with the signature under it (marked) and the text
// made of it; a subject is one header line.
func TestTheRequestsHTMLIsCleanedAndSigned(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "Anna A")
	id := b.add(anna, textMail(t, "Möte", "Ses."), true)
	d := compose(t, b, Request{Kind: KindReply, From: id, Subject: "Svar\r\nBcc: x@example.org",
		HTML: `<p onclick="x()">Hej <b>Bo</b></p><script>alert(1)</script>`})
	m := parsed(t, d)
	own := m.HTMLBody[:strings.Index(m.HTMLBody, quoteMarker)]
	if own != `<p>Hej <b>Bo</b></p><div id="Signature"><div>Anna A</div></div>` {
		t.Errorf("own html %q", own)
	}
	if !strings.HasPrefix(m.TextBody, "Hej **Bo**\n\nAnna A\n\n"+quoteLine) {
		t.Errorf("text %q", m.TextBody)
	}
	if d.Subject != "SvarBcc: x@example.org" || m.Subject != d.Subject || len(m.Bcc) != 0 {
		t.Errorf("subject %q, written %q, bcc %v", d.Subject, m.Subject, m.Bcc)
	}
}

// L167: what the formatting bar writes (a heading, a font, a size, a colour, an alignment, a strike,
// an indent) is sent as written, and the text part still shows the heading.
func TestTheOwnersFormattingIsSent(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "Anna A")
	written := `<h2>Plan</h2><div style="text-align: center;"><span style="font-family: Georgia, serif; ` +
		`font-size: x-large; color: rgb(192, 0, 0);">Hej</span> <strike>Bo</strike></div>` +
		`<blockquote style="margin: 0 0 0 40px; border: none; padding: 0px;"><div>indrag</div></blockquote>`
	d := compose(t, b, Request{Kind: KindNew, HTML: written})
	m := parsed(t, d)
	own := m.HTMLBody
	if i := strings.Index(own, signatureMarker); i >= 0 {
		own = own[:i]
	}
	if own != written {
		t.Errorf("own html %q", own)
	}
	if !strings.HasPrefix(m.TextBody, "## Plan") {
		t.Errorf("text %q", m.TextBody)
	}
}

// #108: the text part made from a request's HTML keeps a list's markers, so a reader of the text
// alone sees the list.
func TestTheTextMadeFromHTMLKeepsAListsMarkers(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "Anna A")
	id := b.add(anna, textMail(t, "Möte", "Ses."), true)
	m := parsed(t, compose(t, b, Request{Kind: KindReply, From: id, HTML: `<ul><li>one</li><li>två</li></ul>`}))
	if !strings.HasPrefix(m.TextBody, "- one\n- två\n") {
		t.Errorf("text %q", m.TextBody)
	}
}

// #108: a reply's text part quotes an HTML original as Markdown, so its list keeps its markers;
// the quote shown under the editor stays plain text.
func TestAQuotedHTMLListKeepsItsMarkersInTheText(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, htmlOnlyMail("<p>Att köpa:</p><ul><li>one</li><li>två</li></ul>"), true)
	d := compose(t, b, Request{Kind: KindReply, From: id, Text: "Tack"})
	if m := parsed(t, d); !strings.Contains(m.TextBody, "> - one\n> - två") {
		t.Errorf("text %q", m.TextBody)
	}
	if strings.Contains(d.Start.QuoteText, "- one") || !strings.Contains(d.Start.QuoteText, "one") {
		t.Errorf("the quote shown %q", d.Start.QuoteText)
	}
}

// #108: a kept draft whose text part has lost its quote takes its text from its own HTML as
// Markdown, a list with its markers, and quotes its original as Markdown too.
func TestADraftsTextFromItsHTMLKeepsAListsMarkers(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	id := b.add(anna, htmlMail(t, "<ul><li>three</li></ul>"), true)
	reply := compose(t, b, Request{Kind: KindReply, From: id, HTML: "<ul><li>one</li><li>två</li></ul>"})
	draft := b.add(anna, htmlMail(t, parsed(t, reply).HTMLBody), true)

	m := parsed(t, compose(t, b, Request{Kind: KindDraft, From: draft}))
	if !strings.HasPrefix(m.TextBody, "- one\n- två") || !strings.Contains(m.TextBody, "> - three") {
		t.Errorf("text %q", m.TextBody)
	}
}

// A draft is dated in whole seconds, as its Date header and every synced message are (#161).
func TestADraftIsDatedInWholeSeconds(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	deps := b.deps()
	at := time.Date(2026, 11, 25, 17, 54, 58, 896642000, time.UTC)
	deps.Now = func() time.Time { return at }
	d, err := Compose(context.Background(), deps, Request{Kind: KindNew, Subject: "Hej"})
	if err != nil {
		t.Fatal(err)
	}
	if !d.Date.Equal(at.Truncate(time.Second)) {
		t.Errorf("dated %v", d.Date)
	}
}

// An original whose body is let go of between its fetch and its reading (room made for other
// mail) is fetched once more; lost again, the forward is refused as one that can't be had, never
// written without it. The original is marked opened before it is fetched, for the owner's own call.
func TestAForwardWhoseOriginalWentMeanwhileFetchesItAgainOrFails(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "")
	raw := htmlMail(t, `<p>The plan</p>`)
	id := b.add(anna, raw, false)
	var opened []model.MessageID
	deps := b.deps()
	deps.Opened = func(_ context.Context, m model.MessageID) { opened = append(opened, m) }
	tries := 0
	b.fetch = func(m model.MessageID) error {
		if tries++; tries == 2 {
			b.bodies[m] = raw
		}
		return nil
	}
	d, err := Compose(context.Background(), deps, Request{Kind: KindForward, From: id, To: []string{"carl@example.org"}, Owner: true})
	if err != nil || !strings.Contains(parsed(t, d).HTMLBody, "The plan") {
		t.Fatalf("forwarded %v", err)
	}
	if !slices.Equal(opened, []model.MessageID{id}) {
		t.Errorf("marked opened %v", opened)
	}
	delete(b.bodies, id)
	b.fetch = func(model.MessageID) error { return nil }
	if _, err := Compose(context.Background(), deps, Request{Kind: KindForward, From: id, To: []string{"carl@example.org"}}); !errors.Is(err, ErrOriginalUnavailable) {
		t.Fatalf("a forward without its original: %v", err)
	}
}
