// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// runQueue sends the owner's queued changes in order, with Syncer's outcomes
// (GraphContactSyncer+Queue.swift): a refusal for good fails the change, a 412 keeps both
// versions, the connection, the sign-in or throttling stops the queue (the rest stays queued),
// and Graph's own trouble fails a change only after serverAttempts tries. Then the photos.
func (s *GraphSyncer) runQueue(ctx context.Context, client *graph.Client) error {
	if err := s.repairUnreadable(ctx); err != nil {
		return err
	}
	pending, err := s.cfg.Store.PendingContactChanges(ctx, s.cfg.Account.ID)
	if err != nil {
		return storeErr(err)
	}
	books, err := s.cfg.Store.AddressBooks(ctx, s.cfg.Account.ID)
	if err != nil {
		return storeErr(err)
	}
	for _, change := range pending {
		err := s.send(ctx, change, books, client)
		if err == nil {
			continue
		}
		if !isGraphTrouble(err) || isPassing(err) {
			return err
		}
		attempts, aerr := s.cfg.Store.ContactChangeAttempted(ctx, change.Contact, change.Revision, s.cfg.Now(), tryGap(err))
		if aerr != nil {
			return storeErr(aerr)
		}
		if attempts < serverAttempts {
			return err
		}
		if err := s.failed(ctx, change); err != nil {
			return err
		}
	}
	return s.sendPhotos(ctx, client)
}

// repairUnreadable reads details that cannot be read again from the held Graph JSON before
// anything is sent.
func (s *GraphSyncer) repairUnreadable(ctx context.Context) error {
	found, err := s.cfg.Store.UnreadableContacts(ctx, s.cfg.Account.ID)
	if err != nil {
		return storeErr(err)
	}
	for _, u := range found {
		details, _, _ := ServerVersion(u.VCard)
		if err := s.cfg.Store.RepairContactDetails(ctx, u.Contact, details, nil); err != nil {
			return storeErr(err)
		}
	}
	return nil
}

func (s *GraphSyncer) send(ctx context.Context, change store.PendingContactChange, books []model.AddressBook, client *graph.Client) error {
	switch change.Change {
	case model.ContactCreate:
		return s.sendCreate(ctx, change, books, client)
	case model.ContactDelete:
		return s.sendDelete(ctx, change, books, client)
	}
	contact, ok, err := s.cfg.Store.Contact(ctx, change.Contact)
	if err != nil {
		return storeErr(err)
	}
	id, hasID := graphID(change.Href)
	if !ok || !hasID || change.ETag == "" {
		return s.failed(ctx, change)
	}
	fields := GraphFields(contact.Details)
	if held, ok := graph.FieldsOf(change.VCard); ok {
		// The names Graph holds for the addresses go back with them.
		fields.EmailNames = held.EmailNames
	}
	// A note too long to hold whole, left as it was, goes back whole.
	if full, ok := graph.FullNote(change.VCard, fields.PersonalNotes); ok {
		fields.PersonalNotes = full
	}
	updated, err := client.Update(ctx, id, fields, change.ETag)
	if err != nil {
		return s.refused(ctx, graphErr(err), change, id, client)
	}
	return s.done(ctx, change, graphFolder(change.Href), updated)
}

// sendCreate makes the contact under a create id chosen at its first send and kept. Sent before
// (its answer lost), the contact made then is looked for by that id and brought up to date
// instead of being made again.
func (s *GraphSyncer) sendCreate(ctx context.Context, change store.PendingContactChange, books []model.AddressBook, client *graph.Client) error {
	contact, ok, err := s.cfg.Store.Contact(ctx, change.Contact)
	if err != nil {
		return storeErr(err)
	}
	if !ok {
		return s.failed(ctx, change)
	}
	target, ok, err := s.createTarget(ctx, change, books)
	if err != nil || !ok {
		if err != nil {
			return err
		}
		return s.failed(ctx, change)
	}
	fields := GraphFields(contact.Details)
	err = func() error {
		if target.sentBefore {
			earlier, found, err := client.Find(ctx, target.createID, target.folder)
			if err != nil {
				return graphErr(err)
			}
			if found {
				updated, err := client.Update(ctx, earlier.ID, fields, earlier.ETag)
				if err != nil {
					return graphErr(err)
				}
				return s.done(ctx, change, target.folder.Path, updated)
			}
		}
		made, err := client.Create(ctx, fields, target.createID, target.folder)
		if err != nil {
			return graphErr(err)
		}
		return s.done(ctx, change, target.folder.Path, made)
	}()
	if err != nil && refusedForGood(err) {
		return s.failed(ctx, change)
	}
	return err
}

