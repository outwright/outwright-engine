// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
)

// ComposeModelTests.signatureFollowsTheChosenAccount, engine side: the signature is the sending
// account's.
func TestTheSignatureIsTheSendingAccounts(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "Anna A")
	bo := b.addAccount("bo@example.org", "  Bo B\n")
	text := parsed(t, compose(t, b, Request{Kind: KindNew, Account: bo.ID, Text: "Mitt eget"})).TextBody
	if text != "Mitt eget\n\nBo B" || strings.Contains(text, "Anna A") {
		t.Errorf("text %q", text)
	}
}

// ComposeModelTests.aWebAddressInTheSignatureIsALink
func TestAWebAddressInTheSignatureIsALink(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "Anna A\nhttps://example.org/anna")
	m := parsed(t, compose(t, b, Request{Kind: KindNew}))
	if !strings.Contains(m.HTMLBody, `<a href="https://example.org/anna">https://example.org/anna</a>`) {
		t.Errorf("html %q", m.HTMLBody)
	}
	spans := linked("Se www.example.org/x, och https://a.example/b?c=d. Eller ftp://x.example.")
	var links []string
	for _, s := range spans {
		if s.link != "" {
			links = append(links, s.text+"="+s.link)
		}
	}
	want := []string{"www.example.org/x=http://www.example.org/x", "https://a.example/b?c=d=https://a.example/b?c=d"}
	if strings.Join(links, " ") != strings.Join(want, " ") {
		t.Errorf("links %v", links)
	}
}

// ComposeModelTests.theDefaultSignatureIsItsTextLinked
func TestTheDefaultSignatureIsItsTextLinked(t *testing.T) {
	for _, sig := range []struct{ text, words string }{
		{"Sent from Outwright for iOS", "Outwright for iOS"},
		{"Skickat från Outwright för iOS", "Outwright för iOS"},
	} {
		b := newBox(t)
		b.addAccount("anna@example.org", sig.text)
		m := parsed(t, compose(t, b, Request{Kind: KindNew}))
		if !strings.Contains(m.HTMLBody, `<a href="https://outwright.app">`+sig.words+`</a>`) {
			t.Errorf("html %q", m.HTMLBody)
		}
		if strings.Contains(m.TextBody, "https://") {
			t.Errorf("text %q", m.TextBody)
		}
	}
}

// No signature: the message is the owner's text alone.
func TestNoSignature(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", " \n ")
	m := parsed(t, compose(t, b, Request{Kind: KindNew, Text: "Hej"}))
	if m.TextBody != "Hej" || m.HasHTML {
		t.Errorf("text %q html %v", m.TextBody, m.HasHTML)
	}
}

// defaultAccount is an account carrying the default signature (added with none set: empty).
func (b *box) defaultAccount(email, signature string) model.Account {
	a := b.addAccount(email, signature)
	a.SignatureIsDefault = true
	b.accounts[len(b.accounts)-1] = a
	return a
}

var (
	agentOnMac  = model.Writer{Agent: true, Platform: "macOS"}
	personOnMac = model.Writer{Platform: "macOS"}
)

func TestAnAgentsMailCarriesTheAgentsWording(t *testing.T) {
	b := newBox(t)
	b.defaultAccount("anna@example.org", "")
	m := parsed(t, compose(t, b, Request{Kind: KindNew, Text: "Hej", Writer: agentOnMac}))
	if m.TextBody != "Hej\n\nSent from Outwright for agents on macOS" {
		t.Errorf("text %q", m.TextBody)
	}
	if !strings.Contains(m.HTMLBody, `<a href="https://outwright.app">Outwright for agents on macOS</a>`) {
		t.Errorf("html %q", m.HTMLBody)
	}
}

