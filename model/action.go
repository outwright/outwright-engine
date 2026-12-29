// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// ActionKind is what a change does.
type ActionKind string

// The kinds of change.
const (
	ActionSetRead    ActionKind = "setRead"
	ActionSetFlagged ActionKind = "setFlagged"
	// ActionMove moves to the account's folder of a kind.
	ActionMove ActionKind = "move"
	// ActionMoveTo moves to one folder.
	ActionMoveTo    ActionKind = "moveTo"
	ActionDelete    ActionKind = "delete"
	ActionSend      ActionKind = "send"
	ActionSaveDraft ActionKind = "saveDraft"
	// ActionFileSent files a message the server took for sending: its copy (the row, now in Sent)
	// goes to the server's Sent once, and the draft it was sent from leaves the server's Drafts.
	// Queued by the store when a send has gone, never by the owner.
	ActionFileSent ActionKind = "fileSent"
	// ActionCreateFolder, ActionRenameFolder (a move too) and ActionDeleteFolder are folder
	// changes: about a folder, not a message (Folder, never Message).
	ActionCreateFolder ActionKind = "createFolder"
	ActionRenameFolder ActionKind = "renameFolder"
	ActionDeleteFolder ActionKind = "deleteFolder"
)

var actionKinds = []ActionKind{
	ActionSetRead, ActionSetFlagged, ActionMove, ActionMoveTo, ActionDelete, ActionSend,
	ActionSaveDraft, ActionFileSent, ActionCreateFolder, ActionRenameFolder, ActionDeleteFolder,
}

// folderKinds are the folder changes.
var folderKinds = []ActionKind{ActionCreateFolder, ActionRenameFolder, ActionDeleteFolder}

// FolderPath is a folder a folder change takes along, as it was when the change was made.
type FolderPath struct {
	ID          FolderID `json:"id"`
	Path        string   `json:"path"`
	IsFavorite  bool     `json:"isFavorite,omitempty"`
	UIDValidity uint32   `json:"uidValidity,omitempty"`
}

// Action is a change the owner made that the server has still to hear of.
type Action struct {
	Kind ActionKind `json:"kind"`
	// Message is the message it is about; for a send, the draft.
	Message MessageID `json:"message"`
	// On is setRead's and setFlagged's value.
	On bool `json:"on,omitempty"`
	// ToKind is move's destination.
	ToKind FolderKind `json:"toKind,omitempty"`
	// ToFolder is moveTo's destination.
	ToFolder FolderID `json:"toFolder,omitempty"`
	// Report is what a move tells the server of the message (junk, phishing, not junk); none for
	// most moves.
	Report Report `json:"report,omitempty"`
	// Folder is a folder change's folder; From and To a rename's wire paths, before and after; Paths
	// a delete's folders (the folder and those under it), as they were.
	Folder FolderID     `json:"folder,omitempty"`
	From   string       `json:"from,omitempty"`
	To     string       `json:"to,omitempty"`
	Paths  []FolderPath `json:"paths,omitempty"`
	// HoldUntil is when a send may go, in Unix seconds: the owner may take it back until then
	// (Undo send). 0 holds nothing.
	HoldUntil int64 `json:"holdUntil,omitempty"`
}

// CreateFolder makes a folder made here on the server.
func CreateFolder(f FolderID) Action { return Action{Kind: ActionCreateFolder, Folder: f} }

// RenameFolder renames (or moves) a folder on the server, from one wire path to another.
func RenameFolder(f FolderID, from, to string) Action {
	return Action{Kind: ActionRenameFolder, Folder: f, From: from, To: to}
}

// DeleteFolder deletes a folder and those under it on the server.
func DeleteFolder(f FolderID, paths []FolderPath) Action {
	return Action{Kind: ActionDeleteFolder, Folder: f, Paths: paths}
}

// MaxHold is the longest a send is held: a release time further ahead (the clock went back, a
// stored time gone wrong) holds nothing, so no send is stuck.
const MaxHold = 60 * time.Second

// HeldAt is whether the action is a send still held at now.
func (a Action) HeldAt(now time.Time) bool {
	if a.Kind != ActionSend || a.HoldUntil <= 0 {
		return false
	}
	at := now.Unix()
	if at < 0 {
		return false
	}
	// Both are positive here, so the difference cannot overflow.
	left := a.HoldUntil - at
	return left > 0 && left <= int64(MaxHold/time.Second)
}

// IsFolderChange is whether the action is about a folder rather than a message.
func (a Action) IsFolderChange() bool { return slices.Contains(folderKinds, a.Kind) }

// SetRead marks a message read or unread.
func SetRead(m MessageID, on bool) Action { return Action{Kind: ActionSetRead, Message: m, On: on} }

// SetFlagged flags or unflags a message.
func SetFlagged(m MessageID, on bool) Action {
	return Action{Kind: ActionSetFlagged, Message: m, On: on}
}

// Move moves a message to its account's folder of a kind.
func Move(m MessageID, to FolderKind) Action { return Action{Kind: ActionMove, Message: m, ToKind: to} }

// MoveReported moves a message to its account's folder of a kind and tells the server it is
// junk, phishing or not junk; where it is there already, only the report is sent.
func MoveReported(m MessageID, to FolderKind, r Report) Action {
	return Action{Kind: ActionMove, Message: m, ToKind: to, Report: r}
}

// MoveTo moves a message to a folder.
func MoveTo(m MessageID, to FolderID) Action {
	return Action{Kind: ActionMoveTo, Message: m, ToFolder: to}
}

// Delete deletes a message.
func Delete(m MessageID) Action { return Action{Kind: ActionDelete, Message: m} }

