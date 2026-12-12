// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package contacts

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// GraphConfig is what a GraphSyncer works with.
type GraphConfig struct {
	Account  model.Account
	Store    *store.Store
	Accounts *accounts.Service
	// Base is where the account's provider has its Graph ("https://…/v1.0/"); "" syncs nothing.
	Base string
	// Lock is the account's turn, shared with its mail; nil gives the syncer one of its own.
	Lock *accounts.Lock
	// HTTP is the client Graph goes over; nil is graph's own.
	HTTP *http.Client
	// Now is the clock a change's tries are counted by; nil is time.Now.
	Now func() time.Time
}

// GraphSyncer keeps a Graph account's contact folders in step with Graph, as Syncer does for
// CardDAV (GraphContactSyncer.swift): the owner's queued changes first, then every folder. A
// folder is listed whole and compared by ETag. A contact's href is "<folder path>/contacts/<id>";
// its held server copy is the contact's JSON as Graph sent it. Each step runs under the account's
// lock.
type GraphSyncer struct {
	cfg  GraphConfig
	lock *accounts.Lock

	mu        sync.Mutex
	retired   bool
	sortedFor map[string]bool
}

// NewGraphSyncer is a syncer for c.Account.
func NewGraphSyncer(c GraphConfig) *GraphSyncer {
	if c.Now == nil {
		c.Now = time.Now
	}
	s := &GraphSyncer{cfg: c, lock: c.Lock}
	if s.lock == nil {
		s.lock = &accounts.Lock{}
	}
	return s
}

// Account is the account the syncer was made for.
func (s *GraphSyncer) Account() model.Account { return s.cfg.Account }

// Retire stops the syncer: replaced by another for the account, it does nothing more.
func (s *GraphSyncer) Retire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retired = true
}

// Sync sends the queued changes, then brings every folder in step (also when Graph failed a
// change). A folder that fails is skipped and its error returned once the others are done;
// anything but Graph's own trouble stops at once. Stored mail is sorted again whatever failed.
func (s *GraphSyncer) Sync(ctx context.Context) error {
	client, ok, err := s.client(ctx)
	if err != nil || !ok {
		return err
	}
	var first error
	var books []graphBook
	err = s.exclusive(ctx, func(ctx context.Context) error {
		if err := s.runQueue(ctx, client); err != nil {
			if !isGraphTrouble(err) {
				return err
			}
			first = err
		}
		var err error
		books, err = s.listBooks(ctx, client)
		return err
	})
	if err != nil {
		first = err
	}
	for _, b := range books {
		err := s.exclusive(ctx, func(ctx context.Context) error { return s.syncBook(ctx, b.folder, b.local, client) })
		if err == nil {
			continue
		}
		if first == nil {
			first = err
		}
		if !isGraphTrouble(err) {
			break
		}
	}
	return s.finish(ctx, first)
}

// RunChanges sends the queued changes only, then sorts stored mail again.
func (s *GraphSyncer) RunChanges(ctx context.Context) error {
	client, ok, err := s.client(ctx)
	if err != nil || !ok {
		return err
	}
	return s.finish(ctx, s.exclusive(ctx, func(ctx context.Context) error { return s.runQueue(ctx, client) }))
}

// finish sorts stored mail again whatever step failed, then is the first failure.
func (s *GraphSyncer) finish(ctx context.Context, failure error) error {
	emails, err := s.cfg.Store.ContactEmails(ctx, s.cfg.Account.ID)
	if err != nil {
		if failure == nil {
			return storeErr(err)
		}
		return failure
	}
	s.mu.Lock()
	same := maps.Equal(emails, s.sortedFor)
	s.mu.Unlock()
	if !same {
		if _, err := s.cfg.Store.FocusContactsMail(ctx, s.cfg.Account.ID); err != nil {
			if failure == nil {
				return storeErr(err)
			}
			return failure
		}
		s.mu.Lock()
		s.sortedFor = emails
		s.mu.Unlock()
	}
	return failure
}

