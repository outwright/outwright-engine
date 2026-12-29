// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// resync is what a folder's SELECT said, beside what was remembered of it (RFC 7162).
type resync struct {
	// remembered is the HIGHESTMODSEQ saved by the last reconcile written; 0 when there is none to
	// trust.
	remembered uint64
	// asked: the SELECT carried a QRESYNC point.
	asked   bool
	status  imap.FolderStatus
	changes imap.ResyncChanges
	// unchanged: nothing was added to or removed from the folder since a sync held all of it
	// (Syncer.unchangedSince), so no held message need be asked after.
	unchanged bool
}

// resyncPoint is the point to ask a QRESYNC SELECT from: the folder's UIDVALIDITY and remembered
// modseq, and the span of uids held. Nil for a folder never selected, with no modseq remembered,
// or with nothing held (without a span the server would answer for the whole folder, for nothing).
func resyncPoint(f model.Folder, remembered uint64, known *[2]uint32) *imap.QResyncPoint {
	if f.UIDValidity == 0 || remembered == 0 || known == nil {
		return nil
	}
	return &imap.QResyncPoint{UIDValidity: f.UIDValidity, ModSeq: remembered, Known: known}
}

// defaultIndexPage is how many held messages a reconcile reads and compares with the server at a
// time: a page is one command of the IMAP adapter's.
const defaultIndexPage = imap.UIDPage

// heldSpan is the lowest to the highest uid the folder holds; nil when it holds none.
func heldSpan(ctx context.Context, st *store.Store, folder model.FolderID) (*[2]uint32, error) {
	lo, hi, err := st.FolderSpan(ctx, folder)
	if err != nil {
		return nil, storeErr(err)
	}
	if lo == 0 || hi < lo {
		return nil, nil
	}
	return &[2]uint32{lo, hi}, nil
}

// eachHeldPage hands each, a page at a time lowest first, the folder's held messages with uids lo
// to hi. Each page starts past the last one's highest uid, so what each removes does not move the
// next.
func eachHeldPage(ctx context.Context, st *store.Store, folder model.FolderID, lo, hi uint32, size int, each func(map[uint32]model.MessageID) error) error {
	for lo > 0 && lo <= hi {
		page, err := st.FolderIndexRange(ctx, folder, lo, hi, size)
		if err != nil {
			return storeErr(err)
		}
		if len(page) == 0 {
			return nil
		}
		if err := each(page); err != nil {
			return err
		}
		last := slices.Max(slices.Collect(maps.Keys(page)))
		if len(page) < size || last >= hi {
			return nil
		}
		lo = last + 1
	}
	return nil
}

// indexPageRows is how many held messages a reconcile of this syncer's compares at a time.
func (s *Syncer) indexPageRows() int {
	if s.indexPageSize > 0 {
		return s.indexPageSize
	}
	return defaultIndexPage
}

// heldPages is eachHeldPage, each page's size told to the test's indexRead.
func (s *Syncer) heldPages(ctx context.Context, folder model.FolderID, lo, hi uint32, each func(map[uint32]model.MessageID) error) error {
	return eachHeldPage(ctx, s.store, folder, lo, hi, s.indexPageRows(), func(page map[uint32]model.MessageID) error {
		if s.indexRead != nil {
			s.indexRead(len(page))
		}
		return each(page)
	})
}

// heldIDs is the ids of every message the folder holds numbered, in uid order, read a page at a
// time.
func heldIDs(ctx context.Context, st *store.Store, folder model.FolderID, size int) ([]model.MessageID, error) {
	var out []model.MessageID
	err := eachHeldPage(ctx, st, folder, 1, math.MaxUint32, size, func(page map[uint32]model.MessageID) error {
		out = append(out, idsOf(page)...)
		return nil
	})
	return out, err
}

// reconcileRun is one reconcile's: whether the owner's queued changes are kept, and the uids it
// removed for the server's \Deleted mark, which the server still lists and which are not new mail.
type reconcileRun struct {
	keepQueued bool
	deleted    map[uint32]bool
}

// reconcile brings the held messages in step and then remembers the SELECT's HIGHESTMODSEQ. Any
// failure forgets the remembered one, so the next sync reconciles in full rather than asking again
// from a point whose answer failed. known is the span of uids held (nil: none). It answers the uids
// it removed for the server's \Deleted mark.
func (s *Syncer) reconcile(ctx context.Context, folder model.FolderID, known *[2]uint32, c *imap.Client, since resync, keepQueued bool) (map[uint32]bool, error) {
	run := &reconcileRun{keepQueued: keepQueued, deleted: map[uint32]bool{}}
	if err := s.reconcileChanges(ctx, folder, known, c, since, run); err != nil {
		_ = s.store.SetFolderState(context.WithoutCancel(ctx), folder, since.status.UIDValidity, 0)
		return nil, err
	}
	return run.deleted, storeErr(s.store.SetFolderState(ctx, folder, since.status.UIDValidity, since.status.HighestModSeq))
}