func TestAPersonsMailCarriesTheMacWording(t *testing.T) {
	b := newBox(t)
	b.defaultAccount("anna@example.org", "")
	m := parsed(t, compose(t, b, Request{Kind: KindNew, Text: "Hej", Writer: personOnMac}))
	if m.TextBody != "Hej\n\nSent from Outwright for macOS" ||
		!strings.Contains(m.HTMLBody, `<a href="https://outwright.app">Outwright for macOS</a>`) {
		t.Errorf("text %q, html %q", m.TextBody, m.HTMLBody)
	}
	phone := parsed(t, compose(t, b, Request{Kind: KindNew, Text: "Hej", Writer: model.Writer{Platform: "iOS"}}))
	if phone.TextBody != "Hej\n\nSent from Outwright for iOS" {
		t.Errorf("the phone's: %q", phone.TextBody)
	}
}

func TestSwedishFollowsTheLocale(t *testing.T) {
	b := newBox(t)
	b.defaultAccount("anna@example.org", "")
	for w, want := range map[model.Writer]string{
		agentOnMac:  "Skickat från Outwright för agenter på macOS",
		personOnMac: "Skickat från Outwright för macOS",
	} {
		m := parsed(t, compose(t, b, Request{Kind: KindNew, Text: "Hej", Locale: "sv-SE", Writer: w}))
		if m.TextBody != "Hej\n\n"+want || !strings.Contains(m.HTMLBody, `<a href="https://outwright.app">`+strings.TrimPrefix(want, "Skickat från ")+`</a>`) {
			t.Errorf("%+v: text %q, html %q", w, m.TextBody, m.HTMLBody)
		}
	}
}

func TestAnOwnersSignatureIsKeptForAnAgent(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "Anna A")
	if m := parsed(t, compose(t, b, Request{Kind: KindNew, Text: "Hej", Writer: agentOnMac})); m.TextBody != "Hej\n\nAnna A" {
		t.Errorf("text %q", m.TextBody)
	}
}

func TestAClearedSignatureMeansNone(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "")
	if m := parsed(t, compose(t, b, Request{Kind: KindNew, Text: "Hej", Writer: agentOnMac})); m.TextBody != "Hej" {
		t.Errorf("text %q", m.TextBody)
	}
}

// A default_signature the owner set is the default for every writer.
func TestASetDefaultReplacesBothWordings(t *testing.T) {
	b := newBox(t)
	b.defaultAccount("anna@example.org", "Från vårt kontor")
	for _, w := range []model.Writer{agentOnMac, personOnMac} {
		if m := parsed(t, compose(t, b, Request{Kind: KindNew, Text: "Hej", Writer: w})); m.TextBody != "Hej\n\nFrån vårt kontor" {
			t.Errorf("%+v: text %q", w, m.TextBody)
		}
	}
}

// A draft an agent saved and then sent carries the signature once: sent as it is, sent with its
// text given again, with text that already holds the signature, or with a line after it.
func TestASavedDraftSentCarriesTheSignatureOnce(t *testing.T) {
	const sig = "Sent from Outwright for agents on macOS"
	b := newBox(t)
	anna := b.defaultAccount("anna@example.org", "")
	saved := compose(t, b, Request{Kind: KindNew, To: []string{"bo@example.org"}, Subject: "Utkast", Text: "Hej Bo", Writer: agentOnMac})
	draft := b.add(anna, saved.Raw, true)
	for what, text := range map[string]string{
		"as it is":                        "",
		"with its text again":             "Hej Bo, igen",
		"with the signature in its text":  "Hej Bo, igen\n\n" + sig,
		"with a line after the signature": "Hej Bo, igen\n\n" + sig + "\n\nPS. Glöm inte fredag.",
	} {
		m := parsed(t, compose(t, b, Request{Kind: KindDraft, From: draft, Text: text, Writer: agentOnMac}))
		if n := strings.Count(m.TextBody, sig); n != 1 {
			t.Errorf("%s: the signature %d times in %q", what, n, m.TextBody)
		}
		if m.HasHTML && strings.Count(m.HTMLBody, "Outwright for agents on macOS") != 1 {
			t.Errorf("%s: html %q", what, m.HTMLBody)
		}
	}
}

