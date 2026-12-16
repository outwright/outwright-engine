// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/model"
)

// The watch set by NOTIFY (RFC 5465): where the server offers it, the connection that idles in the
// Inbox is also told of new mail in the watch set's other folders, which are then no longer
// polled. Each round of watching sets it anew with the STATUS indicator, so what came while no
// connection watched (between rounds, on another connection) is told by the status it answers.

// notifyState is a syncer's NOTIFY: what it watches and what it was told. Guarded by the
// syncer's mu.
type notifyState struct {
	// covered is the folders the current NOTIFY watches: they are not polled. Nil while none does
	// (no NOTIFY offered, refused, or the watching failed).
	covered map[model.FolderID]bool
	// refused: the server refused NOTIFY SET; the syncer polls for its life.
	refused bool
	// told is each folder's status as last handed on for a sync: told again only when it changes.
	told map[model.FolderID]imap.NotifiedStatus
}

// watched is what a round of watching found: the folder it idles in changed, and the watch set's
// other folders NOTIFY told of new mail in.
type watched struct {
	changed bool
	others  []model.FolderID
}

// setWatcher is a syncer that watches the watch set's other folders beside the Inbox where the
// server can (NOTIFY), in place of their polling.
type setWatcher interface {
	// IdleWith is Idle on folder, the others watched beside it where the server can.
	IdleWith(ctx context.Context, folder model.FolderID, others []model.FolderID) (watched, error)
	// Notifying is the folders watched beside the Inbox now: they need no polling.
	Notifying() map[model.FolderID]bool
	// Untold forgets what was told of a folder whose sync then failed: it is told again.
	Untold(folder model.FolderID)
}

var _ setWatcher = (*Syncer)(nil)

// Notifying is the folders the current NOTIFY watches.
func (s *Syncer) Notifying() map[model.FolderID]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.notify.covered)
}

// Untold forgets the status last handed on for folder.
func (s *Syncer) Untold(folder model.FolderID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.notify.told, folder)
}

// IdleWith waits on folder (IDLE, on a connection of its own, outside the account's turn) for up
// to the idle timeout, as Idle does; where the server offers NOTIFY, the others (the watch set's
// other folders) are watched on the same connection, and their new mail ends the wait too. A ctx
// that ends ends the wait, with nothing found.
func (s *Syncer) IdleWith(ctx context.Context, folder model.FolderID, others []model.FolderID) (watched, error) {
	f, err := s.store.Folder(ctx, folder)
	if err != nil {
		return watched{}, storeErr(err)
	}
	byPath := s.notifiable(ctx, others)
	return s.watchOnce(ctx, folder, f.Path, byPath)
}

// watchOnce is one round of IdleWith on a lent connection: what it found. A kept connection found dead fails the round, and
// every other kept beside it is let go (Lease.Return), so the next round opens anew.
func (s *Syncer) watchOnce(ctx context.Context, folder model.FolderID, path string, byPath map[string]model.FolderID) (watched, error) {
	b := s.brokerNow()
	if b == nil {
		return watched{}, closedErr()
	}
	l, err := b.Borrow(ctx, RoleWatch, path)
	if err != nil {
		// Nothing watches the others now: they are polled meanwhile.
		s.mu.Lock()
		s.notify.covered = nil
		s.mu.Unlock()
		return watched{}, err
	}
	client := l.Client()
	s.mu.Lock()
	if s.broker != b {
		// The account was disconnected meanwhile.
		s.mu.Unlock()
		l.Return(closedErr())
		return watched{}, closedErr()
	}
	// A disconnect ends the round: the IDLE with DONE, the connection kept in step for its LOGOUT;
	// a command before it (SELECT, NOTIFY) is cut, as the server may have stopped answering.
	idling, stopIdle := context.WithCancel(ctx)
	defer stopIdle()
	stop := &watchStop{stop: stopIdle}
	s.watching = stop
	s.mu.Unlock()
	notifying := false
	w, err := func() (watched, error) {
		status, err := client.Select(idling, path)
		if err != nil {
			return watched{}, err
		}
		l.Selected(path)
		if notifying, err = s.notifyOn(idling, client, byPath); err != nil {
			return watched{}, err
		}
		w := watched{changed: s.changedSinceSync(folder, status), others: s.toldChanges(client, byPath)}
		if w.changed || len(w.others) > 0 {
			return w, nil
		}
		w.changed, err = client.IdleWatch(idling, s.idleTimeout)
		w.others = s.toldChanges(client, byPath)
		return w, err
	}()
	s.mu.Lock()
	if s.watching == stop {
		s.watching = nil
	}
	s.mu.Unlock()
	if err == nil && idling.Err() != nil && ctx.Err() == nil {
		// Ended by a disconnect or a retirement: the connection goes back whole, to be logged out
		// by its closed broker, and the watch fails as a cut one did.
		s.mu.Lock()
		s.notify.covered = nil
		s.mu.Unlock()
		l.Return(nil)
		return watched{}, closedErr()
	}
	if err != nil {
		s.mu.Lock()
		s.notify.covered = nil
		s.mu.Unlock()
		se := imapErr(err)
		l.Return(se)
		return watched{}, se
	}
	if notifying {
		// The connection goes back to the pool for other work, which must not be told of the watch
		// set's folders: NOTIFY NONE first, or it is not kept.
		quiet, cancel := context.WithTimeout(context.WithoutCancel(ctx), logoutWait)
		err = client.Notify(quiet, nil)
		cancel()
		if err != nil {
			l.Return(closedErr())
			return w, nil
		}
	}
	l.Return(nil)
	return w, nil
}

