// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// Opening text first. An open of a message not held fetches, by its BODYSTRUCTURE, its text parts
// (each with its MIME header, so it reads as the message has it) and holds them by section
// (store.SetParts); the message is shown from them, and its whole body, the server's exact bytes,
// follows as background work and replaces them. A body is never put together from parts.
// Encrypted and signed mail (by its structure, or inline PGP in its text) is fetched whole at once:
// its check needs the exact bytes, and no part of it is held.

// textFirstOver is the size above which an open shows a message's text first. A message this size
// or smaller is fetched whole in one round trip: text first takes two (its structure, then its
// parts) and a third for the whole, each a hundred milliseconds or more on a phone's network,
// while 128 KiB comes in about that time on an ordinary one.
const textFirstOver = 128 << 10

// The bounds on what is fetched as parts: a message with more text parts, or more text, than this
// is fetched whole (its text is then most of it anyway).
const (
	maxTextParts = 8
	maxTextBytes = 4 << 20
)

// mimeSuffix names a part's MIME header among its parts (RFC 9051 §6.4.5).
const mimeSuffix = ".MIME"

// textFirst is whether an open of the row shows its text first: not held, large enough to be
// worth it, and not protected by what its sync saw.
func textFirst(row model.MessageRow) bool {
	return !row.HasBody && row.Size > textFirstOver && !row.IsProtected
}

// OpenText is the owner's open of a message not held: its text parts are fetched and held, and
// shown is true; the message is fetched whole instead (shown false, what was kept in k) when it is
// small, protected, of one part, or its text is inline PGP. On the owner's connection.
func (s *Syncer) OpenText(ctx context.Context, message model.MessageID) (shown bool, k kept, err error) {
	if s.isRetired() {
		return false, kept{}, closedErr()
	}
	row, folder, held, err := s.bodyTarget(ctx, message)
	if err != nil || held {
		return false, kept{}, err
	}
	if !textFirst(row) {
		k, err := s.TakeBody(ctx, message)
		return false, k, err
	}
	var parts []store.Part
	err = s.withLease(ctx, RoleOwner, func(ctx context.Context, c *imap.Client) error {
		if _, err := c.Select(ctx, folder.Path); err != nil {
			return imapErr(err)
		}
		structure, err := c.Structure(ctx, row.UID)
		if err != nil {
			return imapErr(err)
		}
		if sections, ok := textSections(structure); ok {
			got, err := c.Parts(ctx, row.UID, sections)
			if err != nil {
				return imapErr(err)
			}
			if parts = partsOf(sections, got); len(parts) > 0 && !inlineProtected(parts) {
				return nil
			}
		}
		parts = nil
		data, err := c.Body(ctx, row.UID)
		if err != nil {
			return imapErr(err)
		}
		k, err = keepWhole(ctx, s.store, s.protections, s.Account(), row, folder.Kind, data, s.tell)
		return err
	})
	if err != nil || parts == nil {
		return false, k, err
	}
	if err := s.store.SetParts(ctx, message, parts); err != nil {
		return false, kept{}, storeErr(err)
	}
	return true, kept{}, nil
}

// textSections is the sections an open fetches of a message of these parts to show its text: each
// text part's MIME header and body. False when the message is to be fetched whole: a protected
// part, a single part (its text is the message), no text, or more text than maxTextBytes.
func textSections(structure []imap.StructurePart) ([]string, bool) {
	if len(structure) < 2 {
		return nil, false
	}
	var out []string
	total := 0
	for _, p := range structure {
		if p.Protected {
			return nil, false
		}
		if !isText(p) {
			continue
		}
		total += max(p.Size, 0)
		if len(out) == 2*maxTextParts || total > maxTextBytes {
			return nil, false
		}
		out = append(out, p.Section+mimeSuffix, p.Section)
	}
	return out, len(out) > 0
}

// isText is a part that is the message's text: text/plain or text/html not marked an attachment.
func isText(p imap.StructurePart) bool {
	return p.Type == "text" && (p.Subtype == "plain" || p.Subtype == "html") && !strings.EqualFold(p.Disposition, "attachment")
}

