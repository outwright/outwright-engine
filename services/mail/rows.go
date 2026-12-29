// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

const (
	// previewChars is the length of a list's preview.
	previewChars = 200
	// maxRowReferences and maxRowInReplyTo bound what a row keeps of the ids it answers.
	maxRowReferences = 256
	maxRowInReplyTo  = 16
	// maxIndexText is the most of a body's text kept for search; maxIndexHTML the most HTML read for it.
	maxIndexText = 200_000
	maxIndexHTML = 1_000_000
)

// calendarPart is a text/calendar part a message's structure names: its method parameter, ""
// when it has none.
type calendarPart struct {
	Method string
}

// summary is what a row is built from, whichever protocol brought it: IMAP's summary, or Graph's
// message with its headers.
type summary struct {
	UID               uint32
	IsRead, IsFlagged bool
	// IsPhishing: the server marks it $Phishing.
	IsPhishing bool
	// Date is the server's date of the message, for one whose headers have none.
	Date                 time.Time
	Headers, PartialText []byte
	// Preview is the server's own preview, when HasPreview.
	Preview       string
	HasPreview    bool
	CalendarParts []calendarPart
	// Structured is whether the server described the message's parts; HasFile is then whether
	// one is a file.
	Structured, HasFile bool
	// Conversation is the server's conversation of the message (Graph's conversationId); "" for
	// none.
	Conversation string
	// EmailID is the server's id of the mail across folders; "" for none.
	EmailID string
	// HTMLStart is the start of the message's HTML part, fetched again when the sample in
	// PartialText held none of its text; nil otherwise.
	HTMLStart *imap.PreviewPart
	// Size is the message's size as the server gave it (0: not given); Keywords the keywords it
	// carries; Structure its single parts.
	Size      int
	Keywords  []string
	Structure []imap.StructurePart
	// Whole is the message whole when it came with its summary (imap.MessageSummary.Whole).
	Whole []byte
}

// phishingKeyword is IANA's IMAP keyword for a message the server or a client found phishing.
const phishingKeyword = "$Phishing"

// hasKeyword is whether flags hold keyword; keywords compare without case (RFC 9051 › 2.3.2).
func hasKeyword(flags []string, keyword string) bool {
	return slices.ContainsFunc(flags, func(f string) bool { return strings.EqualFold(f, keyword) })
}

// summaryOf is IMAP's summary of a message.
func summaryOf(sum imap.MessageSummary) summary {
	parts := make([]calendarPart, 0, len(sum.CalendarParts))
	for _, p := range sum.CalendarParts {
		parts = append(parts, calendarPart{Method: p.Method})
	}
	return summary{
		UID: sum.UID, IsRead: slices.Contains(sum.Flags, `\Seen`), IsFlagged: slices.Contains(sum.Flags, `\Flagged`),
		IsPhishing: hasKeyword(sum.Flags, phishingKeyword),
		Date:       sum.InternalDate, Headers: sum.Headers, PartialText: sum.PartialText, CalendarParts: parts,
		EmailID:    sum.EmailID,
		Structured: sum.Structured, HasFile: sum.HasFile, HTMLStart: htmlStart(sum.PreviewPart),
		Size: max(sum.Size, 0), Keywords: sum.Keywords, Structure: sum.Structure, Whole: sum.Whole,
	}
}

// attachmentsOf is the attachment list a message's structure names: every single part but its
// text (a text part not marked as an attachment) and a signed part's signature, which reading the
// body does not show either, each with its size as decoded.
func attachmentsOf(parts []imap.StructurePart) []store.Attachment {
	var out []store.Attachment
	for _, p := range parts {
		text := p.Type == "text" && (p.Subtype == "plain" || p.Subtype == "html")
		if p.Signature || text && !strings.EqualFold(p.Disposition, "attachment") {
			continue
		}
		out = append(out, store.Attachment{Section: p.Section, Type: p.Type + "/" + p.Subtype, Name: p.Name,
			Size: decodedSize(p), Inline: strings.EqualFold(p.Disposition, "inline")})
	}
	return out
}

// decodedSize is about what a part comes to once its transfer encoding is undone, the size a
// reader shows as the file's: base64 in lines of 76 (78 bytes with their CRLF) carries 57 bytes a
// line; any other encoding is counted as sent.
func decodedSize(p imap.StructurePart) int {
	size := max(p.Size, 0)
	if strings.EqualFold(p.Encoding, "base64") {
		return int(int64(size) * 57 / 78)
	}
	return size
}

func htmlStart(p *imap.PreviewPart) *imap.PreviewPart {
	if p == nil || p.Start == nil {
		return nil
	}
	return p
}

// rowBuilder turns summaries into rows: threaded (across the batch too), classified, previewed.
type rowBuilder struct {
	store   *store.Store
	account model.Account
	folder  model.Folder
	// sender tells whether the account knows an address (store.SenderCheck); known keeps its answers.
	sender     func(ctx context.Context, address string) (bool, error)
	known      map[string]bool
	overrides  map[string]model.InboxClass
	threads    map[string]model.ThreadID
	ownThreads map[model.ThreadID]bool
}

func (s *Syncer) newRowBuilder(ctx context.Context, folder model.Folder) (*rowBuilder, error) {
	return buildRows(ctx, s.store, s.Account(), folder)
}

// buildRows is a row builder for the account's folder.
func buildRows(ctx context.Context, st *store.Store, a model.Account, folder model.Folder) (*rowBuilder, error) {
	sender, err := st.SenderCheck(ctx, a.ID)
	if err != nil {
		return nil, storeErr(err)
	}
	overrides, err := st.Overrides(ctx)
	if err != nil {
		return nil, storeErr(err)
	}
	return &rowBuilder{
		store: st, account: a, folder: folder, sender: sender, known: map[string]bool{}, overrides: overrides,
		threads: map[string]model.ThreadID{}, ownThreads: map[model.ThreadID]bool{},
	}, nil
}