// A draft written again with new text gets no signature it did not carry: one the owner took
// out stays out, and a draft with the app's signature does not get the agent's under it.
func TestADraftWrittenAgainGetsNoSignatureItDidNotCarry(t *testing.T) {
	b := newBox(t)
	anna := b.defaultAccount("anna@example.org", "")
	unsigned := b.add(anna, written(t, mime.Outgoing{From: addr(anna.Email), To: addrs("bo@example.org"),
		Subject: "Utkast", TextBody: "Hej Bo"}), true)
	fromPhone := b.add(anna, written(t, mime.Outgoing{From: addr(anna.Email), To: addrs("bo@example.org"),
		Subject: "Utkast", TextBody: "Hej Bo\n\nSent from Outwright for iOS"}), true)
	for what, r := range map[string]Request{
		"its signature taken out": {Kind: KindDraft, From: unsigned, Text: "Hej Bo, igen", Writer: agentOnMac},
		"the app's signature":     {Kind: KindDraft, From: fromPhone, Text: "Hej Bo, igen\n\nSent from Outwright for iOS", Writer: agentOnMac},
	} {
		if m := parsed(t, compose(t, b, r)); strings.Contains(m.TextBody, "for agents") {
			t.Errorf("%s: %q", what, m.TextBody)
		}
	}
}

// A message, a reply and a forward start with the signature in its marked element, as Outlook
// marks it, and the start gives the signature's HTML alone, its web address a link: what a compose
// screen puts in the marked element when another account or address is chosen.
func TestANewMessagesSignatureIsMarked(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "Anna A\nhttps://example.org/anna")
	original := b.add(anna, textMail(t, "Möte", "Ses."), true)
	for _, r := range []Request{{Kind: KindNew}, {Kind: KindReply, From: original}, {Kind: KindForward, From: original}} {
		s := compose(t, b, r).Start
		if !strings.Contains(s.SignatureHTML, `<a href="https://example.org/anna">https://example.org/anna</a>`) {
			t.Errorf("%s: signature html %q", r.Kind, s.SignatureHTML)
		}
		if n := strings.Count(s.HTML, `<div id="Signature">`); n != 1 ||
			!strings.Contains(s.HTML, `<div id="Signature">`+s.SignatureHTML+`</div>`) {
			t.Errorf("%s: html %q", r.Kind, s.HTML)
		}
		if s.Text != "\n\nAnna A\nhttps://example.org/anna" {
			t.Errorf("%s: text %q", r.Kind, s.Text)
		}
	}
	none := newBox(t)
	none.addAccount("bo@example.org", "")
	if s := compose(t, none, Request{Kind: KindNew}).Start; s.SignatureHTML != "" || strings.Contains(s.HTML, "Signature") {
		t.Errorf("no signature: %+v", s)
	}
}

// A draft written whole with the marked signature in its HTML keeps the marker when it is opened
// again, so a compose screen still finds the signature to swap.
func TestAReopenedDraftKeepsItsSignatureMarker(t *testing.T) {
	b := newBox(t)
	anna := b.addAccount("anna@example.org", "Anna A")
	saved := compose(t, b, Request{Kind: KindNew, Whole: true, To: []string{"bo@example.org"}, Subject: "Utkast",
		HTML: `<div>Hej Bo</div><div id="Signature"><div>Anna A</div></div>`})
	draft := b.add(anna, saved.Raw, true)
	s := compose(t, b, Request{Kind: KindDraft, From: draft}).Start
	if !strings.Contains(s.HTML, `<div id="Signature"><div>Anna A</div></div>`) {
		t.Errorf("html %q", s.HTML)
	}
}

// A message written whole from HTML alone gets its text part from it.
func TestAWholeMessageWithHTMLAloneGetsItsText(t *testing.T) {
	b := newBox(t)
	b.addAccount("anna@example.org", "Anna A")
	m := parsed(t, compose(t, b, Request{Kind: KindNew, Whole: true, To: []string{"bo@example.org"}, HTML: "<p>Hej <b>Bo</b></p>"}))
	if !strings.Contains(m.TextBody, "Hej") || !strings.Contains(m.TextBody, "Bo") || strings.Contains(m.TextBody, "<") ||
		!strings.Contains(m.HTMLBody, "<b>Bo</b>") {
		t.Errorf("text %q html %q", m.TextBody, m.HTMLBody)
	}
}
