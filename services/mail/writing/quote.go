// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
)

// maxQuotedCharacters is the most of an original's text quoted.
const maxQuotedCharacters = 200_000

// quoteMarker marks where the quote starts in the HTML written, so a draft written again finds it.
const quoteMarker = `<div id="outwright-quote">`

const citeOpen = `<blockquote type="cite">`

// quoteLine is the line above the quote in the text part.
const quoteLine = "________________________________"

// quotation is the message a reply or forward answers, written after the owner's own text
// (QuotedOriginal.swift): its HTML cleaned and quoted in <blockquote type="cite">, its inline
// pictures with their Content-IDs.
type quotation struct {
	// header is "From: …", "Sent: …", "To: …", "Cc: …", "Subject: …", in the request's language.
	header []string
	// text is the original's text, as the screen shows it under the editor.
	text string
	// textPart is the original as the text part quotes it, when that differs from text: an HTML
	// original as Markdown, so its lists keep their markers. "" quotes text.
	textPart string
	// html is the original's body HTML, cleaned; hasHTML false when it had only text.
	html    string
	hasHTML bool
	// inline are the pictures the HTML shows by cid:, sent along as inline parts.
	inline []mime.Attachment
}

// plain is the text part's quote: under a line, the header, and the original in "> " lines.
func (q quotation) plain() string {
	quoted := q.text
	if q.textPart != "" {
		quoted = q.textPart
	}
	lines := strings.Split(quoted, "\n")
	for i, l := range lines {
		if l == "" {
			lines[i] = ">"
		} else {
			lines[i] = "> " + l
		}
	}
	return "\n\n" + quoteLine + "\n" + strings.Join(q.header, "\n") + "\n\n" + strings.Join(lines, "\n")
}

// htmlQuote is the HTML part's quote, after the owner's own HTML.
func (q quotation) htmlQuote() string {
	content := q.html
	if !q.hasHTML {
		content = strings.ReplaceAll(escapeHTML(q.text), "\n", "<br>")
	}
	header := make([]string, len(q.header))
	for i, h := range q.header {
		header[i] = escapeHTML(h)
	}
	return quoteMarker + "<hr>" + strings.Join(header, "<br>") + citeOpen + content + "</blockquote></div>"
}

// display is an address as the quote's header shows it.
func display(a model.Address) string {
	if a.Name == "" {
		return a.Email
	}
	return a.Name + " <" + a.Email + ">"
}

func names(list []model.Address) string {
	shown := make([]string, len(list))
	for i, a := range list {
		shown[i] = display(a)
	}
	return strings.Join(shown, "; ")
}

// quoteOf is the original with a short header, as Outlook quotes: its text, its body HTML
// cleaned, and the inline pictures that HTML shows.
func quoteOf(row model.MessageRow, m mime.Message, l labels, zone *time.Location) quotation {
	date := row.Date
	if date.IsZero() {
		date = m.Date
	}
	header := []string{
		l.from + " " + display(row.From),
		l.sent + " " + l.date(date.In(zone)),
		l.to + " " + names(modelAddresses(m.To)),
	}
	if len(m.Cc) > 0 {
		header = append(header, l.cc+" "+names(modelAddresses(m.Cc)))
	}
	header = append(header, l.subject+" "+row.Subject)
	q := quotation{header: header}
	switch {
	case m.HasText:
		q.text = m.TextBody
	case m.HasHTML:
		q.text, q.textPart = mime.Text(m.HTMLBody), textFromHTML(m.HTMLBody)
	}
	q.text = prefixRunes(strings.ReplaceAll(q.text, "\r\n", "\n"), maxQuotedCharacters)
	q.textPart = prefixRunes(q.textPart, maxQuotedCharacters)
	if m.HasHTML {
		q.html, q.hasHTML = clean(m.HTMLBody, nil), true
		q.inline = shownBy(q.html, m.Attachments)
	}
	return q
}

// fit keeps the quote's inline pictures that fit the room the attachments leave; each one left
// out goes from its HTML too, and is counted.
func (w *writer) fit(q quotation) {
	unfitted := q
	w.unfitted = &unfitted
	room := w.limit - w.attachmentBytes()
	dropped := map[string]bool{}
	pictures := q.inline
	q.inline = nil
	for _, p := range pictures {
		if len(p.Data) <= room {
			q.inline = append(q.inline, p)
			room -= len(p.Data)
			continue
		}
		w.leftOut++
		if p.ContentID != "" {
			dropped[p.ContentID] = true
		}
	}
	if len(dropped) > 0 && q.hasHTML {
		q.html = clean(q.html, dropped)
	}
	w.quote = &q
}

// splitDraftHTML is, of a draft's HTML, what the owner wrote and the quote htmlQuote wrote; false
// when the draft has no quote. parts are the draft's attachments: the inline ones the quote shows
// go with it.
func splitDraftHTML(html string, parts []mime.Attachment) (string, quotation, bool) {
	start := strings.Index(html, quoteMarker)
	if start < 0 {
		return "", quotation{}, false
	}
	quote := html[start+len(quoteMarker):]
	cite := strings.Index(quote, citeOpen)
	if cite < 0 {
		return "", quotation{}, false
	}
	headerHTML := strings.ReplaceAll(quote[:cite], "<hr>", "")
	after := quote[cite+len(citeOpen):]
	if end := strings.LastIndex(after, "</blockquote>"); end >= 0 {
		after = after[:end]
	}
	cleaned := clean(after, nil)
	var header []string
	for _, line := range strings.Split(mime.Text(headerHTML), "\n") {
		if line != "" {
			header = append(header, line)
		}
	}
	return html[:start], quotation{header: header, text: mime.Text(cleaned), textPart: textFromHTML(cleaned), html: cleaned, hasHTML: true,
		inline: shownBy(cleaned, parts)}, true
}

func modelAddresses(list []mime.Address) []model.Address {
	out := make([]model.Address, 0, len(list))
	for _, a := range list {
		out = append(out, model.Address{Name: a.Name, Email: a.Email})
	}
	return out
}

func mimeAddresses(list []model.Address) []mime.Address {
	out := make([]mime.Address, 0, len(list))
	for _, a := range list {
		out = append(out, mime.Address{Name: a.Name, Email: a.Email})
	}
	return out
}
