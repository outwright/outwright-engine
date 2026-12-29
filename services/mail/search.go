// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// Direction is whose mail a query about people asks for.
type Direction int

// The directions.
const (
	// DirectionAny is mail from them, or to or copied to them.
	DirectionAny Direction = iota
	DirectionFrom
	DirectionTo
)

// maxPeople is the most addresses one query asks about.
const maxPeople = 5

// ServerQuery is what the server is asked for mail the store does not hold: every condition
// given must hold (a Query as IMAP can ask it).
type ServerQuery struct {
	// Words are each a string the message contains; Subject each one its subject contains.
	Words, Subject []string
	// People and Direction: mail from (or to or copied to) any of People.
	People    []string
	Direction Direction
	// After and Before, when not zero, keep only mail from on or after After's day and from
	// before Before's.
	After, Before time.Time
	// Unread and Flagged, when set, keep only mail that is or is not so.
	Unread, Flagged *bool
	// Folders, when any, are the only folders looked in (of those a server search looks in).
	Folders []model.FolderID
}

// asks is whether the query asks anything of a message; one that asks nothing searches nothing.
func (q ServerQuery) asks() bool {
	return slices.ContainsFunc(slices.Concat(q.Words, q.Subject, q.People), func(v string) bool { return strings.TrimSpace(v) != "" }) ||
		!q.After.IsZero() || !q.Before.IsZero() || q.Unread != nil || q.Flagged != nil
}

// searches are the SEARCHes a folder is asked: one per address and header, or one without people.
func (q ServerQuery) searches() []imap.Search {
	if !q.asks() {
		return nil
	}
	base := imap.Search{Text: nonEmpty(q.Words), Subject: words(q.Subject), Flagged: q.Flagged}
	// The days are the owner's, the servers' dates are in their senders' zones: they are asked
	// two days wider, and the store keeps to the days.
	if !q.After.IsZero() {
		a := q.After.AddDate(0, 0, -2)
		base.Since = &a
	}
	if !q.Before.IsZero() {
		b := q.Before.AddDate(0, 0, 2)
		base.Before = &b
	}
	if q.Unread != nil {
		seen := !*q.Unread
		base.Seen = &seen
	}
	addresses := q.addresses()
	if len(addresses) == 0 {
		return []imap.Search{base}
	}
	var out []imap.Search
	for _, a := range addresses {
		from, to, cc := base, base, base
		from.From, to.To, cc.Cc = senderWords(a), a, a
		switch q.Direction {
		case DirectionFrom:
			out = append(out, from)
		case DirectionTo:
			out = append(out, to, cc)
		default:
			out = append(out, from, to, cc)
		}
	}
	return out
}

// addresses are the query's people, each once, lowercased and sorted, at most maxPeople.
func (q ServerQuery) addresses() []string {
	var addresses []string
	for _, p := range q.People {
		if a := strings.ToLower(strings.TrimSpace(p)); a != "" && !slices.Contains(addresses, a) {
			addresses = append(addresses, a)
		}
	}
	slices.Sort(addresses)
	return addresses[:min(len(addresses), maxPeople)]
}

// words are the words of values, as the store matches a subject: each one separately.
func words(values []string) []string {
	var out []string
	for _, v := range values {
		out = append(out, strings.Fields(v)...)
	}
	return out
}

// senderWords is what a From header is asked to contain for a person: a whole address as it is,
// a name word by word, as the store matches a sender.
func senderWords(person string) []string {
	if strings.Contains(person, "@") {
		return []string{person}
	}
	return strings.Fields(person)
}

