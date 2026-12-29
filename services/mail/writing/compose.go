// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package writing

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// Kind is what is written.
type Kind string

// The kinds of message written.
const (
	KindNew      Kind = "new"
	KindReply    Kind = "reply"
	KindReplyAll Kind = "replyAll"
	KindForward  Kind = "forward"
	// KindDraft writes a kept draft again, with what the request changes.
	KindDraft Kind = "draft"
)

// Request is a message to write.
type Request struct {
	Kind Kind
	// StartText is the text a new message starts with, above the signature, as a compose screen
	// shows it (a mailto link's body); someone else's words, never the request's own part.
	StartText string
	// From is the message a reply, forward or draft starts from.
	From model.MessageID
	// Account sends it; empty: the original's account, else the default, else the first.
	Account model.AccountID
	// Sender is the address it goes out from, the account's own or one of its extra ones; empty:
	// for a reply or forward the account's address the original came to, for a draft the one it
	// was kept with, else the account's own. One that is not the account's is ErrNoSuchSender.
	Sender string
	// To, Cc and Bcc are typed recipients, each entry one or more addresses split at commas,
	// semicolons and line breaks; they join a reply's own, and take the place of a draft's.
	To, Cc, Bcc []string
	// Subject, when given, takes the place of the one made (Re:, Fw:, the draft's).
	Subject string
	// Text and HTML are the owner's own part, above the signature and the quote; HTML, when
	// given, is cleaned as a quote is. For a draft either takes the place of its own part.
	Text, HTML  string
	Attachments []Attachment
	// Locale (BCP 47, "sv-SE") chooses the language of the quote's header and the subject prefix:
	// Swedish for "sv" and its regions, else English, its date in the region's form.
	Locale string
	// Writer is who writes it, for the default signature (signatureOf).
	Writer model.Writer
	// Owner is the owner's own call (the app's): only it keeps the original as opened (Opened).
	Owner bool
	// Protect is what the message is sent with: "" is what the account's defaults say (Defaults)
	// and, for a draft written again, what it was asked to be sent with before.
	Protect Protect
	// Whole: the lists, subject, own part and attachments given are the message as the owner
	// made it, even empty. They take the place of a reply's or forward's own and of a draft's, no
	// signature is added under the text (it carries what the owner kept of it), and the starting
	// files (a forward's, a draft's own) are not attached: Attachments are the files. The quote,
	// the threading and the Message-ID stay the engine's.
	Whole bool
}

// Protect is the protection a message is asked to be sent with, whichever the build has.
type Protect string

// The protections a message can ask for.
const (
	ProtectNone Protect = "none"
	ProtectSign Protect = "sign"
	// ProtectEncrypt hides it from all but its recipients, unsigned.
	ProtectEncrypt Protect = "encrypt"
	// ProtectBoth hides it and signs it.
	ProtectBoth Protect = "both"
)

// kind is the protection's kind, false for none.
func (p Protect) kind() (model.ProtectionKind, bool, error) {
	switch p {
	case "", ProtectNone:
		return "", false, nil
	case ProtectSign:
		return model.ProtectSign, true, nil
	case ProtectEncrypt:
		return model.ProtectEncryptUnsigned, true, nil
	case ProtectBoth:
		return model.ProtectEncrypt, true, nil
	}
	return "", false, ErrUnknownProtect
}

// Draft is a message written, as a draft holds it (Bcc among its headers).
type Draft struct {
	Account model.AccountID
	// From is the address it goes out from, with the name it goes out under.
	From      model.Address
	Raw       []byte
	MessageID string
	Subject   string
	// Recipients are every address it goes to, To, Cc then Bcc.
	Recipients  []string
	To, Cc, Bcc []model.Address
	// Thread is the original's for a reply or draft, else one of its own.
	Thread  model.ThreadID
	Preview string
	Date    time.Time
	// HasAttachment: it carries files (the quote's pictures aside); Files is how many.
	HasAttachment bool
	Files         int
	// Replaces is the draft written again, 0 for anything else.
	Replaces model.MessageID
	// LeftOut counts the original's files and pictures that did not fit under the limit.
	LeftOut int
	// Quoted: the original is quoted (a reply whose original can't be had goes without).
	Quoted bool
	// Protection is what it is asked to be sent with, nil for nothing; kept with the draft.
	Protection *model.ProtectionRequirement
	// Unencrypted: it goes unencrypted where it must not without the owner's word (Defaults'
	// MustAsk), so sending it is asked of the owner whatever the standing rules.
	Unencrypted bool
	// Start is what a compose screen starts from.
	Start Start
}