// partsOf is what the server answered for sections, in their order, as parts to hold: a part only
// with its MIME header, marked decoded when the server decoded it (BINARY).
func partsOf(sections []string, got map[string]imap.SectionPart) []store.Part {
	var out []store.Part
	for _, section := range sections {
		if strings.HasSuffix(section, mimeSuffix) {
			continue
		}
		head, okHead := got[section+mimeSuffix]
		body, okBody := got[section]
		if !okHead || !okBody {
			continue
		}
		out = append(out, store.Part{Section: section + mimeSuffix, Data: head.Data},
			store.Part{Section: section, Data: body.Data, Decoded: body.Decoded})
	}
	return out
}

// inlineArmor is how an inline OpenPGP message or signature starts (RFC 9580 §6.2).
const inlineArmor = "-----BEGIN PGP "

// inlineProtected is whether the text of parts is inline PGP, which is read only whole.
func inlineProtected(parts []store.Part) bool {
	for _, e := range textEntities(parts) {
		if strings.Contains(e.TextBody, inlineArmor) || strings.Contains(e.HTMLBody, inlineArmor) {
			return true
		}
	}
	return false
}

// textEntities is each text part of parts read as the message has it: its MIME header and body,
// its transfer encoding undone (unless the part is held decoded) and its charset read.
func textEntities(parts []store.Part) []mime.Message {
	heads := map[string][]byte{}
	for _, p := range parts {
		if section, ok := strings.CutSuffix(p.Section, mimeSuffix); ok {
			heads[section] = p.Data
		}
	}
	var out []mime.Message
	for _, p := range parts {
		head, ok := heads[p.Section]
		if !ok {
			continue
		}
		if p.Decoded {
			head = withoutTransferEncoding(head)
		}
		entity := make([]byte, 0, len(head)+len(p.Data)+4)
		entity = append(entity, head...)
		if !bytes.HasSuffix(head, []byte("\r\n\r\n")) && !bytes.HasSuffix(head, []byte("\n\n")) {
			entity = append(entity, "\r\n"...)
		}
		entity = append(entity, p.Data...)
		if m, err := mime.Parse(entity, mime.DefaultLimits()); err == nil {
			out = append(out, m)
		}
	}
	return out
}

// withoutTransferEncoding is a MIME header without its Content-Transfer-Encoding field (folded
// lines included): the header of a part held decoded, whose bytes are no longer so encoded.
func withoutTransferEncoding(head []byte) []byte {
	out := make([]byte, 0, len(head))
	skipping := false
	for line := range bytes.Lines(head) {
		folded := len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
		if !folded {
			name, _, _ := bytes.Cut(line, []byte(":"))
			skipping = strings.EqualFold(strings.TrimSpace(string(name)), "Content-Transfer-Encoding")
		}
		if !skipping {
			out = append(out, line...)
		}
	}
	return out
}

// OpenConversation fetches and keeps the bodies of ids not held, the messages of a conversation the
// owner opens, in one set per folder (UID FETCH of them all), on the owner's connection: what was
// kept, each message and its twins.
func (s *Syncer) OpenConversation(ctx context.Context, ids []model.MessageID) error {
	_, err := s.openConversation(ctx, ids)
	return err
}