// nonEmpty is the values that are not blank, trimmed.
func nonEmpty(values []string) []string {
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// searchedKinds are the folders a server search looks in.
var searchedKinds = []model.FolderKind{model.FolderInbox, model.FolderSent, model.FolderArchive, model.FolderOther}

// SearchServer searches the account's mail folders on the server for q and brings in the headers
// of up to limit matches it did not hold, newest first. It returns their ids. A search only finds:
// it runs outside the account's turn, so it neither waits for background work's turn (fetching
// ahead's set) nor holds up the owner's queued changes, and it takes its connections as a search
// (RoleSearch), fetching ahead's first.
func (s *Syncer) SearchServer(ctx context.Context, q ServerQuery, limit int) ([]model.MessageID, error) {
	searches := q.searches()
	if len(searches) == 0 || limit <= 0 {
		return nil, nil
	}
	if s.isRetired() {
		return nil, closedErr()
	}
	var found []model.MessageID
	err := func() error {
		all, err := s.store.Folders(ctx, s.Account().ID)
		if err != nil {
			return storeErr(err)
		}
		// Folders still numbered by JMAP are left out (searchFolder).
		jmapNumbered, err := s.store.JMAPFolders(ctx, s.Account().ID)
		if err != nil {
			return storeErr(err)
		}
		var folders []model.Folder
		for _, f := range all {
			if slices.Contains(searchedKinds, f.Kind) && (len(q.Folders) == 0 || slices.Contains(q.Folders, f.ID)) &&
				!slices.Contains(jmapNumbered, f.ID) {
				folders = append(folders, f)
			}
		}
		folders = folders[:min(len(folders), maxFolders)]
		if len(folders) == 0 {
			return nil
		}
		gmail, err := s.isGmail(ctx)
		if err != nil {
			return err
		}
		asked := folders
		if len(q.Folders) == 0 && gmail {
			asked = gmailSearched(folders)
		}
		// The folders are asked side by side, each on a connection of its own within the account's
		// budget (the broker's), and answered in their order.
		answers := make([][]model.MessageID, len(asked))
		errs := make([]error, len(asked))
		var wg sync.WaitGroup
		for i, f := range asked {
			wg.Go(func() {
				errs[i] = s.withLeaseIn(ctx, RoleSearch, f.Path, true, func(ctx context.Context, l *Lease) error {
					ids, err := s.searchFolder(ctx, f, searches, limit, l)
					answers[i] = ids
					return err
				})
			})
		}
		wg.Wait()
		var cut error
		for i := range asked {
			if len(found) >= limit {
				break
			}
			if err := errs[i]; err != nil {
				if ctx.Err() != nil {
					// Cut short (a search's time limit): what the folders before gave is answered.
					cut = err
					break
				}
				return err
			}
			found = append(found, answers[i]...)
		}
		// What came past the limit from the folders after goes again: it is not answered.
		var past []model.MessageID
		for i := range asked {
			for _, id := range answers[i] {
				if !slices.Contains(found, id) {
					past = append(past, id)
				}
			}
		}
		if len(found) > limit {
			past = append(past, found[limit:]...)
			found = found[:limit]
		}
		local := context.WithoutCancel(ctx)
		if len(past) > 0 {
			if _, err := forgetFound(local, s.store, s.Account().ID, s.now(), s.tell, past); err != nil {
				return err
			}
		}
		// A mail the server keeps in two folders (Gmail's Inbox and All Mail) is answered once,
		// unless the search is in folders of the owner's choice, where the copy there is the
		// one. A copy left out that the search brought in goes again. Cut short, the store is
		// still asked: it is here, and what was brought in is kept to the same rule.
		if len(q.Folders) > 0 || len(found) == 0 {
			return cut
		}
		// A copy held without its id across folders (a mail sent or saved here, until its
		// folder's sync reads the id) gets it first, so the copy found pairs with it (#187).
		// Cut short, nothing more is asked of the server.
		if cut == nil {
			s.pairFound(ctx, found, jmapNumbered)
		}
		once, err := s.store.OneCopyEach(local, found)
		if err != nil {
			return storeErr(err)
		}
		var dropped []model.MessageID
		for _, id := range found {
			if !slices.Contains(once, id) {
				dropped = append(dropped, id)
			}
		}
		found = once
		if len(dropped) > 0 {
			if _, err := forgetFound(local, s.store, s.Account().ID, s.now(), s.tell, dropped); err != nil {
				return err
			}
		}
		return cut
	}()
	return found, err
}

// pairFound reads the ids across folders of the held copies the mail found could pair with
// (store.UnpairedCopies), their folders side by side. Only a mail found with an id has such
// copies, so a server that gives no ids is asked nothing. It only improves the pairing: a folder
// it cannot read (gone, refused, renumbered, the search's time up) keeps its copies unpaired, and
// their folder's sync reads the ids; the search's answer stands either way.
func (s *Syncer) pairFound(ctx context.Context, found []model.MessageID, skipped []model.FolderID) {
	unpaired, err := s.store.UnpairedCopies(ctx, found)
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	for _, u := range unpaired {
		if slices.Contains(skipped, u.Folder) {
			continue
		}
		wg.Go(func() { _ = s.readEmailIDs(ctx, u.Folder, u.UIDs) })
	}
	wg.Wait()
}

// readEmailIDs keeps the ids across folders of the folder's messages uids, as the server gives
// them now; a folder whose change waits for the server, still numbered by JMAP or renumbered on
// the server is left to its sync.
func (s *Syncer) readEmailIDs(ctx context.Context, folder model.FolderID, uids []uint32) error {
	f, err := s.store.Folder(ctx, folder)
	if err != nil {
		return storeErr(err)
	}
	if waiting, err := s.waitsForFolderChange(ctx, f); err != nil || waiting {
		return err
	}
	return s.withLeaseIn(ctx, RoleSearch, f.Path, true, func(ctx context.Context, l *Lease) error {
		c := l.Client()
		status, err := c.Select(ctx, f.Path)
		l.Selected("")
		if err != nil {
			return imapErr(err)
		}
		l.Selected(f.Path)
		// As held now, past the wait for a connection and the SELECT.
		if f, err = s.store.Folder(ctx, folder); err != nil {
			return storeErr(err)
		}
		if _, _, numbered, err := s.store.JMAPFolder(ctx, folder); err != nil || numbered {
			return storeErr(err)
		}
		switch {
		case f.UIDValidity == 0:
			// Not opened here yet, what it holds numbered by this server (a mail sent or moved
			// here): it takes the server's numbering, as in its first sync, unless a sync did.
			if _, err := s.store.AdoptUIDValidity(ctx, folder, status.UIDValidity); err != nil {
				return storeErr(err)
			}
		case f.UIDValidity != status.UIDValidity:
			return nil
		}
		// A sync that numbers it otherwise meanwhile: SetEmailIDs keeps nothing.
		ids, err := c.EmailIDs(ctx, uids)
		if err != nil {
			return imapErr(err)
		}
		return storeErr(s.store.SetEmailIDs(ctx, folder, status.UIDValidity, ids))
	})
}

// isGmail is whether the account's server is Gmail: as its folders were last read, else as a
// connection says.
func (s *Syncer) isGmail(ctx context.Context) (bool, error) {
	s.mu.Lock()
	known, gmail := s.foldersRead, s.gmail
	s.mu.Unlock()
	if known {
		return gmail, nil
	}
	err := s.withLease(ctx, RoleSearch, func(ctx context.Context, c *imap.Client) error {
		gmail = c.IsGmail()
		return nil
	})
	return gmail, err
}

// gmailSearched are the folders a server search asks on Gmail, of those it would ask elsewhere:
// the Inbox and All Mail (the Archive kind there) alone. Every mail in Sent Mail and the labels is
// in All Mail too, and Gmail takes a second or more for each folder asked (#170). The Inbox is
// still asked, first, so a mail in it is answered as the Inbox's copy.
func gmailSearched(folders []model.Folder) []model.Folder {
	return slices.DeleteFunc(slices.Clone(folders), func(f model.Folder) bool {
		return f.Kind != model.FolderInbox && f.Kind != model.FolderArchive
	})
}

// ForgetFound lets go of messages a server search brought in, once the search is done with: a
// message of the account in a folder a search looks in, dated before what the folder's sync
// holds and with no change of the owner's waiting for the server, goes, and its folder is told.
// Anything else named is left as it is. It answers the messages that went.
func (s *Syncer) ForgetFound(ctx context.Context, ids []model.MessageID) ([]model.MessageID, error) {
	var gone []model.MessageID
	err := s.exclusive(ctx, func(ctx context.Context) error {
		var err error
		gone, err = forgetFound(ctx, s.store, s.Account().ID, s.now(), s.tell, ids)
		return err
	})
	return gone, err
}

// forgetFound is ForgetFound's work: what it lets go of is told to tell.
func forgetFound(ctx context.Context, st *store.Store, account model.AccountID, now time.Time, tell func(Change),
	ids []model.MessageID) ([]model.MessageID, error) {
	var gone []model.MessageID
	edges := map[model.FolderID]time.Time{}
	byFolder := map[model.FolderID][]model.MessageID{}
	var order []model.FolderID
	for _, id := range ids {
		row, err := st.Message(ctx, id)
		if errors.Is(err, store.ErrNoSuchMessage) {
			continue
		}
		if err != nil {
			return nil, storeErr(err)
		}
		if row.Account != account || row.UID == 0 {
			continue
		}
		edge, ok := edges[row.Folder]
		if !ok {
			f, err := st.Folder(ctx, row.Folder)
			if err != nil {
				return nil, storeErr(err)
			}
			if f.Account != account {
				return nil, ErrNoSuchFolder
			}
			if !slices.Contains(searchedKinds, f.Kind) {
				edges[row.Folder] = time.Time{}
				continue
			}
			edge = now.Add(-syncWindow(ctx, st, f.Account))
			since, err := st.HeldSince(ctx, row.Folder)
			if err != nil {
				return nil, storeErr(err)
			}
			if !since.IsZero() && since.Before(edge) {
				edge = since
			}
			edges[row.Folder] = edge
		}
		if !row.Date.Before(edge) {
			continue
		}
		waits, err := st.WaitsForServer(ctx, id)
		if err != nil {
			return nil, storeErr(err)
		}
		if waits {
			continue
		}
		if _, seen := byFolder[row.Folder]; !seen {
			order = append(order, row.Folder)
		}
		byFolder[row.Folder] = append(byFolder[row.Folder], id)
	}
	groups := make([][]model.MessageID, 0, len(order))
	for _, folder := range order {
		groups = append(groups, byFolder[folder])
	}
	// All or none: a failure half-way leaves every message held, and nothing told.
	threads, err := st.RemoveGroups(ctx, groups)
	if err != nil {
		return nil, storeErr(err)
	}
	for i, folder := range order {
		gone = append(gone, groups[i]...)
		tell(Change{Folder: folder, Removed: groups[i], Threads: threads[i]})
	}
	return gone, nil
}

func (s *Syncer) searchFolder(ctx context.Context, f model.Folder, searches []imap.Search, limit int, l *Lease) ([]model.MessageID, error) {
	c := l.Client()
	status, err := c.Select(ctx, f.Path)
	l.Selected("")
	if err == nil {
		l.Selected(f.Path)
	}
	if err != nil {
		// A folder made here and not on the server yet: nothing to search, as in a sync of it.
		if (errors.Is(err, imap.ErrFolderMissing) || errors.Is(err, imap.ErrNo)) && f.UIDValidity == 0 {
			return nil, nil
		}
		return nil, imapErr(err)
	}
	// The folder as held now: a sync may have renumbered it since the search began.
	if now, err := s.store.Folder(ctx, f.ID); err == nil {
		f = now
	}
	// A folder whose messages are still numbered as JMAP numbered them (a move back to IMAP not
	// done: leaveJMAP) is not searched: its numbers are not the server's, so what it holds cannot be
	// told from what it lacks. Its renumbering takes the Mailbox id away in the same write
	// (store.RenumberFolder), so a folder found without one stays IMAP's, and nothing stored here
	// falls between a renumbering's read of the folder and its write.
	if _, _, numbered, err := s.store.JMAPFolder(ctx, f.ID); err != nil {
		return nil, storeErr(err)
	} else if numbered {
		return nil, nil
	}
	switch {
	case f.UIDValidity == 0:
		// Not opened here yet (its first sync may still be to come): searched all the same. A
		// sync that numbered it meanwhile keeps its numbering: searched as it is held now, or
		// left to its sync.
		adopted, err := s.store.AdoptUIDValidity(ctx, f.ID, status.UIDValidity)
		if err != nil {
			return nil, storeErr(err)
		}
		if !adopted {
			if f, err = s.store.Folder(ctx, f.ID); err != nil {
				return nil, storeErr(err)
			}
			if f.UIDValidity != status.UIDValidity {
				return nil, nil
			}
		}
	case status.UIDValidity != f.UIDValidity:
		// Renumbered: the numbers held here mean nothing now, as in a sync of the folder. Dropped
		// only while still held as read (a sync may renumber it meanwhile and bring its mail in);
		// renumbered otherwise since, it is searched as it is held now, or left to its sync.
		dropped, err := s.dropFolderFrom(ctx, f.ID, f.UIDValidity, status.UIDValidity)
		if err != nil {
			return nil, err
		}
		if !dropped {
			if f, err = s.store.Folder(ctx, f.ID); err != nil {
				return nil, storeErr(err)
			}
			if f.UIDValidity != status.UIDValidity {
				return nil, nil
			}
		}
	}
	var hits []uint32
	for _, q := range searches {
		uids, err := c.Search(ctx, q)
		if err != nil {
			return nil, imapErr(err)
		}
		hits = append(hits, uids...)
	}
	skip, err := s.notNew(ctx, f.ID, hits)
	if err != nil {
		return nil, err
	}
	missing := freshUIDs(hits, skip)
	slices.Sort(missing)
	slices.Reverse(missing)
	missing = missing[:min(len(missing), limit)]
	if len(missing) == 0 {
		return nil, nil
	}
	b, err := s.newRowBuilder(ctx, f)
	if err != nil {
		return nil, err
	}
	return s.storeSummaries(ctx, f, b, missing, c, false)
}