// Start is what a compose screen shows of a message as it starts, beside its lists and subject.
type Start struct {
	// FromGone is the address a draft was kept from when it is no longer the account's: the
	// draft goes from the account's own address instead, and the owner is told.
	FromGone string
	// Text and HTML are the owner's part, the signature in it; HTML is "" when it has none. The
	// signature in HTML sits in its marked element (signatureMarker), as Outlook marks it.
	Text, HTML string
	// Signature is the text the account's signature puts under the owner's part ("" for none);
	// SignatureHTML is the same as HTML, its web addresses links ("" for none): what a compose
	// screen puts in the marked element when another account or address is chosen.
	Signature, SignatureHTML string
	// RemotePictures: a compose screen may show the owner's part's pictures from the web: the
	// message is new, a draft whose quote was split off, or answers or forwards the owner's own or
	// a sender whose pictures are downloaded without asking (Deps.PicturesAllowed).
	RemotePictures bool
	// QuoteHeader and QuoteText are the quote as shown under the editor; nil when not quoted.
	QuoteHeader []string
	QuoteText   string
	// QuotePictures is how many bytes the quote's pictures kept take, counted with the files
	// against the attachment limit.
	QuotePictures int
	// Files are the files it starts with (a forward's, a draft's own), in order.
	Files []StartFile
	// Reply: it answers a message (it carries In-Reply-To).
	Reply bool
	// Calendar: it carries a calendar part (an answer to an invitation), never protected.
	Calendar bool
	// Unquoted: a reply whose original could not be had goes without the quote.
	Unquoted bool
	// Original is how the message it starts from came protected: "" when not encrypted.
	Original Original
}

// StartFile is a file a message starts with: Index is its place among the starting message's
// attachments (what reading that message's attachment takes). ContentID is a picture's in the
// starting message's own text, what its HTML's cid: names; "" for a file.
type StartFile struct {
	Index      int
	Name, Type string
	Size       int
	ContentID  string
}

// Original is how an encrypted original was opened for writing.
type Original string

// How an encrypted original was opened.
const (
	OriginalDecrypted Original = "decrypted"
	OriginalFailed    Original = "failed"
)

// Store is what writing reads of the store.
type Store interface {
	Message(ctx context.Context, id model.MessageID) (model.MessageRow, error)
	// Body is the raw message held, nil when none is.
	Body(ctx context.Context, id model.MessageID) ([]byte, error)
	Accounts(ctx context.Context) ([]model.Account, error)
	// Protection is what a message is asked to be sent with, nil for nothing.
	Protection(ctx context.Context, id model.MessageID) (*model.ProtectionRequirement, error)
}

// RequirementFunc is the build's requirement for sending a message of the kind to recipients
// (lower-case, sorted) from the account: model.ErrProtectionUnavailable when no protection the
// build has can, a *model.KeyMissingError naming the recipients it lacks keys for.
type RequirementFunc func(ctx context.Context, account model.Account, sender string, kind model.ProtectionKind, recipients []string) (model.ProtectionRequirement, error)

// Defaults is how a message that names no protection is sent, as the app's compose starts: Sign
// and Encrypt are the account's own defaults for these recipients, and MustAsk is whether it may
// go unencrypted only on the owner's word (an encrypted original, a recipient written to encrypted
// before, an account that always encrypts). SignOnlyEncrypted: Sign holds only when it goes
// encrypted, since a recipient could not read it signed in the clear.
type Defaults struct {
	Sign, Encrypt, MustAsk, SignOnlyEncrypted bool
}

// DefaultsFunc is the build's Defaults for a message from the account to recipients (lower-case,
// sorted), told whether it answers encrypted mail; false when no protection is on for the account.
type DefaultsFunc func(ctx context.Context, account model.Account, sender string, recipients []string, encryptedOriginal bool) (Defaults, bool)

// Deps are what Compose works with.
type Deps struct {
	Store Store
	// FetchBody fetches a message's body into the store; nil: none can be fetched.
	FetchBody func(ctx context.Context, id model.MessageID) error
	// Opened is told an original the owner's own call (Request.Owner) reads to answer or forward,
	// before it is fetched, so its body is spared when room is made; nil tells nobody.
	Opened func(ctx context.Context, id model.MessageID)
	// DefaultAccount sends what names no account and answers none; empty: the first account.
	DefaultAccount model.AccountID
	// Now dates the message; nil: the clock.
	Now func() time.Time
	// Location is the zone the quote's date is written in; nil: the local one.
	Location *time.Location
	// MintMessageID makes a Message-ID for an address; nil: a random UUID at its domain.
	MintMessageID func(email string) string
	// AttachmentLimit caps the attachments' bytes; 0: MaxAttachmentBytes.
	AttachmentLimit int
	// Requirement asks the build's protections; nil: the build has none, and a protected write
	// is refused with model.ErrProtectionUnavailable.
	Requirement RequirementFunc
	// Defaults is how the build's protections send a message that names none; nil: plain.
	Defaults DefaultsFunc
	// Open opens a message of encrypted shape as the build's protections do, answering its
	// content (raw as it is when none opens it) and what opening it found; nil: nothing is opened.
	Open func(ctx context.Context, account model.AccountID, raw []byte) model.OpenedMessage
	// PicturesAllowed is whether a message's pictures from the web are downloaded without the
	// owner asking (Reading's per-sender allowance); nil: never.
	PicturesAllowed func(ctx context.Context, row model.MessageRow) bool
	// Answered is the account's stored message with this Message-ID (the one a draft answers);
	// nil, or false: none is known.
	Answered func(ctx context.Context, account model.AccountID, messageID string) (model.MessageRow, bool)
}

