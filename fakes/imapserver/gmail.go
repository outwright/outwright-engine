// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imapserver

import "strconv"

// Gmail's folders, as Gmail lists them (the spike of 2026-11-25).
const (
	gmailAllMail   = "[Gmail]/All Mail"
	gmailBin       = "[Gmail]/Bin"
	gmailDrafts    = "[Gmail]/Drafts"
	gmailSentMail  = "[Gmail]/Sent Mail"
	gmailSpam      = "[Gmail]/Spam"
	gmailStarred   = "[Gmail]/Starred"
	gmailImportant = "[Gmail]/Important"
)

// GmailSentMail and GmailAllMail are Gmail's Sent Mail and All Mail, for a test to look in.
const (
	GmailSentMail = gmailSentMail
	GmailAllMail  = gmailAllMail
	GmailBin      = gmailBin
)

// gmailOutsideAllMail are the folders whose messages All Mail leaves out.
var gmailOutsideAllMail = map[string]bool{gmailBin: true, gmailSpam: true}

// BeGmail makes the server Gmail: X-GM-EXT-1 with X-GM-MSGID, the [Gmail] folders with their
// special uses, and labels as Gmail keeps them: a message in any label is in All Mail too; moving
// it out of a label to All Mail takes only that label away; moving it to the Bin or Spam takes it
// out of every other folder.
func (s *Server) BeGmail() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gmail = true
	s.delimiter = "/"
	s.addFolder("[Gmail]", `\Noselect`)
	for _, f := range []struct{ path, use string }{
		{gmailAllMail, `\All`}, {gmailBin, `\Trash`}, {gmailDrafts, `\Drafts`}, {gmailSentMail, `\Sent`},
		{gmailSpam, `\Junk`}, {gmailStarred, `\Flagged`}, {gmailImportant, `\Important`},
	} {
		s.addFolder(f.path, f.use)
	}
}

// OfferObjectID makes the server offer OBJECTID (RFC 8474), each message's EMAILID kept across
// folders.
func (s *Server) OfferObjectID() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objectID = true
}

// EmailID is the id across folders of the message uid in path; 0 when there is none.
func (s *Server) EmailID(path string, uid uint32) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.folders[key(path)]; f != nil {
		for _, m := range f.messages {
			if m.uid == uid {
				return m.emailID
			}
		}
	}
	return 0
}

// idItem is the FETCH item of the message's id across folders, when the server offers it.
func (s *Server) idItem(item string, m stored) []byte {
	switch {
	case item == "X-GM-MSGID" && s.gmail:
		return []byte("X-GM-MSGID " + strconv.FormatUint(m.emailID, 10))
	case item == "EMAILID" && s.objectID:
		return []byte("EMAILID (M" + strconv.FormatUint(m.emailID, 16) + ")")
	}
	return nil
}

// findEmail is the uid of the message with emailID in path.
func (s *Server) findEmail(path string, emailID uint64) (uint32, bool) {
	f := s.folders[path]
	if f == nil {
		return 0, false
	}
	for _, m := range f.messages {
		if m.emailID == emailID {
			return m.uid, true
		}
	}
	return 0, false
}

// dropEverywhereBut takes the moved messages out of every folder but the one they went to: Gmail's
// Bin and Spam hold a message apart from every label. Only sessions idling in those folders are
// told; the session that moved them is told of its own folder by the move.
func (s *Server) dropEverywhereBut(_ int, destination string, moved []matched) {
	ids := map[uint64]bool{}
	for _, m := range moved {
		ids[m.message.emailID] = true
	}
	for _, path := range s.folderOrder {
		if path == destination {
			continue
		}
		s.removeMessages(-1, path, func(m stored) bool { return ids[m.emailID] })
	}
}

// AddLabel puts the message uid in path under label too, as one mail (its id kept), the label
// made when there is none.
func (s *Server) AddLabel(path string, uid uint32, label string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.folders[key(path)]
	if f == nil {
		return
	}
	if s.folders[key(label)] == nil {
		s.addFolder(label, "")
	}
	for _, m := range f.messages {
		if m.uid == uid {
			s.storeAs(m.data, m.flags, m.internalDate, key(label), m.emailID)
			return
		}
	}
}