type graphCreate struct {
	folder     graph.Folder
	createID   string
	sentBefore bool
}

// createTarget is the create's folder and id, and whether it was sent before: kept from an
// earlier send, else chosen and kept now, as "<folder path>#<create id>" in the store's create
// slot. False: no such folder.
func (s *GraphSyncer) createTarget(ctx context.Context, change store.PendingContactChange, books []model.AddressBook) (graphCreate, bool, error) {
	kept, _, ok, err := s.cfg.Store.ContactCreateTarget(ctx, change.Contact)
	if err != nil {
		return graphCreate{}, false, storeErr(err)
	}
	if ok {
		path, createID, split := strings.Cut(kept, "#")
		for _, b := range books {
			if split && b.Href == path {
				return graphCreate{folder: graph.Folder{Path: b.Href, Name: b.Name}, createID: createID, sentBefore: true}, true, nil
			}
		}
		return graphCreate{}, false, nil
	}
	for _, b := range books {
		if b.ID == change.Book {
			createID := newCreateID()
			if err := s.cfg.Store.SetContactCreateTarget(ctx, change.Contact, b.Href+"#"+createID, nil); err != nil {
				return graphCreate{}, false, storeErr(err)
			}
			return graphCreate{folder: graph.Folder{Path: b.Href, Name: b.Name}, createID: createID}, true, nil
		}
	}
	return graphCreate{}, false, nil
}

// sendDelete deletes the contact. One never confirmed by Graph is looked for by its create id
// when it was sent; one Graph no longer has counts as deleted. One held without an ETag is
// deleted without If-Match.
func (s *GraphSyncer) sendDelete(ctx context.Context, change store.PendingContactChange, books []model.AddressBook, client *graph.Client) error {
	id, etag, found := "", "", false
	if hrefID, ok := graphID(change.Href); ok {
		id, etag, found = hrefID, change.ETag, true
	} else {
		kept, _, ok, err := s.cfg.Store.ContactCreateTarget(ctx, change.Contact)
		if err != nil {
			return storeErr(err)
		}
		path, createID, split := strings.Cut(kept, "#")
		for _, b := range books {
			if ok && split && b.Href == path {
				made, there, err := client.Find(ctx, createID, graph.Folder{Path: b.Href, Name: b.Name})
				if err != nil {
					return graphErr(err)
				}
				id, etag, found = made.ID, made.ETag, there
			}
		}
	}
	if !found {
		return s.finished(ctx, change)
	}
	if err := client.Delete(ctx, id, etag); err != nil {
		return s.refused(ctx, graphErr(err), change, id, client)
	}
	return s.finished(ctx, change)
}

// refused handles a refused update or delete: a 412 keeps both versions (a delete Graph no longer
// has is done), a 404 fails an update and finishes a delete, a refusal for good fails the change;
// anything else is returned.
func (s *GraphSyncer) refused(ctx context.Context, err error, change store.PendingContactChange, id string, client *graph.Client) error {
	k, ok := graphKind(err)
	switch {
	case !ok:
		return err
	case k == graph.KindPreconditionFailed:
		server, there, ferr := client.Contact(ctx, id)
		if ferr != nil {
			return graphErr(ferr)
		}
		if !there {
			if change.Change == model.ContactDelete {
				return s.finished(ctx, change)
			}
			return s.failed(ctx, change)
		}
		return storeErr(s.cfg.Store.ContactChangeConflicted(ctx, change.Contact,
			store.ServerContact{ETag: server.ETag, VCard: server.JSON, Details: GraphDetails(server.Fields)}))
	case k == graph.KindNotFound && change.Change == model.ContactDelete:
		return s.finished(ctx, change)
	case refusedForGood(err):
		return s.failed(ctx, change)
	}
	return err
}