func (s *Syncer) openConversation(ctx context.Context, ids []model.MessageID) (kept, error) {
	if s.isRetired() {
		return kept{}, closedErr()
	}
	type target struct {
		row    model.MessageRow
		folder model.Folder
	}
	byFolder := map[model.FolderID][]target{}
	var order []model.FolderID
	for _, id := range ids {
		row, folder, held, err := s.bodyTarget(ctx, id)
		if err != nil || held {
			continue
		}
		if _, ok := byFolder[folder.ID]; !ok {
			order = append(order, folder.ID)
		}
		byFolder[folder.ID] = append(byFolder[folder.ID], target{row, folder})
	}
	var all kept
	for _, f := range order {
		targets := byFolder[f]
		byUID := make(map[uint32]model.MessageRow, len(targets))
		uids := make([]uint32, 0, len(targets))
		within := 0
		for _, t := range targets {
			byUID[t.row.UID] = t.row
			uids = append(uids, t.row.UID)
			if t.row.Size > 0 {
				within = saturating(within, t.row.Size)
			} else {
				within = saturating(within, maxOpenedBody)
			}
		}
		folder := targets[0].folder
		err := s.withLease(ctx, RoleOwner, func(ctx context.Context, c *imap.Client) error {
			// A body another fetch has on its way already is left to it.
			ids := make([]model.MessageID, 0, len(targets))
			for _, t := range targets {
				ids = append(ids, t.row.ID)
			}
			mine, _ := s.claimDownloads(ids...)
			if len(mine) == 0 {
				return nil
			}
			defer s.endDownloads(mine)
			uids := uids[:0:0]
			for _, t := range targets {
				if slices.Contains(mine, t.row.ID) {
					uids = append(uids, t.row.UID)
				}
			}
			if _, err := c.Select(ctx, folder.Path); err != nil {
				return imapErr(err)
			}
			err := c.FetchBodiesWithin(ctx, uids, within, func(uid uint32, raw []byte) error {
				row, ok := byUID[uid]
				if !ok || len(raw) == 0 {
					return nil
				}
				k, err := keepWhole(ctx, s.store, s.protections, s.Account(), row, folder.Kind, raw, s.tell)
				all.bytes += k.bytes
				all.ids = append(all.ids, k.ids...)
				return err
			})
			return imapErr(err)
		})
		if err != nil {
			return all, err
		}
	}
	return all, nil
}

// maxOpenedBody is what a message whose size is not known may come to when opened: the largest
// message the IMAP client reads.
const maxOpenedBody = 64 << 20

// takeWhole is TakeBody as work of role r: the whole body after the open showed its parts is
// background work, behind the owner's own and ahead of fetching ahead.
func (s *Syncer) takeWhole(ctx context.Context, message model.MessageID, r Role) (kept, error) {
	return s.takeWholeAs(ctx, message, r, keepWhole)
}

// takeWholeAs is takeWhole, the body kept by keep (keepWholeAhead for background work: nothing
// decrypted for a message the owner has not opened). Whoever has a connection first fetches: a
// body on its way already (another open's, the whole behind the parts, a conversation's set) is
// waited for, never fetched a second time, and a fetch still waiting for its connection never
// holds up one that has its own (the owner's goes ahead of the background's).
func (s *Syncer) takeWholeAs(ctx context.Context, message model.MessageID, r Role, keep func(context.Context, *store.Store,
	*Protections, model.Account, model.MessageRow, model.FolderKind, []byte, func(Change)) (kept, error)) (kept, error) {
	if s.isRetired() {
		return kept{}, closedErr()
	}
	for {
		row, folder, held, err := s.bodyTarget(ctx, message)
		if err != nil || held {
			return kept{}, err
		}
		var k kept
		var coming <-chan struct{}
		err = s.withLease(ctx, r, func(ctx context.Context, c *imap.Client) error {
			mine, others := s.claimDownloads(message)
			if len(mine) == 0 {
				coming = others[0]
				return nil
			}
			defer s.endDownloads(mine)
			if _, err := c.Select(ctx, folder.Path); err != nil {
				return imapErr(err)
			}
			data, err := c.Body(ctx, row.UID)
			if err != nil {
				return imapErr(err)
			}
			k, err = keep(ctx, s.store, s.protections, s.Account(), row, folder.Kind, data, s.tell)
			return err
		})
		if err != nil || coming == nil {
			return k, err
		}
		if err := s.awaitDownload(ctx, coming); err != nil {
			return kept{}, err
		}
	}
}

// awaitDownload waits until another fetch's download of a body (coming) has ended, counted in
// awaiting meanwhile.
func (s *Syncer) awaitDownload(ctx context.Context, coming <-chan struct{}) error {
	s.mu.Lock()
	s.awaiting++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.awaiting--
		s.mu.Unlock()
	}()
	select {
	case <-coming:
		return nil
	case <-ctx.Done():
		return &SyncError{Kind: KindCancelled, Err: ctx.Err()}
	}
}

