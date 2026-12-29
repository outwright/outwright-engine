// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graphserver

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	mimetype "mime"
	"mime/multipart"
	netmail "net/mail"
	"slices"
	"strings"
	"time"
)

// Sends, drafts and uploads.

// mimeLimit is the largest MIME body (base64) a message is made of.
const mimeLimit = 4_000_000

// upload is an upload session: the message and attachment it fills, and what arrived so far.
type upload struct {
	message string
	file    MailAttachment
	size    int
}

// HoldSentCopies has every send's copy show in no folder (neither the Outbox nor Sent Items)
// until ReleaseSentCopies, as when Graph has taken a message but not yet filed it anywhere.
func (s *Server) HoldSentCopies() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.copiesHeld = true
}

// ReleaseSentCopies files the copies held in Sent Items, and files later ones at once.
func (s *Server) ReleaseSentCopies() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.copiesHeld = false
	for _, m := range s.heldCopies {
		if sent := s.sentFolder(); sent != nil {
			s.mailChange++
			m.folder, m.change = sent.id, s.mailChange
			s.messages = append(s.messages, m)
		}
	}
	s.heldCopies = nil
}

// FailAfterNextSend makes the next send carried out and then answer f, as a server failing after
// it took the message.
func (s *Server) FailAfterNextSend(f Failure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterSend = &f
}

// file files a send's copy: held, or in the Outbox or Sent Items.
func (s *Server) file(m *heldMail) {
	if s.copiesHeld {
		s.messages = slices.DeleteFunc(s.messages, func(o *heldMail) bool { return o == m })
		s.heldCopies = append(s.heldCopies, m)
		return
	}
	if sent := s.sentFolder(); sent != nil {
		s.mailChange++
		m.folder, m.change = sent.id, s.mailChange
		if !slices.Contains(s.messages, m) {
			s.messages = append(s.messages, m)
		}
	}
}

// LoseNextSend makes the next send (sendMail, or a draft's send) reach nothing: it is neither
// carried out nor answered, as when the connection drops on the way.
func (s *Server) LoseNextSend() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loseSend = true
}

// SendsWaitInOutbox has every send's copy wait in the Outbox from now on, as Graph's does before
// it has passed it to Sent Items.
func (s *Server) SendsWaitInOutbox() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outboxHolds = true
}

// sentFolder is where a send's copy goes: Sent Items, or the Outbox while sends wait there.
func (s *Server) sentFolder() *heldFolder {
	if s.outboxHolds {
		return s.mailFolder("outbox")
	}
	return s.mailFolder("sentitems")
}

// UploadsOn makes upload sessions name https://host/upload/<key> (for a test client that carries
// that host to the fake).
func (s *Server) UploadsOn(host string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uploadHost = host
}

// RefuseNextSend makes the next send (sendMail, or a draft's send) answer f and send nothing
// (several queue up).
func (s *Server) RefuseNextSend(f Failure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuseSend = append(s.refuseSend, f)
}

// refusedSend is the first refusal queued for a send, taken off the queue.
func (s *Server) refusedSend() (response, bool) {
	if len(s.refuseSend) == 0 {
		return response{}, false
	}
	f := s.refuseSend[0]
	s.refuseSend = s.refuseSend[1:]
	return failed(f), true
}

// Sent is everything sent, oldest first.
func (s *Server) Sent() []SentMail {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sent)
}

// fromMIME is a message as Graph makes it from MIME: its fields read from the headers.
func fromMIME(data []byte) MailMessage {
	m := MailMessage{MIME: data, Received: time.Now().UTC()}
	parsed, err := netmail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return m
	}
	h := parsed.Header
	m.Subject, m.InternetMessageID = h.Get("Subject"), h.Get("Message-ID")
	list := func(name string) []string {
		var out []string
		addresses, _ := h.AddressList(name)
		for _, a := range addresses {
			out = append(out, a.Address)
		}
		return out
	}
	if from := list("From"); len(from) > 0 {
		m.From = from[0]
	}
	m.To, m.Cc, m.Bcc = list("To"), list("Cc"), list("Bcc")
	m.Attachments = mimeAttachments(h.Get("Content-Type"), parsed.Body)
	m.HasAttachments = len(m.Attachments) > 0
	return m
}