func (s *Syncer) reconcileChanges(ctx context.Context, folder model.FolderID, known *[2]uint32, c *imap.Client, since resync, run *reconcileRun) error {
	if known == nil {
		return nil
	}
	current := since.status.HighestModSeq
	// A modseq that went back (a server restored from a backup) says nothing about what changed
	// since ours: only the full reconcile can be trusted then.
	if since.remembered == 0 || current == 0 || current < since.remembered {
		return s.fullReconcile(ctx, folder, known, c, run)
	}
	switch mode := c.ResyncMode(); {
	case mode == imap.ResyncQResync && since.asked:
		if current == since.remembered {
			return nil
		}
		if err := s.removeVanished(ctx, since.changes.Vanished, known, folder); err != nil {
			return err
		}
		return s.applyHeldFlags(ctx, since.changes.Flags, folder, run)
	case mode == imap.ResyncCondStore:
		if current != since.remembered {
			changed, err := c.ChangedFlags(ctx, since.remembered, known)
			if err != nil {
				return imapErr(err)
			}
			if err := s.applyHeldFlags(ctx, changed, folder, run); err != nil {
				return err
			}
		}
		if since.unchanged {
			return nil
		}
		// Under CONDSTORE alone an expunge need not raise HIGHESTMODSEQ: ask which are left, a page
		// of the held at a time.
		return s.heldPages(ctx, folder, known[0], known[1], func(page map[uint32]model.MessageID) error {
			present, err := c.PresentUIDs(ctx, uidsOf(page))
			if err != nil {
				return imapErr(err)
			}
			var gone []uint32
			for uid := range page {
				if !present[uid] {
					gone = append(gone, uid)
				}
			}
			return s.remove(ctx, folder, gone, page)
		})
	}
	return s.fullReconcile(ctx, folder, known, c, run)
}

// queuedTargets is the messages with a change of the owner's still queued, which the server has
// not heard of yet; none unless keepQueued.
func (s *Syncer) queuedTargets(ctx context.Context, keepQueued bool) (map[model.MessageID]bool, error) {
	queued := map[model.MessageID]bool{}
	if !keepQueued {
		return queued, nil
	}
	pending, err := s.store.Pending(ctx, s.Account().ID, maxPending)
	if err != nil {
		return nil, storeErr(err)
	}
	for _, p := range pending {
		queued[p.Action.Target()] = true
	}
	return queued, nil
}

// fullReconcile asks for the held messages' flags, a page of them at a time: the held messages take
// them, and those the server no longer has (or has marked \Deleted) go.
func (s *Syncer) fullReconcile(ctx context.Context, folder model.FolderID, known *[2]uint32, c *imap.Client, run *reconcileRun) error {
	queued, err := s.queuedTargets(ctx, run.keepQueued)
	if err != nil {
		return err
	}
	return s.heldPages(ctx, folder, known[0], known[1], func(page map[uint32]model.MessageID) error {
		present, err := c.Flags(ctx, uidsOf(page))
		if err != nil {
			return imapErr(err)
		}
		var gone []uint32
		for uid := range page {
			if _, ok := present[uid]; !ok {
				gone = append(gone, uid)
			}
		}
		if err := s.remove(ctx, folder, gone, page); err != nil {
			return err
		}
		return s.applyFlags(ctx, present, page, folder, queued, run.deleted)
	})
}