// claimDownloads takes the messages of ids whose bodies no one is fetching now as this fetch's
// (mine), to end with endDownloads, and answers, for each one someone is, when that ends.
func (s *Syncer) claimDownloads(ids ...model.MessageID) (mine []model.MessageID, others []<-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.downloads == nil {
		s.downloads = map[model.MessageID]chan struct{}{}
	}
	for _, id := range ids {
		if ch, ok := s.downloads[id]; ok {
			others = append(others, ch)
			continue
		}
		s.downloads[id] = make(chan struct{})
		mine = append(mine, id)
	}
	return mine, others
}

// endDownloads ends the downloads claimDownloads gave this fetch: whoever waits for one reads it.
func (s *Syncer) endDownloads(ids []model.MessageID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if ch, ok := s.downloads[id]; ok {
			close(ch)
			delete(s.downloads, id)
		}
	}
}

// wholeAfterPartsLimit is how long fetching a whole body behind its parts may take: a message as
// large as a server sends (tens of MB) on a slow phone network.
const wholeAfterPartsLimit = 15 * time.Minute

// textOpener is a syncer that opens a message text first (IMAP's; Graph gives a message's MIME only
// whole).
type textOpener interface {
	OpenText(ctx context.Context, message model.MessageID) (bool, kept, error)
}

// wholeTaker is a syncer that fetches a whole body as work of a role of its connection broker.
type wholeTaker interface {
	takeWhole(ctx context.Context, message model.MessageID, r Role) (kept, error)
}

// conversationOpener is a syncer that fetches a conversation's bodies in one set.
type conversationOpener interface {
	openConversation(ctx context.Context, ids []model.MessageID) (kept, error)
}

// openFromParts is the open of row, not held, from its parts: those held, or those its syncer
// fetches now when it shows text first; its whole body is then fetched behind it. ok is false when
// it is not shown from parts (it is to be read whole), and took is how long a fetch took then
// (the syncer fetched it whole itself).
func (c *Coordinator) openFromParts(ctx context.Context, row model.MessageRow) (o Opened, ok bool, took time.Duration, err error) {
	parts, err := c.cfg.Store.Parts(ctx, row.ID)
	if err != nil {
		return Opened{}, false, 0, storeErr(err)
	}
	if len(parts) == 0 {
		if !textFirst(row) {
			return Opened{}, false, 0, nil
		}
		s, has := c.current(ctx)[row.Account]
		opener, isOpener := s.(textOpener)
		if !has || !isOpener {
			return Opened{}, false, 0, nil
		}
		started := time.Now()
		shown, k, err := opener.OpenText(ctx, row.ID)
		took = time.Since(started)
		if err != nil {
			return Opened{}, false, 0, err
		}
		if !shown {
			c.tookBodyBehind(ctx, s, row.ID, k)
			return Opened{}, false, took, nil
		}
		if parts, err = c.cfg.Store.Parts(ctx, row.ID); err != nil {
			return Opened{}, false, 0, storeErr(err)
		}
	}
	o, ok = c.shownFromParts(ctx, row, parts)
	if !ok {
		return Opened{}, false, took, nil
	}
	o.Fetched, o.FetchTook = took > 0, took
	c.wholeSoon(ctx, row)
	return o, true, took, nil
}