// mimeAttachments is the named parts of a multipart body, one level deep, decoded from base64 as
// Graph makes a posted MIME message's file attachments.
func mimeAttachments(contentType string, body io.Reader) []MailAttachment {
	kind, params, err := mimetype.ParseMediaType(contentType)
	if err != nil || !strings.HasPrefix(kind, "multipart/") || params["boundary"] == "" {
		return nil
	}
	var out []MailAttachment
	r := multipart.NewReader(body, params["boundary"])
	for {
		p, err := r.NextRawPart()
		if err != nil {
			return out
		}
		partType, partParams, _ := mimetype.ParseMediaType(p.Header.Get("Content-Type"))
		name := partParams["name"]
		if name == "" {
			continue
		}
		raw, err := io.ReadAll(p)
		if err != nil {
			return out
		}
		data := raw
		if strings.EqualFold(p.Header.Get("Content-Transfer-Encoding"), "base64") {
			clean := strings.Map(func(r rune) rune {
				if r == '\r' || r == '\n' || r == ' ' || r == '\t' {
					return -1
				}
				return r
			}, string(raw))
			if data, err = base64.StdEncoding.DecodeString(clean); err != nil {
				continue
			}
		}
		out = append(out, MailAttachment{Name: name, ContentType: partType, Data: data})
	}
}

// addresses is a Graph recipient list's addresses.
func addresses(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, item := range list {
		r, _ := item.(map[string]any)
		e, _ := r["emailAddress"].(map[string]any)
		if a, _ := e["address"].(string); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// fileAttachment is a fileAttachment's JSON as an attachment; false when its bytes are not base64.
func fileAttachment(v any) (MailAttachment, bool) {
	a, _ := v.(map[string]any)
	name, _ := a["name"].(string)
	contentType, _ := a["contentType"].(string)
	encoded, _ := a["contentBytes"].(string)
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return MailAttachment{}, false
	}
	return MailAttachment{Name: name, ContentType: contentType, Data: data}, true
}

// createDraft makes a draft in folder from MIME or from JSON.
func (s *Server) createDraft(r Request, folder string) response {
	f := s.mailFolder(folder)
	if f == nil {
		return status(404)
	}
	m := MailMessage{IsDraft: true, Received: time.Now().UTC()}
	if mime, isMime := isMIME(r); isMime {
		// Graph takes no request body past 4 MB: a larger message goes another way.
		if len(r.Body) > mimeLimit {
			return failed(Failure{Status: 413, Code: "ErrorMessageSizeExceeded"})
		}
		m = fromMIME(mime)
		m.IsDraft = true
	} else {
		body, isObject := parseObject(r.Body)
		if !isObject {
			return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"})
		}
		m.Subject, _ = body["subject"].(string)
		if b, isBody := body["body"].(map[string]any); isBody {
			m.Body, _ = b["content"].(string)
		}
		m.InternetMessageID, _ = body["internetMessageId"].(string)
		m.To, m.Cc, m.Bcc = addresses(body["toRecipients"]), addresses(body["ccRecipients"]), addresses(body["bccRecipients"])
		if from := addresses([]any{body["from"]}); len(from) == 1 {
			m.From = from[0]
		}
		list, _ := body["attachments"].([]any)
		for _, item := range list {
			a, isFile := fileAttachment(item)
			if !isFile {
				return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"})
			}
			m.Attachments = append(m.Attachments, a)
		}
	}
	s.mailCounter++
	s.mailChange++
	held := &heldMail{id: fmt.Sprintf("message-%d", s.mailCounter), folder: f.id, change: s.mailChange, MailMessage: m}
	s.messages = append(s.messages, held)
	return ok(messageObject(held, ""), 201)
}

// uploadChunk takes one PUT of an upload session: its Content-Range must start where the last
// ended; the last chunk attaches the file.
func (s *Server) uploadChunk(r Request, key string) response {
	u := s.uploads[key]
	if u == nil || r.Method != "PUT" {
		return status(404)
	}
	var from, to, total int
	if _, err := fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/%d", &from, &to, &total); err != nil ||
		from != len(u.file.Data) || to-from+1 != len(r.Body) || total != u.size || to >= total {
		return failed(Failure{Status: 416, Code: "InvalidRange"})
	}
	u.file.Data = append(u.file.Data, r.Body...)
	if len(u.file.Data) < u.size {
		return ok(map[string]any{"nextExpectedRanges": []string{fmt.Sprintf("%d-", len(u.file.Data))}}, 200)
	}
	delete(s.uploads, key)
	if m := s.message(u.message); m != nil {
		m.Attachments = append(m.Attachments, u.file)
	}
	return response{status: 201}
}