// Writing's errors. They carry no message text.
var (
	// ErrOriginalUnavailable: a forward or draft whose body can't be had, even fetched. It is
	// never written from the stored preview, which would forward, or save over the draft, a cut copy.
	ErrOriginalUnavailable = errors.New("writing: the original's body can't be had")
	ErrNoAccount           = errors.New("writing: no account to send from")
	ErrNoSuchSender        = errors.New("writing: the account does not send from this address")
	ErrNotAnAddress        = errors.New("writing: not an address")
	ErrTooLarge            = errors.New("writing: the attachments are over the limit")
	ErrNotWritable         = errors.New("writing: the message can't be written")
	ErrUnknownKind         = errors.New("writing: unknown kind of message")
	ErrUnknownProtect      = errors.New("writing: unknown protection asked for")
)

// NotAnAddressError names the typed entry that is no address.
type NotAnAddressError struct{ Entry string }

func (e *NotAnAddressError) Error() string {
	return "writing: not an address: " + strconv.Quote(prefixRunes(e.Entry, 100))
}

// Is makes it an ErrNotAnAddress.
func (e *NotAnAddressError) Is(target error) bool { return target == ErrNotAnAddress }

// maxReferences is the most References a reply carries.
const maxReferences = 20

// maxPreview is the longest preview, in characters.
const maxPreview = 200

// writer is one message being written.
type writer struct {
	deps    Deps
	req     Request
	labels  labels
	limit   int
	account model.Account
	// sender is the account's address it goes out from.
	sender model.SenderAddress
	// fromGone is the address a draft was kept from that is no longer the account's.
	fromGone string
	rec      *recipients
	subject  string
	// The owner's part: words with the signature under them, written as text and, when they need
	// it, HTML (useSpans); else a text and an HTML of its own (a draft's, or the request's HTML).
	words, sig       string
	useSpans         bool
	ownText, ownHTML string
	ownHasHTML       bool
	files            []mime.Attachment
	// sources are, for each of files, its index among the starting message's attachments, -1
	// for a file asked for.
	sources []int
	quote   *quotation
	// unfitted is the quote before its pictures were fitted, fitted again after a whole
	// request's files.
	unfitted   *quotation
	leftOut    int
	inReplyTo  string
	messageID  string
	references []string
	thread     model.ThreadID
	replaces   model.MessageID
	// encryptedOriginal: the message it starts from came encrypted; opened: and it was opened.
	encryptedOriginal, opened bool
	// forgeableFrom: it was decrypted, and its From is only the outer one, which anyone could write.
	forgeableFrom bool
	calendar      bool
	// remotePictures: the message it starts from is one whose web pictures a compose screen shows.
	remotePictures bool
}