// shownFromParts is row read from its parts and the header block its sync kept: its text, its
// HTML, its attachments as its structure names them; false when it cannot be (no header kept, no
// text read).
func (c *Coordinator) shownFromParts(ctx context.Context, row model.MessageRow, parts []store.Part) (Opened, bool) {
	header, err := c.cfg.Store.Header(ctx, row.ID)
	if err != nil || len(header) == 0 {
		return Opened{}, false
	}
	head, err := mime.ParseHeaders(header, mime.DefaultLimits())
	if err != nil {
		return Opened{}, false
	}
	account, err := c.cfg.Store.Account(ctx, row.Account)
	if err != nil {
		return Opened{}, false
	}
	fields, _ := headerFields(header)
	o := Opened{Row: row, ReplyTo: modelAddresses(head.ReplyTo), Bcc: modelAddresses(head.Bcc), Headers: fields,
		DMARCPass: vouchedBy(fields, account), Unsubscribe: unsubscribeFor(fields, row.From, account), FromParts: true}
	texts := textEntities(parts)
	if len(texts) == 0 {
		return Opened{}, false
	}
	var text, html string
	hasText, hasHTML := false, false
	for _, e := range texts {
		if e.HasText && !hasText {
			text, hasText = e.TextBody, true
		}
		if e.HasHTML && !hasHTML {
			html, hasHTML = e.HTMLBody, true
		}
	}
	o.Text = text
	if !hasText && hasHTML {
		o.Text = mime.Text(html)
	}
	if len(o.Text) > maxOpenedText {
		o.Text, o.TextShortened = prefix(o.Text, maxOpenedText), true
	}
	if hasHTML && len(html) <= maxOpenedHTML {
		o.HTML = html
	}
	listed, err := c.listedParts(ctx, row.ID)
	if err != nil {
		return Opened{}, false
	}
	o.Parts = listed
	return o, true
}

