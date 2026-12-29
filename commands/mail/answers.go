// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"time"

	"github.com/outwright/outwright-engine/model"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// The codes of one id's outcome, beside the protocol's own (not_found).
const (
	// CodeNoArchive: the message's account has no Archive folder.
	CodeNoArchive = "no_archive"
	// CodeNoFolder: the message's account has no such folder (a move's destination, the Trash).
	CodeNoFolder = "no_folder"
	// CodeUseDelete: a move to the Trash, which is a delete: mail.delete does it, under the
	// owner's delete rule.
	CodeUseDelete = "use_delete"
	// CodeFolderAmbiguous: the message's account has more than one folder of the name a move
	// gave; its path or id says which.
	CodeFolderAmbiguous = "folder_ambiguous"
)

// Address is a mailbox: a display name (someone else's text) and an address.
type Address struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

func address(a model.Address) Address { return Address{Name: a.Name, Email: a.Email} }

// maxAddresses is the most addresses of one list an answer carries; the rest are counted.
const maxAddresses = 50

// addresses is a list's first maxAddresses addresses and how many more it has.
func addresses(list []model.Address) ([]Address, int) {
	shown := list[:min(len(list), maxAddresses)]
	out := make([]Address, 0, len(shown))
	for _, a := range shown {
		out = append(out, address(a))
	}
	return out, len(list) - len(shown)
}

// FolderRow is one folder of mail.folders.
type FolderRow struct {
	ID      string `json:"id"`
	Account string `json:"account"`
	Name    string `json:"name"`
	// Path is the folder's whole path as the owner reads it, the account's delimiter between its
	// parts; Parent the folder it is directly under (none at the top).
	Path   string `json:"path"`
	Parent string `json:"parent,omitempty"`
	Kind   string `json:"kind"`
	Unread int    `json:"unread"`
	// Favorite is whether the owner made it a favourite; omitted when not.
	Favorite bool `json:"favorite,omitempty"`
	// Sync is how the folder is synced: kept (up to date), on_open (when opened) or none; Alerts
	// whether the owner is told of its new mail, omitted when not.
	Sync   string `json:"sync"`
	Alerts bool   `json:"alerts,omitempty"`
}

// FoldersAnswer is mail.folders' answer.
type FoldersAnswer struct {
	Folders []FolderRow `json:"folders"`
}

// Row is one message of mail.search, as a list shows it: To carries its first 50 addresses,
// ToMore counts the rest.
type Row struct {
	ID      string `json:"id"`
	Thread  string `json:"thread"`
	Account string `json:"account"`
	Folder  string `json:"folder"`
	// FolderKind and FolderName are the folder's kind (as mail.folders answers it) and name; both
	// omitted for a folder no longer held.
	FolderKind     string    `json:"folder_kind,omitempty"`
	FolderName     string    `json:"folder_name,omitempty"`
	Date           time.Time `json:"date"`
	From           Address   `json:"from"`
	To             []Address `json:"to"`
	ToMore         int       `json:"to_more,omitempty"`
	Subject        string    `json:"subject"`
	Preview        string    `json:"preview"`
	Unread         bool      `json:"unread"`
	Flagged        bool      `json:"flagged"`
	HasAttachments bool      `json:"has_attachments"`
	// Focus is an Inbox message's Focused or Other (focused, other), whatever the owner's Focused.
	Focus string `json:"focus,omitempty"`
	// Invitation, Protected and Decrypted are what the list shows of it: a meeting's invitation,
	// a message protected on the way, and one of those opened here. Omitted when not.
	Invitation bool `json:"invitation,omitempty"`
	Protected  bool `json:"protected,omitempty"`
	Decrypted  bool `json:"decrypted,omitempty"`
	// NotSent is why the server refused a draft for good (notSentCodes); omitted for the rest.
	NotSent string `json:"not_sent,omitempty"`
}

// notSentCodes are a refused draft's reasons on the wire.
var notSentCodes = map[model.SendRefusal]string{
	model.RecipientRefused: "recipient_refused", model.MessageRefused: "message_refused",
	model.InvalidRecipient: "invalid_recipient", model.AddressNeedsSMTPUTF8: "address_needs_smtputf8",
	model.ProtectionUnavailable: "protection_unavailable", model.ProtectionKeyMissing: "protection_key_missing",
	model.DraftUnreadable: "draft_unreadable", model.SenderUnknown: "sender_unknown",
	model.ProtectedTooLarge: "protected_too_large", model.ProtectedBcc: "protected_bcc", model.MaybeSent: "maybe_sent",
	model.SubmissionOff: "submission_off", model.SubmissionNotGranted: "submission_not_granted",
}

