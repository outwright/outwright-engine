// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

// FolderKind is what a folder is for. The values are the IMAP adapter's folder roles.
type FolderKind string

// The folder kinds.
const (
	FolderInbox   FolderKind = "inbox"
	FolderSent    FolderKind = "sent"
	FolderDrafts  FolderKind = "drafts"
	FolderTrash   FolderKind = "trash"
	FolderJunk    FolderKind = "junk"
	FolderArchive FolderKind = "archive"
	FolderOther   FolderKind = "other"
)

// Valid is whether k is one of the folder kinds.
func (k FolderKind) Valid() bool {
	switch k {
	case FolderInbox, FolderSent, FolderDrafts, FolderTrash, FolderJunk, FolderArchive, FolderOther:
		return true
	}
	return false
}

// Folder is a mail folder of an account.
type Folder struct {
	ID          FolderID
	Account     AccountID
	Path        string
	Name        string
	Kind        FolderKind
	UIDValidity uint32
	// HighestModSeq is where the folder was last in step with the server (RFC 7162), 0 when the
	// server keeps none or the folder has not been synced.
	HighestModSeq uint64
	// Unread is filled by the store from the messages it holds.
	Unread     int
	IsFavorite bool
	// Delimiter is the server's hierarchy delimiter ("/", "."), "" where the folder stands alone.
	Delimiter string
}