// listedParts are the message's attachments as its sync listed them (its structure), in the order
// and with the indexes Open gives them once its body is held (numbered); none when its sync
// listed none.
func (c *Coordinator) listedParts(ctx context.Context, id model.MessageID) ([]Part, error) {
	list, err := c.cfg.Store.Attachments(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []Part
	for _, a := range list {
		out = append(out, Part{Name: a.Name, Type: a.Type, Size: a.Size, Inline: a.Inline, File: !a.Inline,
			Calendar: strings.HasPrefix(strings.ToLower(a.Type), "text/calendar")})
	}
	return out, nil
}

// Files are the message's attachments as Open lists them, read from the list its sync kept when
// there is one, without reading its body; else from its body (Open). A message a protection opened
// is read in its own order, so always from its body.
func (c *Coordinator) Files(ctx context.Context, row model.MessageRow) ([]Part, error) {
	if !row.IsProtected {
		if listed, err := c.listedParts(ctx, row.ID); err == nil && len(listed) > 0 {
			return listed, nil
		}
	}
	o, err := c.Open(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	return o.Parts, nil
}

// wholeSoon fetches the whole body of row, shown from its parts, as background work: on the
// coordinator's run once started (else on its own, apart from ctx, until Stop), once at a time per
// message.
func (c *Coordinator) wholeSoon(ctx context.Context, row model.MessageRow) {
	c.mu.Lock()
	if c.wholeComing[row.ID] {
		c.mu.Unlock()
		return
	}
	c.wholeComing[row.ID] = true
	run := c.run
	c.mu.Unlock()
	if run == nil || run.Err() != nil {
		run = context.WithoutCancel(ctx)
	}
	begun := c.goOwn(func() {
		defer func() {
			c.mu.Lock()
			delete(c.wholeComing, row.ID)
			c.mu.Unlock()
		}()
		fetchCtx, cancel := context.WithTimeout(run, wholeAfterPartsLimit)
		defer cancel()
		// Stop ends it, started or not.
		defer context.AfterFunc(c.stopped, cancel)()
		c.wholeAfterParts(fetchCtx, row)
	})
	if !begun {
		c.mu.Lock()
		delete(c.wholeComing, row.ID)
		c.mu.Unlock()
	}
}

// wholeAfterParts fetches and keeps the whole body of row (its parts let go of), as work behind
// the owner's own, hands an invitation to the intake, and tells the message changed: a reader
// showing its parts reads it again.
func (c *Coordinator) wholeAfterParts(ctx context.Context, row model.MessageRow) {
	s, ok := c.current(ctx)[row.Account]
	if !ok {
		return
	}
	var k kept
	var err error
	if t, isTaker := s.(wholeTaker); isTaker {
		k, err = t.takeWhole(ctx, row.ID, RoleSync)
	} else {
		k, err = s.TakeBody(ctx, row.ID)
	}
	if err != nil {
		c.log.Info("whole after parts", "account", string(row.Account), "code", asSync(err).Code())
		return
	}
	c.tookBody(ctx, s, row.ID, k)
	if len(k.ids) > 0 {
		c.mailChanged(row.Account, Change{Folder: row.Folder, Changed: []model.MessageID{row.ID}})
	}
}

// tookBodyBehind is tookBody for an open: what was kept is counted now, and handed to the intake
// as the coordinator's own work, apart from ctx, so the open answers without waiting for the
// calendar's turn and an open the owner left still has its body taken in. When no work may begin
// (stopping, or a pause draining), it is handed over here instead.
func (c *Coordinator) tookBodyBehind(ctx context.Context, s mailSyncer, message model.MessageID, k kept) {
	c.addBodyBytes(int64(k.bytes))
	if len(k.ids) == 0 {
		return
	}
	if !c.goOwn(func() {
		// Apart from the open, and ended by Stop.
		apart, cancel := context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		defer context.AfterFunc(c.stopped, cancel)()
		c.takeIntoCalendar(apart, s.Account(), c.keptForIntake(apart, message, k))
	}) {
		c.takeIntoCalendar(ctx, s.Account(), c.keptForIntake(ctx, message, k))
	}
}

// keptForIntake is what of a fetch of message's body goes to the intake: the message, and its
// copies in the Inbox that are invitations.
func (c *Coordinator) keptForIntake(ctx context.Context, message model.MessageID, k kept) []model.MessageID {
	return append([]model.MessageID{message}, c.inboxInvitations(ctx, k.ids[1:])...)
}

// tookBody counts what a fetch of message's body kept, and hands it to the intake as FetchBody
// does: the message, and its copies in the Inbox that are invitations.
func (c *Coordinator) tookBody(ctx context.Context, s mailSyncer, message model.MessageID, k kept) {
	c.addBodyBytes(int64(k.bytes))
	if len(k.ids) > 0 {
		c.takeIntoCalendar(ctx, s.Account(), c.keptForIntake(ctx, message, k))
	}
}

// OpenConversation starts fetching, in one set per account and folder, the bodies of the
// conversation's messages not held that an open reads whole (those it would show text first are
// left to their own open), and answers at once: the messages held are read meanwhile, and a
// message of the set opened before it is in waits for the set rather than fetching itself. At
// best: what this does not fetch, each message's open fetches. The set is the owner's work, apart
// from ctx's end, on the coordinator until Stop.
func (c *Coordinator) OpenConversation(ctx context.Context, rows []model.MessageRow) {
	byAccount := map[model.AccountID][]model.MessageID{}
	for _, r := range rows {
		if !r.HasBody && !textFirst(r) {
			byAccount[r.Account] = append(byAccount[r.Account], r.ID)
		}
	}
	for account, ids := range byAccount {
		s, ok := c.current(ctx)[account]
		opener, isOpener := s.(conversationOpener)
		if !ok || !isOpener || len(ids) < 2 {
			continue
		}
		c.mu.Lock()
		if c.stopped.Err() != nil {
			c.mu.Unlock()
			return
		}
		fetch, cancel := context.WithCancel(context.WithoutCancel(ctx))
		c.wg.Go(func() {
			defer cancel()
			defer context.AfterFunc(c.stopped, cancel)()
			k, err := opener.openConversation(fetch, ids)
			c.addBodyBytes(int64(k.bytes))
			c.takeIntoCalendar(fetch, s.Account(), c.conversationIntake(fetch, ids, k.ids))
			if err != nil {
				c.log.Info("open conversation", "account", string(account), "code", asSync(err).Code())
			}
		})
		c.mu.Unlock()
	}
}

// conversationIntake is what of a conversation's fetch goes to the intake: the messages opened
// whose bodies came, and their copies in the Inbox that are invitations.
func (c *Coordinator) conversationIntake(ctx context.Context, opened, came []model.MessageID) []model.MessageID {
	var own, twins []model.MessageID
	for _, id := range came {
		if slices.Contains(opened, id) {
			own = append(own, id)
		} else {
			twins = append(twins, id)
		}
	}
	return append(own, c.inboxInvitations(ctx, twins)...)
}