// SearchAnswer is mail.search's answer: a page of rows, newest first.
type SearchAnswer struct {
	// Messages are the messages found, each with how many messages its thread has in its account.
	Messages []ListRow `json:"messages"`
	// BroughtIn are the messages a search on the servers brought in (server), which
	// mail.forget_found lets go again once the search is done with.
	BroughtIn []string `json:"brought_in,omitempty"`
	// TimedOut are the accounts that did not answer a search on the servers within its time
	// limit; what they found before it is among the messages.
	TimedOut []string `json:"timed_out,omitempty"`
	// Failed are the accounts whose servers could not be searched (not for the time limit).
	Failed []string `json:"failed,omitempty"`
}

// SearchAsking is what a search on the servers tells first, as a progress event's payload: the
// accounts it asks, each told done later by a SearchProgress.
type SearchAsking struct {
	Accounts []string `json:"accounts"`
}

// SearchLocal is what a search on the servers tells, as a progress event's payload, right after
// the accounts it asks and before any of them answers: the page held here, as the answer's
// messages would be without the servers, and its cursor while more remains.
type SearchLocal struct {
	Messages []ListRow `json:"messages"`
	Next     string    `json:"next,omitempty"`
}

// SearchProgress is what a search on the servers tells, as a progress event's payload, as each
// account is done with it: what that account brought in (none: left out), before the answer.
type SearchProgress struct {
	Account   string   `json:"account"`
	BroughtIn []string `json:"brought_in,omitempty"`
}

// ForgottenAnswer is mail.forget_found's answer: the messages that went.
type ForgottenAnswer struct {
	Forgotten []string `json:"forgotten"`
}