// Send sends a draft.
func Send(draft MessageID) Action { return Action{Kind: ActionSend, Message: draft} }

// SaveDraft saves a draft to the server.
func SaveDraft(m MessageID) Action { return Action{Kind: ActionSaveDraft, Message: m} }

// FileSent files the copy of a sent message.
func FileSent(m MessageID) Action { return Action{Kind: ActionFileSent, Message: m} }

// Target is the message the action is about.
func (a Action) Target() MessageID { return a.Message }

// ErrInvalidAction is an action that makes no sense, such as a stored one that was damaged.
var ErrInvalidAction = errors.New("model: invalid action")

// Validate is whether the action makes sense: a known kind, a message, and a destination for a
// move.
func (a Action) Validate() error {
	if !slices.Contains(actionKinds, a.Kind) {
		return fmt.Errorf("%w: kind %q", ErrInvalidAction, a.Kind)
	}
	if a.IsFolderChange() {
		switch {
		case a.Folder <= 0:
			return fmt.Errorf("%w: folder %d", ErrInvalidAction, a.Folder)
		case a.Kind == ActionRenameFolder && (a.From == "" || a.To == ""):
			return fmt.Errorf("%w: a rename without its paths", ErrInvalidAction)
		case a.Kind == ActionDeleteFolder && len(a.Paths) == 0:
			return fmt.Errorf("%w: a delete without its folders", ErrInvalidAction)
		}
		return nil
	}
	if a.Message <= 0 {
		return fmt.Errorf("%w: message %d", ErrInvalidAction, a.Message)
	}
	if a.Kind == ActionMove && !a.ToKind.Valid() {
		return fmt.Errorf("%w: move to %q", ErrInvalidAction, a.ToKind)
	}
	if a.Kind == ActionMoveTo && a.ToFolder <= 0 {
		return fmt.Errorf("%w: move to folder %d", ErrInvalidAction, a.ToFolder)
	}
	if a.Report != "" && (!a.Report.Valid() || (a.Kind != ActionMove && a.Kind != ActionMoveTo)) {
		return fmt.Errorf("%w: report %q on %s", ErrInvalidAction, a.Report, a.Kind)
	}
	return nil
}

// DecodeAction reads an action as the queue stores it, and checks it.
func DecodeAction(b []byte) (Action, error) {
	var a Action
	if err := json.Unmarshal(b, &a); err != nil {
		return Action{}, fmt.Errorf("%w: %v", ErrInvalidAction, err)
	}
	if err := a.Validate(); err != nil {
		return Action{}, err
	}
	return a, nil
}

// SendRefusal is why the server refused a message for good. It stays in Drafts with this reason,
// and is not tried again until the owner sends it again.
type SendRefusal string

// The refusals.
const (
	// RecipientRefused: the server would not take one of the recipients.
	RecipientRefused SendRefusal = "recipientRefused"
	// MessageRefused: the server would not take the message (too large, refused by policy).
	MessageRefused SendRefusal = "messageRefused"
	// InvalidRecipient: a recipient is not an address the message can go to.
	InvalidRecipient SendRefusal = "invalidRecipient"
	// AddressNeedsSMTPUTF8: an address has non-ASCII characters before the @, and the server
	// cannot send it (no SMTPUTF8).
	AddressNeedsSMTPUTF8 SendRefusal = "addressNeedsSMTPUTF8"
	// ProtectionUnavailable: the message asks for a protection that is not here, or that was not
	// chosen for these recipients.
	ProtectionUnavailable SendRefusal = "protectionUnavailable"
	// ProtectionKeyMissing: the protection needs something of a recipient that is missing.
	ProtectionKeyMissing SendRefusal = "protectionKeyMissing"
	// DraftUnreadable: the draft held can't be made into a message to send.
	DraftUnreadable SendRefusal = "draftUnreadable"
	// SenderUnknown: the draft goes out from an address the account no longer sends from.
	SenderUnknown SendRefusal = "senderUnknown"
	// ProtectedTooLarge: a signed or encrypted message too large for the one request its MIME can
	// go in (Graph); it can't be rebuilt in another form without breaking its protection.
	ProtectedTooLarge SendRefusal = "protectedTooLarge"
	// ProtectedBcc: a signed or encrypted message with Bcc recipients, whose protection makes a
	// copy of its own for each, which the account can't send (Graph takes one submission).
	ProtectedBcc SendRefusal = "protectedBcc"
	// MaybeSent: the server's answer to the send was lost and the message may have gone, but it
	// never showed in the server's Outbox or Sent Items; it is not sent again unasked, as it may
	// have reached its recipients.
	MaybeSent SendRefusal = "maybeSent"
	// SubmissionOff: a message only SMTP submission can carry (a signed or encrypted one too large
	// for Graph), from a mailbox with SMTP sign-in turned off; the owner turns SMTP on for it.
	SubmissionOff SendRefusal = "submissionOff"
	// SubmissionNotGranted: a message only SMTP submission can carry, from an account whose
	// sign-in never consented to it; the owner signs in again.
	SubmissionNotGranted SendRefusal = "submissionNotGranted"
)

// Valid is whether r is one of the refusals.
func (r SendRefusal) Valid() bool {
	switch r {
	case RecipientRefused, MessageRefused, InvalidRecipient, AddressNeedsSMTPUTF8,
		ProtectionUnavailable, ProtectionKeyMissing, DraftUnreadable, SenderUnknown, ProtectedTooLarge,
		ProtectedBcc, MaybeSent, SubmissionOff, SubmissionNotGranted:
		return true
	}
	return false
}
