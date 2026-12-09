// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import "github.com/outwright/outwright-engine/adapters/mime"

// MaxAttachmentBytes is the most bytes of attachments a message carries, the quote's pictures
// among them: the app's ComposeModel.maxAttachmentBytes.
const MaxAttachmentBytes = 25 << 20

// Attachment is a file the owner sends: its name, its media type and its bytes. ContentID is a
// picture's in the owner's own text, what its HTML's cid: names; the part is then written inline
// with it. "" for a file.
type Attachment struct {
	Name      string
	Type      string
	Data      []byte
	ContentID string
}

// attachmentBytes are the bytes of the attachments, the quote's pictures among them.
func (w *writer) attachmentBytes() int {
	n := 0
	for _, a := range w.files {
		n += len(a.Data)
	}
	if w.quote != nil {
		for _, a := range w.quote.inline {
			n += len(a.Data)
		}
	}
	return n
}

// attach adds a file, unless the attachments would grow past the limit.
func (w *writer) attach(a mime.Attachment) bool { return w.attachFrom(a, -1) }

// attachFrom is attach of the starting message's attachment at source (-1: one asked for).
func (w *writer) attachFrom(a mime.Attachment, source int) bool {
	if w.attachmentBytes()+len(a.Data) > w.limit {
		return false
	}
	w.files = append(w.files, a)
	w.sources = append(w.sources, source)
	return true
}

// attachAsked adds the files the request carries, each one or ErrTooLarge.
func (w *writer) attachAsked(list []Attachment) error {
	for _, a := range list {
		if !w.attach(mime.Attachment{Filename: a.Name, MIMEType: a.Type, Data: a.Data, ContentID: a.ContentID, Inline: a.ContentID != ""}) {
			return ErrTooLarge
		}
	}
	return nil
}

// attachOriginals adds the original's parts the quote does not show (a forward's files, a picture
// placed in a text message), as files when asFiles, and counts those that do not fit.
func (w *writer) attachOriginals(parts []mime.Attachment, shown []mime.Attachment, asFiles bool) {
	ids := map[string]bool{}
	for _, s := range shown {
		ids[s.ContentID] = true
	}
	for i, p := range parts {
		if p.ContentID != "" && ids[p.ContentID] {
			continue
		}
		if asFiles {
			p.Inline = false
		}
		if !w.attachFrom(p, i) {
			w.leftOut++
		}
	}
}