// sendPhotos sends the photos the owner gave. Graph keeps a contact's photo apart: it goes to
// /photo/$value as a step of its own once the contact's fields are on Graph, so a failed upload
// is tried again alone, at most serverAttempts times; a refusal for good gives it up at once. A
// photo given up stays the owner's and marks the contact failed. Graph takes no removal there
// (the editor offers none).
func (s *GraphSyncer) sendPhotos(ctx context.Context, client *graph.Client) error {
	waiting, err := s.cfg.Store.PhotosToSend(ctx, s.cfg.Account.ID)
	if err != nil {
		return storeErr(err)
	}
	for _, w := range waiting {
		id, ok := graphID(w.Href)
		if !ok {
			continue
		}
		if w.Photo == nil {
			if err := s.cfg.Store.PhotoSent(ctx, w.Contact, w.Revision); err != nil {
				return storeErr(err)
			}
			continue
		}
		if err := client.SetPhoto(ctx, id, w.Photo); err != nil {
			err = graphErr(err)
			if !isGraphTrouble(err) || isPassing(err) {
				return err
			}
			attempts, aerr := s.cfg.Store.ContactChangeAttempted(ctx, w.Contact, w.Revision, s.cfg.Now(), tryGap(err))
			if aerr != nil {
				return storeErr(aerr)
			}
			if refusedForGood(err) || attempts >= serverAttempts {
				if err := s.cfg.Store.PhotoGivenUp(ctx, w.Contact, w.Revision); err != nil {
					return storeErr(err)
				}
			}
			continue
		}
		if err := s.cfg.Store.PhotoSent(ctx, w.Contact, w.Revision); err != nil {
			return storeErr(err)
		}
		s.keepMovedTag(ctx, w, id, client)
	}
	return nil
}

// keepMovedTag: the upload moved the contact's ETag. Read again, the new tag is kept when nothing
// else changed, so the next edit is no false conflict. When another client changed it meanwhile,
// or it cannot be read, the old tag stays: the next sync reads the contact, and a queued edit
// meets its conflict instead of overwriting the other client's change.
func (s *GraphSyncer) keepMovedTag(ctx context.Context, w store.PhotoToSend, id string, client *graph.Client) {
	moved, ok, err := client.Contact(ctx, id)
	if err != nil || !ok {
		return
	}
	held, ok := graph.FieldsOf(w.ServerCopy)
	if !ok || !GraphDetails(moved.Fields).Equal(GraphDetails(held)) {
		return
	}
	_ = s.cfg.Store.ContactServerCopyMoved(ctx, w.Contact, moved.ETag, moved.JSON)
}

// FetchPhoto reads the contact's photo from Graph (the owner opened its card): kept unless one
// of the owner's waits to be sent. Nothing is said when it cannot be read.
func (s *GraphSyncer) FetchPhoto(ctx context.Context, contact model.ContactID) {
	s.mu.Lock()
	retired := s.retired
	s.mu.Unlock()
	if retired {
		return
	}
	href, err := s.cfg.Store.ContactHref(ctx, contact)
	id, ok := graphID(href)
	if err != nil || !ok {
		return
	}
	client, ok, err := s.client(ctx)
	if err != nil || !ok {
		return
	}
	found, err := client.Photo(ctx, id)
	if err != nil {
		return
	}
	_ = s.cfg.Store.SetServerPhoto(ctx, contact, SafePhoto(found))
}

func (s *GraphSyncer) done(ctx context.Context, change store.PendingContactChange, folder string, c graph.Contact) error {
	return storeErr(s.cfg.Store.ContactChangeDone(ctx, change.Contact, store.ContactDone{Href: graphHref(folder, c.ID),
		ETag: c.ETag, VCard: c.JSON, Revision: change.Revision}))
}

func (s *GraphSyncer) finished(ctx context.Context, change store.PendingContactChange) error {
	return storeErr(s.cfg.Store.ContactChangeDone(ctx, change.Contact, store.ContactDone{VCard: []byte{}, Revision: change.Revision}))
}

func (s *GraphSyncer) failed(ctx context.Context, change store.PendingContactChange) error {
	return storeErr(s.cfg.Store.ContactChangeFailed(ctx, change.Contact, change.Revision))
}

// graphID is the Graph id in a contact's href ("<folder path>/contacts/<id>").
func graphID(href string) (string, bool) {
	at := strings.LastIndex(href, "/contacts/")
	if at < 0 || at+len("/contacts/") == len(href) {
		return "", false
	}
	return href[at+len("/contacts/"):], true
}

// graphFolder is the folder path in a contact's href; "me" when it has none.
func graphFolder(href string) string {
	at := strings.LastIndex(href, "/contacts/")
	if at < 0 {
		return "me"
	}
	return href[:at]
}

// newCreateID is a random UUID (RFC 9562 version 4), lower-case.
func newCreateID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
