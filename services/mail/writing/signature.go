// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/outwright/outwright-engine/model"
)

// defaultSignatureLink is where the default signature's words link.
const defaultSignatureLink = "https://outwright.app"

// defaultSignatureWords are the default signatures in each language they ship in, with the words
// that carry the link: a message links them whatever language the owner has now.
var defaultSignatureWords = map[string]string{
	"Sent from Outwright for iOS":                 "Outwright for iOS",
	"Skickat från Outwright för iOS":              "Outwright för iOS",
	"Sent from Outwright for macOS":               "Outwright for macOS",
	"Skickat från Outwright för macOS":            "Outwright för macOS",
	"Sent from Outwright for agents on macOS":     "Outwright for agents on macOS",
	"Skickat från Outwright för agenter på macOS": "Outwright för agenter på macOS",
}

// signatureOf is the signature a message from the account carries, without the white space
// around it: the owner's own as it is (none when cleared), and for an account carrying the default
// the owner's default_signature when one is set (its text), else the wording for who writes.
func signatureOf(a model.Account, w model.Writer, locale string) string {
	own := strings.TrimFunc(a.Signature, unicode.IsSpace)
	if !a.SignatureIsDefault {
		return own
	}
	return defaultSignature(w, locale, own)
}

// defaultSignature is own when the owner set a default, else the default wording for the writer,
// in Swedish for "sv" and its regions, else in English.
func defaultSignature(w model.Writer, locale, own string) string {
	if own != "" {
		return own
	}
	tags := strings.FieldsFunc(strings.ToLower(locale), func(r rune) bool { return r == '-' || r == '_' })
	swedish := len(tags) > 0 && tags[0] == "sv"
	switch {
	case w.Platform == "iOS" && swedish:
		return "Skickat från Outwright för iOS"
	case w.Platform == "iOS":
		return "Sent from Outwright for iOS"
	case w.Agent && swedish:
		return "Skickat från Outwright för agenter på macOS"
	case w.Agent:
		return "Sent from Outwright for agents on macOS"
	case swedish:
		return "Skickat från Outwright för macOS"
	}
	return "Sent from Outwright for macOS"
}

// webAddress is a web address in a signature: with its scheme, or starting www.
var webAddress = regexp.MustCompile(`(?i)\b(?:https?://|www\.)[^\s<>"]+`)

// linked is the signature with each web address in it a link, so it is sent as one, and the
// default's words linked to the app's site.
func linked(signature string) []span {
	if words, ok := defaultSignatureWords[signature]; ok {
		if at := strings.Index(signature, words); at >= 0 {
			return nonEmpty([]span{{text: signature[:at]}, {text: words, link: defaultSignatureLink},
				{text: signature[at+len(words):]}})
		}
	}
	var out []span
	last := 0
	for _, m := range webAddress.FindAllStringIndex(signature, -1) {
		text := strings.TrimRight(signature[m[0]:m[1]], ".,;:!?)]}'")
		if strings.HasSuffix(text, "://") || strings.EqualFold(text, "www.") {
			continue
		}
		link := text
		if !strings.Contains(strings.ToLower(text), "://") {
			link = "http://" + text
		}
		out = append(out, span{text: signature[last:m[0]]}, span{text: text, link: link})
		last = m[0] + len(text)
	}
	return nonEmpty(append(out, span{text: signature[last:]}))
}

func nonEmpty(spans []span) []span {
	var out []span
	for _, s := range spans {
		if s.text != "" {
			out = append(out, s)
		}
	}
	return out
}

// signatureMarker opens the element the signature sits in, in HTML: Outlook's, which the cleaner
// keeps (keptAttribute), so a compose screen finds the signature again to swap it.
const signatureMarker = `<div id="Signature">`

// withSignature is the owner's text with the signature under it, after a blank line.
func withSignature(text, signature string) string {
	if signature == "" {
		return text
	}
	return text + "\n\n" + signature
}

// signatureHTML is the signature as HTML, its web addresses (and the default's words) links; ""
// for none.
func signatureHTML(signature string) string {
	if signature == "" {
		return ""
	}
	html, _ := richHTML(linked(signature), true)
	return html
}

// markedSignature is the signature's HTML in its marked element; "" for none.
func markedSignature(signature string) string {
	if signature == "" {
		return ""
	}
	return signatureMarker + signatureHTML(signature) + "</div>"
}

// signedHTML is the owner's text as HTML with the signature under it, after a blank line, in its
// marked element: false when neither needs HTML (no links, no lists), unless always.
func signedHTML(text, signature string, always bool) (string, bool) {
	words := nonEmpty([]span{{text: text}})
	_, textNeeds := richHTML(words, false)
	_, signatureNeeds := richHTML(linked(signature), false)
	if !textNeeds && !signatureNeeds && !always {
		return "", false
	}
	html, _ := richHTML(words, true)
	if signature == "" {
		return html, true
	}
	if text == "" {
		// An empty line to write in, above the blank one.
		html = "<div><br></div>"
	}
	return html + "<div><br></div>" + markedSignature(signature), true
}