// watchStop ends one watch's IDLE (Syncer.watching).
type watchStop struct{ stop context.CancelFunc }

// notifiable is the others by wire path, those a NOTIFY can name; none when the server refused
// NOTIFY before.
func (s *Syncer) notifiable(ctx context.Context, others []model.FolderID) map[string]model.FolderID {
	s.mu.Lock()
	refused := s.notify.refused
	s.mu.Unlock()
	if refused || len(others) == 0 {
		return nil
	}
	out := map[string]model.FolderID{}
	for _, id := range others {
		if f, err := s.store.Folder(ctx, id); err == nil && imap.Notifiable(f.Path) {
			out[f.Path] = id
		}
	}
	return out
}

// notifyOn sets NOTIFY on the watching connection for the folders byPath names, where the server
// offers it, and notes them covered; a server that refuses it is not asked again. Nothing for no
// folders or no NOTIFY: the IDLE is the plain one. True when a NOTIFY is set on the connection.
func (s *Syncer) notifyOn(ctx context.Context, client *imap.Client, byPath map[string]model.FolderID) (bool, error) {
	covered := map[model.FolderID]bool{}
	if len(byPath) > 0 && client.Capabilities()["NOTIFY"] {
		err := client.Notify(ctx, slices.Sorted(maps.Keys(byPath)))
		var e *imap.Error
		switch {
		case err == nil:
			for _, id := range byPath {
				covered[id] = true
			}
		case errors.As(err, &e) && (e.Kind == imap.KindNo || e.Kind == imap.KindBad):
			s.mu.Lock()
			s.notify.refused = true
			s.mu.Unlock()
		default:
			return false, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(covered) == 0 {
		covered = nil
	}
	s.notify.covered = covered
	return covered != nil, nil
}

// toldChanges is the folders whose status the server told (NOTIFY) and which have mail to bring
// in: not as their last sync found them (or never synced by this syncer), and not as already
// handed on.
func (s *Syncer) toldChanges(client *imap.Client, byPath map[string]model.FolderID) []model.FolderID {
	told := client.Notified()
	if len(told) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.notify.told == nil {
		s.notify.told = map[model.FolderID]imap.NotifiedStatus{}
	}
	var out []model.FolderID
	for path, st := range told {
		id, ok := byPath[path]
		if !ok {
			continue
		}
		if prev, ok := s.notify.told[id]; ok && prev == st {
			continue
		}
		if seen, ok := s.synced[id]; ok && sameStatus(seen, st) {
			continue
		}
		s.notify.told[id] = st
		out = append(out, id)
	}
	return out
}

// sameStatus is whether what NOTIFY told is the folder as its sync found it, by what it told.
func sameStatus(seen imap.FolderStatus, st imap.NotifiedStatus) bool {
	return (!st.HasMessages || int(st.Messages) == seen.Exists) &&
		(!st.HasUIDNext || st.UIDNext == seen.UIDNext) &&
		(!st.HasUIDValidity || st.UIDValidity == seen.UIDValidity)
}