// removeVanished removes the held messages among ranges, looked up range by range within the span
// held, a page at a time.
func (s *Syncer) removeVanished(ctx context.Context, ranges [][2]uint32, known *[2]uint32, folder model.FolderID) error {
	for _, r := range ranges {
		lo, hi := max(r[0], known[0]), min(r[1], known[1])
		err := s.heldPages(ctx, folder, lo, hi, func(page map[uint32]model.MessageID) error {
			return s.remove(ctx, folder, uidsOf(page), page)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Syncer) remove(ctx context.Context, folder model.FolderID, uids []uint32, held map[uint32]model.MessageID) error {
	if len(uids) == 0 {
		return nil
	}
	slices.Sort(uids)
	removed := make([]model.MessageID, 0, len(uids))
	for _, uid := range uids {
		if id, ok := held[uid]; ok {
			removed = append(removed, id)
		}
	}
	threads, err := s.store.ThreadsLeaving(ctx, removed)
	if err != nil {
		return storeErr(err)
	}
	if err := s.store.RemoveMessages(ctx, folder, uids); err != nil {
		return storeErr(err)
	}
	s.tell(Change{Folder: folder, Removed: removed, Threads: threads})
	return nil
}

// applyHeldFlags is applyFlags for the server's answer of what changed: the held messages it names
// are looked up by their uids.
func (s *Syncer) applyHeldFlags(ctx context.Context, flags map[uint32][]string, folder model.FolderID, run *reconcileRun) error {
	if len(flags) == 0 {
		return nil
	}
	queued, err := s.queuedTargets(ctx, run.keepQueued)
	if err != nil {
		return err
	}
	held, err := s.store.HeldUIDs(ctx, folder, slices.Collect(maps.Keys(flags)))
	if err != nil {
		return storeErr(err)
	}
	return s.applyFlags(ctx, flags, held, folder, queued, run.deleted)
}

// applyFlags takes the server's flags for held messages: \Deleted ones go, the others take read
// and flagged and the phishing mark from it; not those queued, with a change of the owner's the
// server has not heard of yet. Uids not held are ignored; those removed for \Deleted are added to
// deleted.
func (s *Syncer) applyFlags(ctx context.Context, flags map[uint32][]string, held map[uint32]model.MessageID, folder model.FolderID, queued map[model.MessageID]bool, deleted map[uint32]bool) (err error) {
	var marked []uint32
	for uid, set := range flags {
		if _, ok := held[uid]; ok && slices.Contains(set, `\Deleted`) {
			marked = append(marked, uid)
		}
	}
	if err := s.remove(ctx, folder, marked, held); err != nil {
		return err
	}
	for _, uid := range marked {
		deleted[uid] = true
	}
	var changed []model.MessageID
	defer func() { s.tell(Change{Folder: folder, Changed: changed}) }()
	// Every keyword a message carries is kept (L134), changed ones in one write.
	keywords := map[uint32][]string{}
	defer func() {
		if len(keywords) > 0 {
			if kerr := s.store.SetKeywords(ctx, folder, keywords); err == nil && kerr != nil {
				err = storeErr(kerr)
			}
		}
	}()
	uids := slices.Sorted(maps.Keys(flags))
	asked := make([]model.MessageID, 0, len(uids))
	for _, uid := range uids {
		if id, ok := held[uid]; ok && !queued[id] && !slices.Contains(flags[uid], `\Deleted`) {
			asked = append(asked, id)
		}
	}
	// What each holds now, in one read.
	states, err := s.store.FlagsOf(ctx, asked)
	if err != nil {
		return storeErr(err)
	}
	writes := map[model.MessageID]store.FlagWrite{}
	for _, uid := range uids {
		set := flags[uid]
		id, ok := held[uid]
		if !ok || queued[id] || slices.Contains(set, `\Deleted`) {
			continue
		}
		row, ok := states[id]
		if !ok {
			continue // gone meanwhile
		}
		if words := keywordsIn(set); !slices.Equal(words, sortedKeywords(row.Keywords)) {
			keywords[uid] = words
		}
		read, flagged := slices.Contains(set, `\Seen`), slices.Contains(set, `\Flagged`)
		phishing := hasKeyword(set, phishingKeyword)
		if row.Read != read || row.Flagged != flagged || row.Phishing != phishing {
			writes[id] = store.FlagWrite{Was: row, To: store.HeldFlags{Read: read, Flagged: flagged, Phishing: phishing}}
		}
	}
	// The page's changed marks in one write.
	if err := s.store.SetHeldFlags(ctx, writes); err != nil {
		return storeErr(err)
	}
	for _, uid := range uids {
		if id, ok := held[uid]; ok {
			if _, wrote := writes[id]; wrote {
				changed = append(changed, id)
			}
		}
	}
	return nil
}

// keywordsIn is the keywords among flags (the system flags left out), sorted.
func keywordsIn(flags []string) []string {
	var out []string
	for _, f := range flags {
		if f != "" && !strings.HasPrefix(f, `\`) {
			out = append(out, f)
		}
	}
	return sortedKeywords(out)
}

func sortedKeywords(list []string) []string {
	out := slices.Clone(list)
	slices.Sort(out)
	return slices.Compact(out)
}

func uidsOf(m map[uint32]model.MessageID) []uint32 {
	out := make([]uint32, 0, len(m))
	for uid := range m {
		out = append(out, uid)
	}
	slices.Sort(out)
	return out
}