// Compose writes the message the request asks for. A reply, forward or draft whose message has
// no body fetches it first; a forward or draft that still has none fails with
// ErrOriginalUnavailable, and a reply goes on without the quote.
func Compose(ctx context.Context, deps Deps, r Request) (Draft, error) {
	switch r.Kind {
	case KindNew, KindReply, KindReplyAll, KindForward, KindDraft:
	default:
		return Draft{}, ErrUnknownKind
	}
	if _, _, err := r.Protect.kind(); err != nil {
		return Draft{}, err
	}
	w := &writer{deps: deps, req: r, labels: labelsFor(r.Locale), limit: deps.AttachmentLimit, rec: newRecipients()}
	if w.limit <= 0 {
		w.limit = MaxAttachmentBytes
	}
	var row model.MessageRow
	var original *mime.Message
	if r.Kind != KindNew {
		var err error
		if row, err = deps.Store.Message(ctx, r.From); err != nil {
			return Draft{}, err
		}
		if original, err = w.open(ctx, row); err != nil {
			return Draft{}, err
		}
		if original == nil && (r.Kind == KindForward || r.Kind == KindDraft) {
			return Draft{}, ErrOriginalUnavailable
		}
	}
	accounts, err := deps.Store.Accounts(ctx)
	if err != nil {
		return Draft{}, err
	}
	if w.account, err = sendingAccount(accounts, r.Account, row.Account, deps.DefaultAccount); err != nil {
		return Draft{}, err
	}
	if w.sender, w.fromGone, err = chooseSender(w.account, r, row, original); err != nil {
		return Draft{}, err
	}
	// A draft's given lists take the place of its own, so they are placed first; others' typed
	// recipients join the ones a reply makes.
	typedFirst := r.Kind == KindDraft
	if typedFirst {
		if err := w.rec.addTyped(r.To, r.Cc, r.Bcc); err != nil {
			return Draft{}, err
		}
	}
	switch r.Kind {
	case KindNew:
		w.signedText(r.StartText)
	case KindReply, KindReplyAll:
		w.startReply(row, original, r.Kind == KindReplyAll)
	case KindForward:
		w.startForward(row, *original)
	case KindDraft:
		w.openDraft(row, *original)
	}
	w.remotePictures = w.picturesShown(ctx, row)
	start := w.start(r.Kind == KindReply || r.Kind == KindReplyAll)
	if r.Whole {
		w.rec = newRecipients()
		w.files, w.sources, w.leftOut = nil, nil, 0
		w.quote = nil
		typedFirst = false
	}
	if !typedFirst {
		if err := w.rec.addTyped(r.To, r.Cc, r.Bcc); err != nil {
			return Draft{}, err
		}
	}
	if r.Subject != "" || r.Whole {
		w.subject = r.Subject
	}
	w.subject = headerText(w.subject)
	if r.Text != "" || r.HTML != "" || r.Whole {
		w.ownPart(r)
	}
	if err := w.attachAsked(r.Attachments); err != nil {
		return Draft{}, err
	}
	if r.Whole && w.unfitted != nil {
		w.fit(*w.unfitted)
	}
	d, err := w.write()
	if err != nil {
		return Draft{}, err
	}
	d.Start = start
	if d.Protection, err = w.protection(ctx, &d); err != nil {
		return Draft{}, err
	}
	return d, nil
}

// protection is what the draft is asked to be sent with: the build's requirement for the
// protection asked for; with none asked, for a draft written again its own, else what the
// account's defaults say (encrypted where it encrypts and can, signed where it signs). It marks
// the draft Unencrypted where encryption must not be dropped without the owner's word and the
// message goes without it.
func (w *writer) protection(ctx context.Context, d *Draft) (*model.ProtectionRequirement, error) {
	if w.req.Protect == "" && w.req.Kind == KindDraft {
		kept, err := w.deps.Store.Protection(ctx, w.req.From)
		if err != nil || kept != nil {
			return kept, err
		}
	}
	kind, protected, err := w.req.Protect.kind()
	if err != nil {
		return nil, err
	}
	recipients := model.RecipientSet(d.To, d.Cc, d.Bcc)
	var def Defaults
	on := false
	if w.deps.Defaults != nil {
		def, on = w.deps.Defaults(ctx, w.account, w.sender.Email, recipients, w.encryptedOriginal)
	}
	if w.req.Protect != "" {
		var r *model.ProtectionRequirement
		if protected {
			if r, err = w.requirement(ctx, kind, recipients); err != nil {
				return nil, err
			}
		}
		d.Unencrypted = on && def.MustAsk && (r == nil || !r.Kind.Encrypts())
		return r, nil
	}
	if !on {
		return nil, nil
	}
	if def.Encrypt {
		kind := model.ProtectEncryptUnsigned
		if def.Sign {
			kind = model.ProtectEncrypt
		}
		r, err := w.requirement(ctx, kind, recipients)
		if err == nil || !cannotProtect(err) {
			return r, err
		}
	}
	d.Unencrypted = def.MustAsk
	if def.Sign && !def.SignOnlyEncrypted {
		r, err := w.requirement(ctx, model.ProtectSign, recipients)
		if err == nil || !cannotProtect(err) {
			return r, err
		}
	}
	return nil, nil
}

