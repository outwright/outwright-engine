// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package graphserver

import (
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Changes to a message.

// isMIME is whether r's body is base64 MIME (text/plain), its bytes.
func isMIME(r Request) ([]byte, bool) {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "text/plain") {
		return nil, false
	}
	data, err := base64.StdEncoding.DecodeString(string(r.Body))
	return data, err == nil
}

// mailWrite carries out a write; the answer of a POST is dropped when DropAnswerOfNextPost asked.
func (s *Server) mailWrite(r Request, parts []string) response {
	n := len(parts)
	isSend := r.Method == "POST" && (n == 2 && parts[1] == "sendMail" || n == 4 && parts[1] == "messages" && parts[3] == "send")
	if isSend && s.loseSend {
		s.loseSend = false
		return response{drop: true}
	}
	a := s.mailWriteAnswer(r, parts)
	if isSend && s.afterSend != nil && a.status >= 200 && a.status < 300 {
		f := *s.afterSend
		s.afterSend = nil
		return failed(f)
	}
	if r.Method == "POST" && s.dropPost && a.status >= 200 && a.status < 300 {
		s.dropPost = false
		return response{drop: true}
	}
	return a
}

func (s *Server) mailWriteAnswer(r Request, parts []string) response {
	n := len(parts)
	method := r.Method
	switch {
	case method == "POST" && n == 2 && parts[1] == "sendMail":
		mime, isMime := isMIME(r)
		if !isMime {
			return failed(Failure{Status: 400, Code: "ErrorMimeContentInvalidBase64String"})
		}
		if refused, isRefused := s.refusedSend(); isRefused {
			return refused
		}
		s.sent = append(s.sent, SentMail{MIME: mime})
		// Graph files its own copy in Sent Items, through the Outbox.
		s.mailCounter++
		s.file(&heldMail{id: fmt.Sprintf("message-%d", s.mailCounter), MailMessage: fromMIME(mime)})
		return status(202)
	case method == "POST" && n == 2 && parts[1] == "messages":
		return s.createDraft(r, "drafts")
	case method == "POST" && n == 4 && parts[1] == "mailFolders" && parts[3] == "messages":
		return s.createDraft(r, parts[2])
	case method == "POST" && n == 2 && parts[1] == "mailFolders":
		return s.createFolder(r, "")
	case method == "POST" && n == 4 && parts[1] == "mailFolders" && parts[3] == "childFolders":
		f := s.mailFolder(parts[2])
		if f == nil {
			return status(404)
		}
		return s.createFolder(r, f.id)
	case parts[1] == "mailFolders" && n >= 3:
		return s.folderWrite(r, parts)
	case parts[1] == "messages" && n >= 3:
		return s.messageWrite(r, parts)
	}
	return status(405)
}

func (s *Server) messageWrite(r Request, parts []string) response {
	m := s.message(parts[2])
	if m == nil {
		return status(404)
	}
	n := len(parts)
	body := objectOf(r.Body)
	switch {
	case r.Method == "PATCH" && n == 3:
		if read, isBool := body["isRead"].(bool); isBool {
			m.IsRead = read
		}
		if flag, isFlag := body["flag"].(map[string]any); isFlag {
			m.Flagged = flag["flagStatus"] == "flagged"
		}
		for key, into := range map[string]*[]string{"toRecipients": &m.To, "ccRecipients": &m.Cc, "bccRecipients": &m.Bcc} {
			if v, given := body[key]; given {
				*into = addresses(v)
			}
		}
		s.mailChange++
		m.change = s.mailChange
		return ok(messageObject(m, ""), 200)
	case r.Method == "DELETE" && n == 3:
		s.mailChange++
		s.tombstones = append(s.tombstones, tombstone{id: m.id, folder: m.folder, change: s.mailChange, received: m.Received})
		s.messages = slices.DeleteFunc(s.messages, func(o *heldMail) bool { return o == m })
		return status(204)
	case r.Method == "POST" && n == 4 && parts[3] == "move":
		to, _ := body["destinationId"].(string)
		dest := s.mailFolder(to)
		if dest == nil {
			return status(404)
		}
		s.mailChange++
		s.tombstones = append(s.tombstones, tombstone{id: m.id, folder: m.folder, change: s.mailChange, received: m.Received})
		s.mailChange++
		m.folder, m.change = dest.id, s.mailChange
		if !immutable(r) {
			s.mailCounter++
			m.id = fmt.Sprintf("message-%d", s.mailCounter)
		}
		return ok(messageObject(m, ""), 201)
	case r.Method == "POST" && n == 4 && parts[3] == "reportMessage":
		if len(s.reportRefusals) > 0 {
			refused := s.reportRefusals[0]
			s.reportRefusals = s.reportRefusals[1:]
			return status(refused)
		}
		action, _ := body["ReportAction"].(string)
		move, _ := body["IsMessageMoveRequested"].(bool)
		s.reports = append(s.reports, MailReport{ID: m.id, Action: action, Move: move})
		return ok(messageObject(m, ""), 200)
	case r.Method == "POST" && n == 4 && parts[3] == "send":
		if !m.IsDraft {
			return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"})
		}
		if refused, isRefused := s.refusedSend(); isRefused {
			return refused
		}
		m.IsDraft = false
		// The draft leaves Drafts: its copy in Sent Items has another id.
		s.mailChange++
		s.tombstones = append(s.tombstones, tombstone{id: m.id, folder: m.folder, change: s.mailChange, received: m.Received})
		s.mailCounter++
		m.id = fmt.Sprintf("message-%d", s.mailCounter)
		s.file(m)
		s.sent = append(s.sent, SentMail{Message: m.MailMessage})
		return status(202)
	case r.Method == "POST" && n == 4 && parts[3] == "attachments":
		a, isFile := fileAttachment(body)
		if !isFile {
			return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"})
		}
		m.Attachments = append(m.Attachments, a)
		return ok(map[string]any{"id": fmt.Sprintf("attachment-%d", len(m.Attachments))}, 201)
	case r.Method == "POST" && n == 5 && parts[3] == "attachments" && parts[4] == "createUploadSession":
		item, _ := body["AttachmentItem"].(map[string]any)
		size, _ := item["size"].(float64)
		name, _ := item["name"].(string)
		contentType, _ := item["contentType"].(string)
		if size <= 0 || name == "" {
			return failed(Failure{Status: 400, Code: "ErrorInvalidRequest"})
		}
		if s.uploads == nil {
			s.uploads = map[string]*upload{}
		}
		s.mailCounter++
		key := strconv.Itoa(s.mailCounter)
		s.uploads[key] = &upload{message: m.id, file: MailAttachment{Name: name, ContentType: contentType}, size: int(size)}
		link := fmt.Sprintf("http://127.0.0.1:%s/upload/%s", s.port, key)
		if s.uploadHost != "" {
			link = "https://" + s.uploadHost + "/upload/" + key
		}
		return ok(map[string]any{"uploadUrl": link,
			"nextExpectedRanges": []string{"0-"}}, 201)
	}
	return status(405)
}