// knownSender is whether the account has written to address or holds it as a contact; one the
// store cannot tell is not known, and asked again.
func (b *rowBuilder) knownSender(ctx context.Context, address string) bool {
	key := strings.ToLower(address)
	if known, seen := b.known[key]; seen {
		return known
	}
	known, err := b.sender(ctx, address)
	if err != nil {
		return false
	}
	b.known[key] = known
	return known
}

func (b *rowBuilder) row(ctx context.Context, sum summary) model.MessageRow {
	parsed, err := mime.ParseHeaders(sum.Headers, mime.DefaultLimits())
	if err != nil {
		parsed = mime.Message{}
	}
	var from model.Address
	if len(parsed.From) > 0 {
		from = modelAddress(parsed.From[0])
	}
	protected := mime.HasEncryptedShape(parsed)
	thread := model.ThreadKey(model.ThreadInput{
		MessageID: parsed.MessageID, InReplyTo: parsed.InReplyTo, References: parsed.References,
		Subject: parsed.Subject, Account: b.account.ID, FolderPath: b.folder.Path, UID: sum.UID, Protected: protected,
	}, func(id string) (model.ThreadID, bool) {
		if t, ok := b.threads[id]; ok {
			return t, true
		}
		t, ok, err := b.store.ThreadOf(ctx, b.account.ID, id)
		return t, ok && err == nil
	})
	if parsed.MessageID != "" {
		b.threads[parsed.MessageID] = thread
	}
	isReply := len(parsed.InReplyTo) > 0 || len(parsed.References) > 0
	class := model.ClassifyFocused(from, parsed.Bulk, isReply && b.ownerTookPart(ctx, thread),
		map[string]bool{strings.ToLower(from.Email): b.knownSender(ctx, from.Email)}, b.overrides)
	preview := ""
	switch {
	case protected:
	case sum.HasPreview:
		preview = previewOf(sum.Preview)
	default:
		preview = mime.PreviewFromPartial(sum.PartialText, sum.Headers, previewChars)
		if p := sum.HTMLStart; preview == "" && p != nil {
			preview = mime.PreviewFromPart(p.Start, true, p.Charset, p.Encoding, previewChars)
		}
	}
	date := parsed.Date
	if date.IsZero() {
		date = sum.Date
	}
	hasAttachment := sum.HasFile
	if !sum.Structured {
		hasAttachment = mayHaveAttachment(parsed)
	}
	refs := slices.Clone(parsed.References[:min(len(parsed.References), maxRowReferences)])
	refs = append(refs, parsed.InReplyTo[:min(len(parsed.InReplyTo), maxRowInReplyTo)]...)
	return model.MessageRow{
		Account: b.account.ID, Folder: b.folder.ID, UID: sum.UID, Thread: thread, From: from,
		To: modelAddresses(parsed.To), Cc: modelAddresses(parsed.Cc), Subject: parsed.Subject, Preview: preview,
		Date: date, IsRead: sum.IsRead, IsFlagged: sum.IsFlagged, IsPhishing: sum.IsPhishing,
		HasAttachment: hasAttachment, IsInvitation: parsed.Invitation || mayBeInvitation(sum.CalendarParts),
		InboxClass: class, ThreadCount: 1, MessageIDHeader: parsed.MessageID, References: refs, IsProtected: protected,
		EmailID: sum.EmailID, Size: sum.Size, Keywords: sum.Keywords, Header: sum.Headers,
	}
}

// previewOf is a server's preview as a list shows it: invisible padding gone, its whitespace runs
// made one space, at most previewChars characters.
func previewOf(text string) string { return mime.PreviewOfServerText(text, previewChars) }

// ownerTookPart is whether the thread holds a message the owner sent, from any of the account's
// addresses. A thread that could not be read counts as not, and is read again next time.
func (b *rowBuilder) ownerTookPart(ctx context.Context, thread model.ThreadID) bool {
	if known, ok := b.ownThreads[thread]; ok {
		return known
	}
	rows, err := b.store.Thread(ctx, b.account.ID, thread, 0)
	if err != nil {
		return false
	}
	own := b.account.OwnEmails()
	took := slices.ContainsFunc(rows, func(r model.MessageRow) bool {
		return slices.Contains(own, strings.ToLower(r.From.Email))
	})
	b.ownThreads[thread] = took
	return took
}

// mayHaveAttachment is, from the headers alone (for a message whose parts the server did not
// describe), a mixed multipart, a message that is one file, or one that says it is an
// attachment. The body, once fetched, tells for sure.
func mayHaveAttachment(m mime.Message) bool {
	header := func(name string) string {
		for _, h := range m.RawHeaders {
			if strings.EqualFold(h.Name, name) {
				return strings.ToLower(strings.TrimSpace(h.Value))
			}
		}
		return ""
	}
	kind := header("content-type")
	if strings.HasPrefix(kind, "multipart/mixed") || strings.HasPrefix(header("content-disposition"), "attachment") {
		return true
	}
	return kind != "" && !strings.HasPrefix(kind, "text/") && !strings.HasPrefix(kind, "multipart/") &&
		!strings.HasPrefix(kind, "message/")
}

func modelAddress(a mime.Address) model.Address { return model.Address{Name: a.Name, Email: a.Email} }

func modelAddresses(list []mime.Address) []model.Address {
	out := make([]model.Address, 0, len(list))
	for _, a := range list {
		out = append(out, modelAddress(a))
	}
	return out
}

// prefix is s cut to at most n bytes, at a rune boundary.
func prefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