// requirement is the build's requirement for the kind to the recipients.
func (w *writer) requirement(ctx context.Context, kind model.ProtectionKind, recipients []string) (*model.ProtectionRequirement, error) {
	if w.deps.Requirement == nil {
		return nil, model.ErrProtectionUnavailable
	}
	r, err := w.deps.Requirement(ctx, w.account, w.sender.Email, kind, recipients)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// cannotProtect is whether err says the protection can't be done (a key missing, or none that
// serves), rather than a fault.
func cannotProtect(err error) bool {
	var missing *model.KeyMissingError
	return errors.As(err, &missing) || errors.Is(err, model.ErrProtectionUnavailable)
}

// open is the original as read, fetched first when its body is not held; nil when it can't be
// had (not fetched, not mail, or protected, which this engine does not open).
func (w *writer) open(ctx context.Context, row model.MessageRow) (*mime.Message, error) {
	if w.deps.Opened != nil && w.req.Owner {
		w.deps.Opened(ctx, row.ID)
	}
	body, err := w.deps.Store.Body(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	// A body room was made from between its fetch and its reading is fetched once more; lost
	// again it can't be had (a forward or a draft is then not written, a reply goes unquoted).
	for try := 0; body == nil && w.deps.FetchBody != nil && try < 2; try++ {
		if fetchErr := w.deps.FetchBody(ctx, row.ID); fetchErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			break
		}
		if body, err = w.deps.Store.Body(ctx, row.ID); err != nil {
			return nil, err
		}
	}
	if len(body) > 0 && mime.IsEncryptedShape(body) {
		w.encryptedOriginal = true
		if w.deps.Open == nil {
			return nil, nil
		}
		opened := w.deps.Open(ctx, row.Account, body)
		if body = opened.Content; mime.IsEncryptedShape(body) {
			return nil, nil
		}
		// What could not be decrypted is its outer headers alone: not opened.
		w.opened = opened.Facts == nil || (opened.Facts.Decryption != model.DecryptionFailed &&
			opened.Facts.Decryption != model.DecryptionKeyNotHere)
		w.forgeableFrom = opened.Facts != nil && opened.Facts.Decryption == model.Decrypted && !opened.Facts.FromIsProtected
	}
	if len(body) == 0 {
		return nil, nil
	}
	m, err := mime.Parse(body, mime.DefaultLimits())
	if err != nil {
		return nil, nil
	}
	return &m, nil
}

// sendingAccount is the account asked for, else the original's, else the default, else the first.
func sendingAccount(accounts []model.Account, asked, original, fallback model.AccountID) (model.Account, error) {
	find := func(id model.AccountID) (model.Account, bool) {
		for _, a := range accounts {
			if id != "" && a.ID == id {
				return a, true
			}
		}
		return model.Account{}, false
	}
	if asked != "" {
		if a, ok := find(asked); ok {
			return a, nil
		}
		return model.Account{}, store.ErrNoSuchAccount
	}
	for _, id := range []model.AccountID{original, fallback} {
		if a, ok := find(id); ok {
			return a, nil
		}
	}
	if len(accounts) == 0 {
		return model.Account{}, ErrNoAccount
	}
	return accounts[0], nil
}

// chooseSender is the address the message goes out from: the one asked for, else for a reply or
// forward the account's address the original went out from (one's own message), else the first
// of its extra addresses the original came to (To, then Cc), for a draft the one it was kept with,
// else the account's own. A draft kept from an address no longer the account's goes from the
// account's own, and that address is answered as gone so the owner is told. Without a name of
// its own it goes out under the account's.
func chooseSender(a model.Account, r Request, row model.MessageRow, m *mime.Message) (model.SenderAddress, string, error) {
	s, gone, ok := pickSender(a, r, row, m)
	if !ok {
		return model.SenderAddress{}, "", ErrNoSuchSender
	}
	if strings.TrimSpace(s.Name) == "" {
		s.Name = a.DisplayName
	}
	return s, gone, nil
}

func pickSender(a model.Account, r Request, row model.MessageRow, m *mime.Message) (model.SenderAddress, string, bool) {
	main, _ := a.Sender(a.Email)
	if r.Sender != "" {
		s, ok := a.Sender(strings.TrimSpace(r.Sender))
		return s, "", ok
	}
	switch r.Kind {
	case KindReply, KindReplyAll, KindForward:
		from, to, cc := []model.Address{row.From}, row.To, row.Cc
		if m != nil {
			from, to, cc = modelAddresses(m.From), modelAddresses(m.To), modelAddresses(m.Cc)
		}
		// One's own message is answered from the address it went out from.
		for _, x := range from {
			if s, ok := a.Sender(x.Email); ok {
				return s, "", true
			}
		}
		for _, x := range slices.Concat(to, cc) {
			if s, ok := a.Sender(x.Email); ok && !strings.EqualFold(s.Email, a.Email) {
				return s, "", true
			}
		}
	case KindDraft:
		if m != nil && len(m.From) > 0 {
			kept := strings.TrimSpace(m.From[0].Email)
			if s, ok := a.Sender(kept); ok {
				return s, "", true
			}
			// Only a well-formed address is named back; anything else is the draft's own noise.
			if model.CheckSenderAddress(model.SenderAddress{Email: kept}) == nil {
				return main, kept, true
			}
		}
	}
	return main, "", true
}

// startReply: a reply to one's own message goes to whom it was sent; else to every Reply-To, or
// the sender, who is never dropped unless it is the replying account itself. Reply all adds the
// original's recipients, leaving out the replying account's own addresses, as Outlook does: the
// owner's other accounts stay.
func (w *writer) startReply(row model.MessageRow, m *mime.Message, all bool) {
	replying := map[string]bool{}
	for _, e := range w.account.OwnEmails() {
		replying[e] = true
	}
	originalTo, originalCc, sender := row.To, row.Cc, row.From
	var replyTo []model.Address
	if m != nil {
		originalTo, originalCc = modelAddresses(m.To), modelAddresses(m.Cc)
		if len(m.From) > 0 {
			sender = model.Address{Name: m.From[0].Name, Email: m.From[0].Email}
		}
		replyTo = modelAddresses(m.ReplyTo)
	}
	without := func(list []model.Address, drop func(string) bool) []model.Address {
		var out []model.Address
		for _, a := range list {
			if !drop(strings.ToLower(a.Email)) {
				out = append(out, a)
			}
		}
		return out
	}
	notOwn := func(e string) bool { return replying[e] }
	// Decrypted mail is one's own only by a protected From (an outer one anyone could forge).
	ownSent := replying[strings.ToLower(sender.Email)]
	switch {
	case ownSent && !w.forgeableFrom:
		w.rec.add(&w.rec.to, without(originalTo, notOwn))
	case len(replyTo) > 0:
		w.rec.add(&w.rec.to, without(replyTo, func(e string) bool { return replying[e] }))
	case !ownSent:
		w.rec.add(&w.rec.to, []model.Address{sender})
	}
	if all {
		w.rec.add(&w.rec.to, without(originalTo, notOwn))
		w.rec.add(&w.rec.cc, without(originalCc, notOwn))
	}
	w.subject = prefixed(row.Subject, w.labels.reply)
	w.inReplyTo = row.MessageIDHeader
	if m != nil {
		w.references = append(w.references, m.References...)
	}
	if row.MessageIDHeader != "" {
		w.references = append(w.references, row.MessageIDHeader)
	}
	if len(w.references) > maxReferences {
		w.references = w.references[len(w.references)-maxReferences:]
	}
	w.thread = row.Thread
	w.signedText("")
	if m != nil {
		w.fit(quoteOf(row, *m, w.labels, w.zone()))
	}
}

// startForward: the original quoted, and its parts the quote does not show attached as files
// first, then the quote's pictures in the room left.
func (w *writer) startForward(row model.MessageRow, m mime.Message) {
	w.subject = prefixed(row.Subject, w.labels.forward)
	q := quoteOf(row, m, w.labels, w.zone())
	w.attachOriginals(m.Attachments, q.inline, true)
	w.fit(q)
	w.signedText("")
}

// openDraft takes a kept draft as it is: its recipients (but the lists the request gives), subject, threading and Message-ID, its
// own part as written, its quote cleaned again and its attachments within the limit.
func (w *writer) openDraft(row model.MessageRow, m mime.Message) {
	w.replaces = row.ID
	w.calendar = m.Calendar != nil
	w.thread = row.Thread
	for _, l := range []struct {
		given []string
		list  *[]model.Address
		kept  []mime.Address
	}{{w.req.To, &w.rec.to, m.To}, {w.req.Cc, &w.rec.cc, m.Cc}, {w.req.Bcc, &w.rec.bcc, m.Bcc}} {
		if len(l.given) == 0 {
			w.rec.add(l.list, modelAddresses(l.kept))
		}
	}
	w.subject = m.Subject
	if len(m.InReplyTo) > 0 {
		w.inReplyTo = m.InReplyTo[0]
	}
	w.references = m.References
	for _, id := range []string{m.MessageID, row.MessageIDHeader} {
		if id != "" && mime.CanWriteMessageID(id) {
			w.messageID = id
			break
		}
	}
	text := strings.ReplaceAll(m.TextBody, "\r\n", "\n")
	var shown []mime.Attachment
	if own, q, ok := splitDraftHTML(m.HTMLBody, m.Attachments); m.HasHTML && ok {
		w.ownHTML, w.ownHasHTML = cleanOwn(own), true
		if at := strings.Index(text, "\n\n"+quoteLine+"\n"); at >= 0 {
			text = text[:at]
		} else {
			text = textFromHTML(w.ownHTML)
		}
		shown = q.inline
		w.quote = &q
	} else if m.HasHTML {
		w.ownHTML, w.ownHasHTML = cleanOwn(m.HTMLBody), true
	}
	w.ownText = text
	// The quote's pictures go with it; the draft's other parts are attached in the room they leave.
	q := w.quote
	w.quote = nil
	w.attachOriginals(m.Attachments, shown, false)
	if q != nil {
		w.fit(*q)
	}
}

// picturesShown is whether a compose screen shows the web pictures of the message started from
// row (once it is opened): always for a new message and for a draft whose quote was split off (the
// editor holds the owner's part alone); a draft whose quote is in its body (another client's) as a
// reply to the message it answers would, false when that is not known; else as picturesFrom says.
func (w *writer) picturesShown(ctx context.Context, row model.MessageRow) bool {
	switch {
	case w.req.Kind == KindNew:
		return true
	case w.req.Kind != KindDraft:
		return w.picturesFrom(ctx, row)
	case w.quote != nil:
		return true
	case w.inReplyTo == "" || w.deps.Answered == nil:
		return false
	}
	answered, ok := w.deps.Answered(ctx, row.Account, w.inReplyTo)
	return ok && w.picturesFrom(ctx, answered)
}

// picturesFrom is whether the web pictures of a message answered or forwarded show: the owner's
// own (one sent from the account), or one whose sender's pictures are downloaded without asking;
// never one that came encrypted.
func (w *writer) picturesFrom(ctx context.Context, row model.MessageRow) bool {
	if w.encryptedOriginal {
		return false
	}
	if slices.Contains(w.account.OwnEmails(), strings.ToLower(row.From.Email)) {
		return true
	}
	return w.deps.PicturesAllowed != nil && w.deps.PicturesAllowed(ctx, row)
}

// signature is the signature the message carries: the sender's own when it has one, else the
// account's, by who writes it.
func (w *writer) signature() string {
	if w.sender.OwnSignature && !strings.EqualFold(w.sender.Email, w.account.Email) {
		return strings.TrimFunc(w.sender.Signature, unicode.IsSpace)
	}
	return signatureOf(w.account, w.req.Writer, w.req.Locale)
}

// signedText makes the owner's part the text with the account's signature under it.
func (w *writer) signedText(text string) {
	w.words, w.sig, w.useSpans = text, w.signature(), true
}

// ownPart takes the request's text or HTML as the owner's part: under it the account's signature,
// except when the request is the message whole, or a draft's whose signature it keeps (keepsSignature).
func (w *writer) ownPart(r Request) {
	text := r.Text
	if text == "" {
		text = textFromHTML(r.HTML)
	}
	signature := w.signature()
	if r.Whole || (r.Kind == KindDraft && !w.keepsSignature(text, signature)) {
		signature = ""
	}
	w.words, w.sig, w.useSpans = text, signature, true
	if r.HTML == "" {
		return
	}
	w.useSpans = false
	w.ownText = withSignature(text, signature)
	w.ownHTML, w.ownHasHTML = cleanOwn(r.HTML), true
	if signature != "" {
		w.ownHTML += markedSignature(signature)
	}
}

// keepsSignature is whether a draft's new text is to get the signature under it: the draft as kept
// ended with it, and the new text does not hold it. A signature the owner took out stays out, and
// one the draft carried that is not this writer's (the app's under an agent's text) is not added to.
func (w *writer) keepsSignature(text, signature string) bool {
	normal := func(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }
	signature = strings.TrimFunc(normal(signature), unicode.IsSpace)
	if signature == "" {
		return false
	}
	kept := strings.TrimRightFunc(normal(w.ownText), unicode.IsSpace)
	return strings.HasSuffix(kept, signature) && !strings.Contains(normal(text), signature)
}

// zone is where the quote's date is told.
func (w *writer) zone() *time.Location {
	if w.deps.Location != nil {
		return w.deps.Location
	}
	return time.Local
}

// now is the time in whole seconds, as a Date header and every synced message carry it.
func (w *writer) now() time.Time {
	if w.deps.Now != nil {
		return w.deps.Now().Truncate(time.Second)
	}
	return time.Now().Truncate(time.Second)
}

// write writes the message: the owner's part, then the quote; the files, then the quote's pictures.
func (w *writer) write() (Draft, error) {
	if w.attachmentBytes() > w.limit {
		return Draft{}, ErrTooLarge
	}
	text, html, hasHTML := w.ownText, w.ownHTML, w.ownHasHTML
	if w.useSpans {
		text = withSignature(w.words, w.sig)
		html, hasHTML = signedHTML(w.words, w.sig, w.quote != nil)
	}
	if w.quote != nil {
		text += w.quote.plain()
		html, hasHTML = html+w.quote.htmlQuote(), true
	}
	if !hasHTML {
		html = ""
	}
	if w.messageID == "" {
		w.messageID = w.mint()
	}
	attachments := append([]mime.Attachment{}, w.files...)
	if w.quote != nil {
		attachments = append(attachments, w.quote.inline...)
	}
	date := w.now()
	out := mime.Outgoing{
		From: mime.Address{Name: w.sender.Name, Email: w.sender.Email},
		To:   mimeAddresses(w.rec.to), Cc: mimeAddresses(w.rec.cc), Bcc: mimeAddresses(w.rec.bcc),
		Subject: w.subject, TextBody: text, HTMLBody: html, Attachments: attachments,
		InReplyTo: w.inReplyTo, References: w.references, Date: date, MessageID: w.messageID,
	}
	raw, err := mime.Write(out, true)
	switch {
	case errors.Is(err, mime.ErrTooLarge), errors.Is(err, mime.ErrTooManyParts):
		return Draft{}, ErrTooLarge
	case err != nil:
		return Draft{}, ErrNotWritable
	}
	thread := w.thread
	if thread == "" {
		thread = model.ThreadID(w.messageID)
	}
	return Draft{
		Account: w.account.ID, From: model.Address{Name: w.sender.Name, Email: w.sender.Email}, Raw: raw, MessageID: w.messageID, Subject: w.subject, Recipients: w.rec.all(),
		To: w.rec.to, Cc: w.rec.cc, Bcc: w.rec.bcc, Thread: thread, Preview: preview(text), Date: date,
		HasAttachment: len(w.files) > 0, Files: len(w.files), Replaces: w.replaces, LeftOut: w.leftOut, Quoted: w.quote != nil,
	}, nil
}

// mint is a Message-ID on the sending address's domain (ComposeModel.mintMessageID).
func (w *writer) mint() string {
	from := w.sender.Email
	if w.deps.MintMessageID != nil {
		if id := w.deps.MintMessageID(from); mime.CanWriteMessageID(id) {
			return id
		}
	}
	return mime.NewMessageID(from)
}

// knownPrefixes are the reply and forward prefixes not piled on.
var knownPrefixes = []string{"re:", "sv:", "aw:", "fw:", "fwd:", "vb:", "vs:", "wg:", "tr:"}

// prefixed is "Re: Subject", without piling prefixes on ("Re: Sv: AW: Subject" becomes "Re: Subject").
func prefixed(subject, prefix string) string {
	rest := subject
	for range 10 {
		trimmed := strings.TrimLeftFunc(rest, unicode.IsSpace)
		found := ""
		for _, p := range knownPrefixes {
			if len(trimmed) >= len(p) && strings.EqualFold(trimmed[:len(p)], p) {
				found = p
				break
			}
		}
		rest = trimmed
		if found == "" {
			break
		}
		rest = trimmed[len(found):]
	}
	return prefix + " " + strings.TrimLeftFunc(rest, unicode.IsSpace)
}

// headerText is a header's text as the writer writes it: CR, LF and NUL gone, other control
// characters spaces.
func headerText(v string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\r' || r == '\n' || r == 0:
			return -1
		case (r < 0x20 && r != '\t') || r == 0x7f:
			return ' '
		}
		return r
	}, v)
}

