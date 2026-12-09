// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// MaxPictureSenders is the most senders the list of those whose pictures are downloaded keeps.
const MaxPictureSenders = store.MaxPictureSenders

// The errors of allowing pictures from a message's domain.
var (
	// ErrPictureSendersFull: the list holds MaxPictureSenders already, and nothing was added.
	ErrPictureSendersFull = errors.New("mail: the list of senders whose pictures are downloaded is full")
	// ErrPicturesNeverThere: the message is where pictures are never downloaded unasked (Junk,
	// Trash, Sent, Drafts).
	ErrPicturesNeverThere = errors.New("mail: pictures are never downloaded unasked there")
	// ErrBodyNotHeld: the message as it came is not held here yet, so its verdict is not known.
	ErrBodyNotHeld = errors.New("mail: the message is not held here yet")
	// ErrNotVouched: the owner's own server does not vouch the message passed DMARC for its
	// From domain.
	ErrNotVouched = errors.New("mail: the message's domain is not vouched for")
)

// AllowPictures keeps a sender (an address or a domain) whose pictures are downloaded without
// asking from now on.
func (c *Coordinator) AllowPictures(ctx context.Context, sender string) error {
	ctx = ownersOwn(ctx)
	err := c.cfg.Store.AllowPictures(ctx, sender)
	if errors.Is(err, store.ErrPictureSendersFull) {
		return ErrPictureSendersFull
	}
	return storeErr(err)
}

// ForgetPictures takes a sender off that list.
func (c *Coordinator) ForgetPictures(ctx context.Context, sender string) error {
	ctx = ownersOwn(ctx)
	return storeErr(c.cfg.Store.ForgetPictures(ctx, sender))
}

// PictureSenders is the senders whose pictures are downloaded without asking, in order.
func (c *Coordinator) PictureSenders(ctx context.Context) ([]string, error) {
	list, err := c.cfg.Store.PictureSenders(ctx)
	return list, storeErr(err)
}

// PicturesAllowed is whether an opened message's pictures are downloaded without the owner asking
// for them: its sender's address is on the list, or its domain is and the owner's own server
// vouches the message passed DMARC for that domain (Opened.DMARCPass); and picturesMayBeAllowed.
func (c *Coordinator) PicturesAllowed(ctx context.Context, o Opened, kind model.FolderKind) (bool, error) {
	if !picturesMayBeAllowed(o, kind) {
		return false, nil
	}
	allowed, err := c.cfg.Store.PicturesAllowed(ctx, o.Row.From.Email, o.DMARCPass)
	return allowed, storeErr(err)
}

// picturesAllowedFor is whether the message's pictures are downloaded without the owner asking,
// as reading it says (PicturesAllowed), told from its own headers: nothing is fetched. False when
// that can't be told.
func (c *Coordinator) picturesAllowedFor(ctx context.Context, row model.MessageRow) bool {
	folder, err := c.Folder(ctx, row.Folder)
	if err != nil {
		return false
	}
	vouched := ""
	if raw, err := c.openedHeaders(ctx, row); err == nil {
		if account, err := c.cfg.Store.Account(ctx, row.Account); err == nil {
			vouched = dmarcVouched(raw, account)
		}
	}
	allowed, err := c.PicturesAllowed(ctx, Opened{Row: row, DMARCPass: vouched}, folder.Kind)
	return err == nil && allowed
}

// PictureChoices is what Always download may offer for an opened message: its sender's address,
// and their domain when the list would keep it (model.PictureChoices) and the owner's own server
// vouches this message passed DMARC for it, so a domain is offered only where it would work; both
// "" where its pictures are never downloaded unasked.
func PictureChoices(o Opened, kind model.FolderKind) (address, domain string) {
	if !picturesMayBeAllowed(o, kind) {
		return "", ""
	}
	address, domain = model.PictureChoices(o.Row.From.Email)
	if domain == "" || domain != o.DMARCPass {
		domain = ""
	}
	return address, domain
}

// picturesMayBeAllowed is whether a message's pictures may ever be downloaded unasked, kind being
// its folder's: never in Junk or the Trash, never the owner's own mail (Sent, Drafts, which holds
// what waits to be sent too) or a folder no longer held, and never content that may not fetch
// pictures at all (ProtectionFacts.AllowsRemoteContent: decrypted content that may have been
// changed on the way), and never mail marked phishing, whose sender is likely forged.
func picturesMayBeAllowed(o Opened, kind model.FolderKind) bool {
	switch kind {
	case model.FolderJunk, model.FolderTrash, model.FolderSent, model.FolderDrafts, "":
		return false
	}
	if o.Row.IsPhishing {
		return false
	}
	return o.Facts == nil || o.Facts.AllowsRemoteContent()
}

// openedHeaders is what the message's headers are read from for its domain: its body held, or,
// for a message shown from its parts (read, its whole body on its way), the header block it came
// with. ErrBodyNotHeld for a message neither held nor read.
func (c *Coordinator) openedHeaders(ctx context.Context, row model.MessageRow) ([]byte, error) {
	if !row.HasBody {
		parts, err := c.cfg.Store.Parts(ctx, row.ID)
		if err != nil {
			return nil, storeErr(err)
		}
		if len(parts) == 0 {
			return nil, ErrBodyNotHeld
		}
		header, err := c.cfg.Store.Header(ctx, row.ID)
		if err != nil {
			return nil, storeErr(err)
		}
		if len(header) == 0 {
			return nil, ErrBodyNotHeld
		}
		return header, nil
	}
	raw, err := c.cfg.Store.Body(ctx, row.ID)
	if err != nil {
		return nil, storeErr(err)
	}
	// A body let go of to make room since the row was read is not held either.
	if raw == nil {
		return nil, ErrBodyNotHeld
	}
	return raw, nil
}

// VouchedDomain is the message's From domain when a domain entry for it would allow the message:
// the owner's own server vouches it passed DMARC for that domain, and the message is not where
// pictures are never downloaded unasked. It reads only the message's own headers, held or shown from its parts: nothing is
// fetched, and no protection opens it.
func (c *Coordinator) VouchedDomain(ctx context.Context, id model.MessageID) (string, error) {
	row, err := c.cfg.Store.Message(ctx, id)
	if err != nil {
		return "", storeErr(err)
	}
	folder, err := c.Folder(ctx, row.Folder)
	if err != nil {
		return "", err
	}
	if !picturesMayBeAllowed(Opened{Row: row}, folder.Kind) {
		return "", ErrPicturesNeverThere
	}
	raw, err := c.openedHeaders(ctx, row)
	if err != nil {
		return "", err
	}
	account, err := c.cfg.Store.Account(ctx, row.Account)
	if err != nil {
		return "", storeErr(err)
	}
	vouched := dmarcVouched(raw, account)
	if _, domain := model.PictureChoices(row.From.Email); domain == "" || domain != vouched {
		return "", ErrNotVouched
	}
	return vouched, nil
}