// AttachmentInfo is one attachment of a message read, by its index in the message.
type AttachmentInfo struct {
	Index  int    `json:"index"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Size   int    `json:"size"`
	Inline bool   `json:"inline,omitempty"`
	// ContentID is the part's Content-ID as the message gives it, what an HTML body's cid: names
	// (the sender's text); Calendar says it is the message's calendar part, which an invitation's
	// card stands for. Both omitted when not.
	ContentID string `json:"content_id,omitempty"`
	Calendar  bool   `json:"calendar,omitempty"`
}

// Message is one message of mail.read: its headers, its text and its attachments.
type Message struct {
	ID      string `json:"id"`
	Thread  string `json:"thread"`
	Account string `json:"account"`
	Folder  string `json:"folder"`
	// FolderKind and FolderName are as a row's.
	FolderKind string    `json:"folder_kind,omitempty"`
	FolderName string    `json:"folder_name,omitempty"`
	Date       time.Time `json:"date"`
	From       Address   `json:"from"`
	// To, Cc, Bcc and ReplyTo carry their first 50 addresses; ToMore, CcMore, BccMore and
	// ReplyToMore count the rest. Bcc is the message's Bcc header: the owner's own copy of a sent
	// message names it.
	To          []Address `json:"to"`
	ToMore      int       `json:"to_more,omitempty"`
	Cc          []Address `json:"cc"`
	CcMore      int       `json:"cc_more,omitempty"`
	Bcc         []Address `json:"bcc,omitempty"`
	BccMore     int       `json:"bcc_more,omitempty"`
	ReplyTo     []Address `json:"reply_to"`
	ReplyToMore int       `json:"reply_to_more,omitempty"`
	Subject     string    `json:"subject"`
	Unread      bool      `json:"unread"`
	Flagged     bool      `json:"flagged"`
	// Phishing: the server marks it phishing ($Phishing), or the owner reported it so; omitted when
	// not.
	Phishing bool `json:"phishing,omitempty"`
	// Text is the body as text, an HTML body read as text; TextShortened says it was cut.
	Text          string `json:"text"`
	TextShortened bool   `json:"text_shortened,omitempty"`
	// HTML is the HTML body as the sender wrote it, for an app that shows it locked (nothing in it
	// run or fetched); omitted for a message without one, or one over 2 MiB.
	HTML        string           `json:"html,omitempty"`
	Attachments []AttachmentInfo `json:"attachments"`
	// Headers are the header fields the message came with, in their order (the sender's and the
	// servers' text), whether its body is held or not.
	Headers []HeaderField `json:"headers,omitempty"`
	// Keywords are the keywords it carries on its server ($Junk, $Important, …).
	Keywords []string `json:"keywords,omitempty"`
	// FromParts: it is shown from its parts, its text first; its whole message is on its way, and a
	// mail broadcast names it when it has come. Omitted when not.
	FromParts bool `json:"from_parts,omitempty"`
	// Decryption, Signature and Signer are what opening it through the build's protection found,
	// left out for a message no protection opened: whether it was encrypted and opened, its
	// signature's state, and the fingerprint of the key or certificate that signed it (taken from
	// the message, so not trusted).
	Decryption string `json:"decryption,omitempty"`
	Signature  string `json:"signature,omitempty"`
	Signer     string `json:"signer,omitempty"`
	// Protection names the protection that opened it (openpgp, smime), so an app shows its screens.
	Protection string `json:"protection,omitempty"`
	// AllowsRemoteContent, beside them, is whether its pictures may be fetched once the owner asks
	// (decrypted content only when the opening vouches it is as its sender wrote it); ResentBy is
	// who resent it, when someone did (taken from the message, so not trusted).
	AllowsRemoteContent *bool    `json:"allows_remote_content,omitempty"`
	ResentBy            *Address `json:"resent_by,omitempty"`
	// PicturesAllowed is whether its pictures are downloaded without the owner asking: its sender's
	// address or domain is on mail.picture_senders' list, it is in no Junk, Trash, Sent or
	// Drafts, it is not marked phishing, and its content may fetch any (AllowsRemoteContent). Omitted when not.
	PicturesAllowed bool `json:"pictures_allowed,omitempty"`
	// PicturesAddress and PicturesDomain are what Always download may offer for it (the sender's
	// text): its From address, and that address's domain when the list would keep it. Both
	// omitted where its pictures are never downloaded unasked (Junk, Trash, Sent, Drafts, mail
	// marked phishing, content changed on the way), the domain also for a public suffix or a mail provider everyone shares.
	PicturesAddress string `json:"pictures_address,omitempty"`
	PicturesDomain  string `json:"pictures_domain,omitempty"`
	// PicturesAddressShown and PicturesDomainShown are what the owner reads of them, the domain in
	// Unicode (model.PictureSenderShown); omitted when they are the keys themselves. Never matched by.
	PicturesAddressShown string `json:"pictures_address_shown,omitempty"`
	PicturesDomainShown  string `json:"pictures_domain_shown,omitempty"`
	// Unsubscribe is how it offers to leave its list (taken from the message, so not trusted);
	// omitted where it offers none, and in Junk, Sent and Drafts.
	Unsubscribe *Unsubscribe `json:"unsubscribe,omitempty"`
}

// Unsubscribe is a message's way to leave its list: oneClick and mail are done by
// mail.unsubscribe, link is a page the owner opens. List is the list as the message names it;
// Done: the owner left that list on this account already.
type Unsubscribe struct {
	Kind string `json:"kind"`
	List string `json:"list"`
	// Key is the list's key (List-Id's id, else the sender's address, lowercased): messages with
	// the same key are of the same list, whatever name they show.
	Key  string `json:"key"`
	Link string `json:"link,omitempty"`
	Done bool   `json:"done,omitempty"`
}

// HeaderField is one header field of a message as it came.
type HeaderField struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ReadAnswer is mail.read's answer: the message, or the thread's messages oldest first.
type ReadAnswer struct {
	Messages []Message `json:"messages"`
}

// AttachmentAnswer is mail.attachment's answer: the attachment and its bytes in base64, or, for
// one larger than a piece, the download its bytes are read through (data then empty).
type AttachmentAnswer struct {
	ID       string `json:"id"`
	Index    int    `json:"index"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Size     int    `json:"size"`
	Data     string `json:"data"`
	Download string `json:"download,omitempty"`
}

// The outcomes of one id of a change.
const (
	OutcomeOK     = "ok"
	OutcomeFailed = "failed"
)

// Outcome is what a change did to one id: ok, or failed with its code.
type Outcome struct {
	ID      string `json:"id"`
	Outcome string `json:"outcome"`
	Code    string `json:"code,omitempty"`
}

// OutcomesAnswer is a change's answer: each id's outcome, in the order given.
type OutcomesAnswer struct {
	Results []Outcome `json:"results"`
}

