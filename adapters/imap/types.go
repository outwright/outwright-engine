// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package imap

import (
	"strings"
	"time"
)

// FolderRole is what a folder is for.
type FolderRole string

// The roles, as the app stores them.
const (
	RoleInbox   FolderRole = "inbox"
	RoleSent    FolderRole = "sent"
	RoleDrafts  FolderRole = "drafts"
	RoleTrash   FolderRole = "trash"
	RoleJunk    FolderRole = "junk"
	RoleArchive FolderRole = "archive"
	RoleOther   FolderRole = "other"
	// RoleAll, RoleFlagged and RoleImportant are RFC 6154's \All, \Flagged and \Important:
	// what they are to an account is the mail service's to say (Gmail's All Mail is its archive).
	RoleAll       FolderRole = "all"
	RoleFlagged   FolderRole = "flagged"
	RoleImportant FolderRole = "important"
)

// Folder is a folder as LIST describes it.
type Folder struct {
	Path       string
	Name       string
	Role       FolderRole
	Selectable bool
	Delimiter  string // "" when the server has none
	// RoleByName: the role comes from the folder's name, the server giving no special use.
	RoleByName bool
}

// FolderStatus is what SELECT says of a folder.
type FolderStatus struct {
	UIDValidity   uint32
	UIDNext       uint32
	Exists        int
	HighestModSeq uint64 // 0 when the server keeps none
	// PermanentFlags is what the SELECT's PERMANENTFLAGS listed (at most maxPermanentFlags), and
	// PermanentFlagsSent whether it came at all.
	PermanentFlags     []string
	PermanentFlagsSent bool
}

// maxPermanentFlags bounds the PERMANENTFLAGS kept of a SELECT.
const maxPermanentFlags = 100

// Keeps is whether a keyword set on the folder's messages stays: the server sent no
// PERMANENTFLAGS (RFC 9051 › 7.1: then all flags can be changed permanently), or its list holds
// \* or the keyword, in any case.
func (s FolderStatus) Keeps(keyword string) bool {
	if !s.PermanentFlagsSent {
		return true
	}
	for _, f := range s.PermanentFlags {
		if f == `\*` || strings.EqualFold(f, keyword) {
			return true
		}
	}
	return false
}

// ResyncMode is how a folder can be brought up to date.
type ResyncMode int

// The resync modes.
const (
	ResyncNone ResyncMode = iota
	ResyncCondStore
	ResyncQResync
)

// QResyncPoint is where a folder was last seen in step: a QRESYNC SELECT asks what changed since.
type QResyncPoint struct {
	UIDValidity uint32
	ModSeq      uint64
	// Known is the span of uids held; the server answers only for these. Nil asks about all.
	Known *[2]uint32
}

// ResyncChanges are what a QRESYNC SELECT reported.
type ResyncChanges struct {
	Vanished [][2]uint32
	Flags    map[uint32][]string
}

// MessageSummary is what a message list needs of a message, without its body.
type MessageSummary struct {
	UID           uint32
	Flags         []string
	InternalDate  time.Time
	Size          int
	Headers       []byte
	PartialText   []byte
	CalendarParts []CalendarPartOutline
	// Structured is whether the server gave the message's BODYSTRUCTURE; HasFile is then whether
	// it carries a file.
	Structured, HasFile bool
	// EmailID is the mail's id across folders: "gm:" and Gmail's X-GM-MSGID, else "oid:" and RFC
	// 8474's EMAILID; "" when the server gave neither.
	EmailID string
	// PreviewPart is the HTML part the message's preview is made from, when BODYSTRUCTURE shows
	// one and no text part; nil otherwise.
	PreviewPart *PreviewPart
	// Structure is every single part BODYSTRUCTURE names, by section; none when it was not given.
	Structure []StructurePart
	// Keywords are the flags that are keywords ($Junk, $Phishing, …), the system flags left out.
	Keywords []string
	// Whole is the message whole when it came with its summary (a small message: see whole);
	// nil otherwise, and the body is fetched.
	Whole []byte
}

// PreviewPart is an HTML part as BODYSTRUCTURE describes it: its section (RFC 3501 §6.4.5), charset
// and transfer encoding, and, when the summary's sample of the body held none of its text, the
// start of the part, fetched again (previewStart bytes); Start is nil otherwise.
type PreviewPart struct {
	Section, Charset, Encoding string
	Start                      []byte
}

// Namespace is the personal namespace (RFC 2342).
type Namespace struct {
	Prefix    string
	Delimiter string // "" when the server has none
}

// CalendarPartOutline is a text/calendar part as BODYSTRUCTURE describes it: its method
// parameter, "" when it has none.
type CalendarPartOutline struct {
	Method string
}
