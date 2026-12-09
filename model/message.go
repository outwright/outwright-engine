// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import "time"

// Address is a mailbox: a display name, possibly empty, and an address.
type Address struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

// InboxClass is which of the Inbox's two lists a message is in.
type InboxClass string

// The Inbox's lists.
const (
	InboxFocused InboxClass = "focused"
	InboxOther   InboxClass = "other"
)

// MessageRow is one message as the lists show it. The body is kept apart.
type MessageRow struct {
	ID        MessageID
	Account   AccountID
	Folder    FolderID
	UID       uint32
	Thread    ThreadID
	From      Address
	To, Cc    []Address
	Subject   string
	Preview   string
	Date      time.Time
	IsRead    bool
	IsFlagged bool
	// IsPhishing: the server marks it phishing (the keyword $Phishing), or the owner reported it so.
	IsPhishing    bool
	HasAttachment bool
	IsInvitation  bool
	InboxClass    InboxClass
	HasBody       bool
	// AwaitsBody, on a row a sync stores, is that the sync fetches its body ahead: the store leaves
	// it out of search until its body is here (never stored, never read back).
	AwaitsBody  bool
	ThreadCount int
	// MessageIDHeader is the Message-ID header as sent, "" when there is none.
	MessageIDHeader string
	// EmailID is the server's id of the mail across its folders ("gm:" Gmail's X-GM-MSGID, "oid:"
	// RFC 8474's EMAILID), "" when the server gives none: one mail in two folders is shown once.
	// Written, not read back.
	EmailID string
	// NotSent is why the server refused a draft for good; "" for everything else.
	NotSent SendRefusal
	// References are the Message-IDs it answers (References and In-Reply-To), as read from the
	// server: kept by the store to join threads, not read back.
	References []string
	// IsProtected: the message was protected from readers on the way, and the subject and preview
	// shown are the opened message's, kept apart from what the server holds.
	IsProtected bool
	// IsDecrypted: a protected message that was opened; what it shows (even nothing) is its own.
	IsDecrypted bool
	// Size is the message's size in bytes as its server gave it (RFC822.SIZE); 0 when not known.
	Size int
	// Keywords are the keywords it carries on the server ($Junk, $Phishing, …), \Seen and
	// \Flagged left out (IsRead, IsFlagged).
	Keywords []string
	// Header is its header block as the server sent it, the outer one of a protected message:
	// written, not read back (the store's Header reads it).
	Header []byte
}

// OlderMail is what asking the servers for older mail of a list came to.
type OlderMail int

// The outcomes of asking for older mail.
const (
	// OlderMore: some came, and a server may have more.
	OlderMore OlderMail = iota
	// OlderNoneLeft: every server has given all it has.
	OlderNoneLeft
	// OlderFailed: no server could be asked (offline, no password); try again later, not at once.
	OlderFailed
)