// client is a Graph client on the account's token; false for an account whose contacts are not
// over Graph. The token is asked for first, so a refused sign-in is said as such.
func (s *GraphSyncer) client(ctx context.Context) (*graph.Client, bool, error) {
	a := s.cfg.Account
	if a.ContactsVia != model.ContactsViaGraph || s.cfg.Base == "" {
		return nil, false, nil
	}
	c, err := accounts.GraphClient(ctx, s.cfg.Accounts, a, s.cfg.Base, s.cfg.HTTP)
	if err != nil {
		return nil, false, graphErr(err)
	}
	return c, true, nil
}

// exclusive runs body with no other operation of this account in between.
func (s *GraphSyncer) exclusive(ctx context.Context, body func(context.Context) error) error {
	ctx = model.TurnOf(ctx)
	if err := s.lock.Acquire(ctx); err != nil {
		return &SyncError{Kind: KindCancelled, Err: err}
	}
	defer s.lock.Release()
	s.mu.Lock()
	retired := s.retired
	s.mu.Unlock()
	if retired {
		return &SyncError{Kind: KindCancelled}
	}
	return body(ctx)
}

type graphBook struct {
	folder graph.Folder
	local  model.AddressBookID
}

// listBooks stores the account's folders as address books, paired with their ids here.
func (s *GraphSyncer) listBooks(ctx context.Context, client *graph.Client) ([]graphBook, error) {
	folders, err := client.Folders(ctx)
	if err != nil {
		return nil, graphErr(err)
	}
	listed := make([]store.BookListing, 0, len(folders))
	for _, f := range folders {
		listed = append(listed, store.BookListing{Href: f.Path, Name: f.Name})
	}
	if err := s.cfg.Store.ReplaceAddressBooks(ctx, s.cfg.Account.ID, listed); err != nil {
		return nil, storeErr(err)
	}
	local, err := s.cfg.Store.AddressBooks(ctx, s.cfg.Account.ID)
	if err != nil {
		return nil, storeErr(err)
	}
	ids := map[string]model.AddressBookID{}
	for _, b := range local {
		if _, ok := ids[b.Href]; !ok {
			ids[b.Href] = b.ID
		}
	}
	var out []graphBook
	for _, f := range folders {
		if id, ok := ids[f.Path]; ok {
			out = append(out, graphBook{folder: f, local: id})
		}
	}
	return out, nil
}

// syncBook stores the folder's new and changed contacts and drops the ones Graph no longer lists.
func (s *GraphSyncer) syncBook(ctx context.Context, folder graph.Folder, local model.AddressBookID, client *graph.Client) error {
	listed, err := client.Contacts(ctx, folder)
	if err != nil {
		return graphErr(err)
	}
	known, err := s.cfg.Store.RemoteContactETags(ctx, local)
	if err != nil {
		return storeErr(err)
	}
	seen := map[string]bool{}
	for _, c := range listed {
		href := graphHref(folder.Path, c.ID)
		seen[href] = true
		if tag, ok := known[href]; ok && tag == c.ETag {
			continue
		}
		if _, err := s.cfg.Store.UpsertRemoteContact(ctx, store.RemoteContact{Book: local, Href: href, ETag: c.ETag,
			VCard: c.JSON, Details: GraphDetails(c.Fields), KeepsPhoto: true}); err != nil {
			return storeErr(err)
		}
	}
	var removed []string
	for href := range known {
		if !seen[href] {
			removed = append(removed, href)
		}
	}
	if len(removed) > 0 {
		return storeErr(s.cfg.Store.RemoveRemoteContacts(ctx, local, removed))
	}
	return nil
}

func graphHref(folder, id string) string { return folder + "/contacts/" + id }

// refusedForGood is a refusal no retry changes: 404, 403, 409, or a 4xx other than 408, 423 and 429.
func refusedForGood(err error) bool {
	var ge *graph.Error
	if !errors.As(err, &ge) {
		return false
	}
	switch ge.Kind {
	case graph.KindNotFound, graph.KindForbidden, graph.KindConflict:
		return true
	case graph.KindStatus:
		return ge.Status >= 400 && ge.Status < 500 && ge.Status != 408 && ge.Status != 423 && ge.Status != 429
	}
	return false
}