// preview is the text's lines joined, at most 200 characters.
func preview(text string) string {
	return prefixRunes(strings.Join(strings.FieldsFunc(text, isNewline), " "), maxPreview)
}

// start is what a compose screen starts from, as the message stands once started (before the
// request's own changes); reply says it is a reply, unquoted when its original could not be had.
func (w *writer) start(reply bool) Start {
	s := Start{Signature: w.signature(), Reply: w.inReplyTo != "", Calendar: w.calendar, Files: []StartFile{}, FromGone: w.fromGone,
		RemotePictures: w.remotePictures}
	s.SignatureHTML = signatureHTML(s.Signature)
	if w.useSpans {
		s.Text = withSignature(w.words, w.sig)
		// The signature always comes marked in HTML, so a compose screen can find it.
		if html, has := signedHTML(w.words, w.sig, w.sig != ""); has {
			s.HTML = html
		}
	} else {
		s.Text = w.ownText
		if w.ownHasHTML {
			s.HTML = w.ownHTML
		}
	}
	if w.quote != nil {
		s.QuoteHeader, s.QuoteText = append([]string{}, w.quote.header...), w.quote.text
		for _, p := range w.quote.inline {
			s.QuotePictures += len(p.Data)
		}
	} else if reply {
		s.Unquoted = true
	}
	for i, f := range w.files {
		file := StartFile{Index: w.sources[i], Name: f.Filename, Type: f.MIMEType, Size: len(f.Data)}
		if f.Inline {
			file.ContentID = f.ContentID
		}
		s.Files = append(s.Files, file)
	}
	switch {
	case w.encryptedOriginal && w.opened:
		s.Original = OriginalDecrypted
	case w.encryptedOriginal:
		s.Original = OriginalFailed
	}
	return s
}