func row(f mailservice.Found, names *folderNames) Row {
	r := f.Row
	out := Row{
		ID: r.ID.Wire(), Thread: threadWire(f.Thread), Account: string(r.Account), Folder: r.Folder.Wire(),
		Date: r.Date, From: address(r.From), Subject: r.Subject, Preview: r.Preview,
		Unread: !r.IsRead, Flagged: r.IsFlagged, HasAttachments: r.HasAttachment,
		Focus: string(r.InboxClass), Invitation: r.IsInvitation, Protected: r.IsProtected, Decrypted: r.IsDecrypted,
	}
	if r.NotSent != "" {
		out.NotSent = notSentCodes[r.NotSent]
	}
	out.To, out.ToMore = addresses(r.To)
	out.FolderKind, out.FolderName = names.of(r.Folder)
	return out
}

func message(o mailservice.Opened, thread model.MessageID, names *folderNames) Message {
	r := o.Row
	m := Message{
		ID: r.ID.Wire(), Thread: threadWire(thread), Account: string(r.Account), Folder: r.Folder.Wire(),
		Date: r.Date, From: address(r.From), Subject: r.Subject, Unread: !r.IsRead, Flagged: r.IsFlagged, Phishing: r.IsPhishing, Text: o.Text, TextShortened: o.TextShortened, HTML: o.HTML,
		Attachments: []AttachmentInfo{},
	}
	m.FolderKind, m.FolderName = names.of(r.Folder)
	m.To, m.ToMore = addresses(r.To)
	m.Cc, m.CcMore = addresses(r.Cc)
	m.Bcc, m.BccMore = addresses(o.Bcc)
	m.ReplyTo, m.ReplyToMore = addresses(o.ReplyTo)
	m.Keywords, m.FromParts = r.Keywords, o.FromParts
	for _, h := range o.Headers {
		m.Headers = append(m.Headers, HeaderField{Name: h.Name, Value: h.Value})
	}
	for i, p := range o.Parts {
		m.Attachments = append(m.Attachments, AttachmentInfo{Index: i, Name: p.Name, Type: p.Type, Size: p.Size, Inline: p.Inline,
			ContentID: p.ContentID, Calendar: p.Calendar})
	}
	if o.Facts != nil {
		m.Decryption = decryptionWord(o.Facts.Decryption)
		m.Signature, m.Signer = signatureFacts(*o.Facts)
		m.Protection = string(o.Facts.Protection)
		allows := o.Facts.AllowsRemoteContent()
		m.AllowsRemoteContent = &allows
		if by := o.Facts.ResentBy; by != nil {
			resent := address(*by)
			m.ResentBy = &resent
		}
	}
	return m
}

// signatureFacts is a signature's state as its word, and the fingerprint of its signer (an unknown
// key's when the protection names no other): none, valid, verified (valid, the signer's key
// verified), invalid, not_from_sender, unknown_key, uncheckable or not_verified (made with a
// certificate nothing trusted vouches for).
func signatureFacts(f model.ProtectionFacts) (word, signer string) {
	signer = f.Signer
	switch f.Signature.Kind {
	case model.SignatureValid:
		if f.Signature.Verified {
			return "verified", signer
		}
		return "valid", signer
	case model.SignatureInvalid:
		return "invalid", signer
	case model.SignatureNotFromSender:
		return "not_from_sender", signer
	case model.SignatureUnknownKey:
		if signer == "" {
			signer = f.Signature.Fingerprint
		}
		return "unknown_key", signer
	case model.SignatureUncheckable:
		return "uncheckable", signer
	case model.SignatureNotVerified:
		return "not_verified", signer
	}
	return "none", signer
}

// decryptionWord is whether a message was encrypted and opened: not_encrypted, decrypted, failed,
// unreadable or key_not_here.
func decryptionWord(d model.Decryption) string {
	switch d {
	case model.Decrypted:
		return "decrypted"
	case model.DecryptionFailed:
		return "failed"
	case model.Unreadable:
		return "unreadable"
	case model.DecryptionKeyNotHere:
		return "key_not_here"
	}
	return "not_encrypted"
}

// folderNames looks up the folders an answer's rows name, each once.
type folderNames struct {
	ctx  context.Context
	mail *mailservice.Coordinator
	seen map[model.FolderID]model.Folder
}

func (d Deps) folderNames(ctx context.Context) *folderNames {
	return &folderNames{ctx: ctx, mail: d.Mail, seen: map[model.FolderID]model.Folder{}}
}

// of is a folder's kind and name; both "" for a folder no longer held, and from no lookup (nil).
func (n *folderNames) of(id model.FolderID) (kind, name string) {
	if n == nil {
		return "", ""
	}
	f, ok := n.seen[id]
	if !ok {
		var err error
		if f, err = n.mail.Folder(n.ctx, id); err != nil {
			f = model.Folder{}
		}
		n.seen[id] = f
	}
	return string(f.Kind), f.Name
}
