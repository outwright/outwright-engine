// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
)

// ErrNotAMessage: the attachment asked for as a message is no message.
var ErrNotAMessage = errors.New("mail: the attachment is no message")

// MaxAttachedDepth is how deep messages attached to attached messages are opened.
const MaxAttachedDepth = 8

// OpenAttached reads a message attached to the message id as a message: path is the attachment's
// number in the message (as Open numbers them), then in each attached message the number of the
// message attached to it, as OpenAttached numbers its parts. Its row carries the people, subject
// and date the attached message gives, the account of id, and id; it is in no folder.
func (c *Coordinator) OpenAttached(ctx context.Context, id model.MessageID, path []int) (Opened, error) {
	row, m, err := c.attached(ctx, id, path)
	if err != nil {
		return Opened{}, err
	}
	o := Opened{ReplyTo: modelAddresses(m.ReplyTo), Bcc: modelAddresses(m.Bcc)}
	o.Row = model.MessageRow{ID: row.ID, Account: row.Account, To: modelAddresses(m.To), Cc: modelAddresses(m.Cc),
		Subject: m.Subject, Date: m.Date, IsRead: true}
	if len(m.From) > 0 {
		o.Row.From = modelAddress(m.From[0])
	}
	o.Text = m.TextBody
	if !m.HasText && m.HasHTML {
		o.Text = mime.Text(m.HTMLBody)
	}
	if len(o.Text) > maxOpenedText {
		o.Text, o.TextShortened = prefix(o.Text, maxOpenedText), true
	}
	if m.HasHTML && len(m.HTMLBody) <= maxOpenedHTML {
		o.HTML = m.HTMLBody
	}
	for _, a := range m.Attachments {
		o.Parts = append(o.Parts, partOf(a))
	}
	for _, h := range m.RawHeaders {
		if len(o.Headers) == maxHeaderFields {
			break
		}
		o.Headers = append(o.Headers, model.HeaderField{Name: h.Name, Value: h.Value})
	}
	return o, nil
}

// AttachedPart is the attachment at index of the message attached at path (OpenAttached), and its
// bytes.
func (c *Coordinator) AttachedPart(ctx context.Context, id model.MessageID, path []int, index int) (Part, []byte, error) {
	_, m, err := c.attached(ctx, id, path)
	if err != nil {
		return Part{}, nil, err
	}
	if index < 0 || index >= len(m.Attachments) {
		return Part{}, nil, ErrNoSuchPart
	}
	a := m.Attachments[index]
	return partOf(a), a.Data, nil
}

// attached is the message id's row and the message attached at path, read: once for the
// attachment's bytes as they are (attachedCache), so its pictures read one by one parse it once.
func (c *Coordinator) attached(ctx context.Context, id model.MessageID, path []int) (model.MessageRow, mime.Message, error) {
	if len(path) == 0 || len(path) > MaxAttachedDepth {
		return model.MessageRow{}, mime.Message{}, ErrNoSuchPart
	}
	row, err := c.Message(ctx, id)
	if err != nil {
		return model.MessageRow{}, mime.Message{}, err
	}
	part, data, err := c.Attachment(ctx, id, path[0])
	if err != nil {
		return model.MessageRow{}, mime.Message{}, err
	}
	if m, ok := c.attachedRead.get(id, path, data); ok {
		return row, m, nil
	}
	m, err := asMessage(part.Name, part.Type, data)
	if err != nil {
		return model.MessageRow{}, mime.Message{}, err
	}
	for _, at := range path[1:] {
		if at < 0 || at >= len(m.Attachments) {
			return model.MessageRow{}, mime.Message{}, ErrNoSuchPart
		}
		a := m.Attachments[at]
		if m, err = asMessage(a.Filename, a.MIMEType, a.Data); err != nil {
			return model.MessageRow{}, mime.Message{}, err
		}
	}
	c.attachedRead.put(id, path, data, m)
	return row, m, nil
}

// IsAttachedMessage is whether an attachment of this name and type is a message: by its type
// (message/rfc822 or message/global), or a .eml name under a type that says nothing of the bytes.
func IsAttachedMessage(name, kind string) bool {
	bare, _, _ := strings.Cut(strings.ToLower(kind), ";")
	switch strings.TrimSpace(bare) {
	case "message/rfc822", "message/global":
		return true
	case "", "application/octet-stream", "application/unknown", "binary/octet-stream":
		return strings.EqualFold(filepath.Ext(name), ".eml")
	}
	return false
}

// asMessage is an attachment's bytes read as a message, when it is one (IsAttachedMessage) and
// they read as one.
func asMessage(name, kind string, data []byte) (mime.Message, error) {
	if !IsAttachedMessage(name, kind) {
		return mime.Message{}, ErrNotAMessage
	}
	m, err := mime.Parse(data, mime.DefaultLimits())
	if err != nil {
		return mime.Message{}, ErrNotAMessage
	}
	return m, nil
}

// attachedKept is how many attached messages read are kept (attachedCache).
const attachedKept = 2

// attachedCache keeps the last attached messages read, each by its message, its path and the bytes
// of the attachment it was read from (the message's attachment at the path's first step).
type attachedCache struct {
	mu      sync.Mutex
	entries []attachedEntry
}

type attachedEntry struct {
	id   model.MessageID
	path []int
	from []byte
	read mime.Message
}

// get is the message kept for id and path, when it was read from these bytes.
func (k *attachedCache) get(id model.MessageID, path []int, from []byte) (mime.Message, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, e := range k.entries {
		if e.id == id && slices.Equal(e.path, path) && bytes.Equal(e.from, from) {
			return e.read, true
		}
	}
	return mime.Message{}, false
}

// put keeps the message read for id and path, the oldest let go of past attachedKept.
func (k *attachedCache) put(id model.MessageID, path []int, from []byte, read mime.Message) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.entries = slices.DeleteFunc(k.entries, func(e attachedEntry) bool { return e.id == id && slices.Equal(e.path, path) })
	k.entries = append(k.entries, attachedEntry{id: id, path: slices.Clone(path), from: from, read: read})
	if len(k.entries) > attachedKept {
		k.entries = k.entries[len(k.entries)-attachedKept:]
	}
}
