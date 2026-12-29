// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"bytes"
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/store"
)

// Fetching ahead by sets: a folder's bodies are fetched with one UID FETCH of many messages, the
// set cut by the sizes the header sync kept so that one command takes about aheadBatchTime at the
// throughput the account has shown. Between sets the work gives way: to the owner (the broker's
// Calm), and to whatever the coordinator puts before it (aheadAsk.Yield). What comes is written in
// groups through the one path that reads a body as the owner would, with decryption off: a body
// fetched ahead is kept as it came, and nothing decrypted is written for mail not opened.

const (
	// aheadBatchTime is how long one set of bodies is meant to take on the wire: the spec's one to
	// two seconds, so giving a connection back or yielding the network is never further away.
	aheadBatchTime = 1500 * time.Millisecond
	// aheadFirstBatch is the bytes of a set before the account's throughput is known: small, so
	// the first measure comes quickly on a slow network.
	aheadFirstBatch = 64 << 10
	// aheadMinBatch and aheadMaxBatch bound a set's bytes whatever was measured: a set always
	// carries something, and one measure on a fast loopback never asks for a whole mailbox.
	aheadMinBatch = 16 << 10
	aheadMaxBatch = 16 << 20
	// aheadMaxSet is the most messages one set names (the adapter cuts a UID set at 100 anyway).
	aheadMaxSet = 100
	// aheadUnknownSize is what a message held without its size (synced before sizes were kept)
	// counts for in a set: a typical mail's size.
	aheadUnknownSize = 50 << 10
	// aheadGroup and aheadGroupTime bound a group of bodies written together: a few dozen bodies,
	// or a few hundred milliseconds of them, so the owner's own writes wait for one group at most
	// and a cut connection loses at most what was in flight.
	aheadGroup     = 25
	aheadGroupTime = 300 * time.Millisecond
	// aheadWaitTold is how long fetching ahead gives way before its piece says it waits.
	aheadWaitTold = time.Second
)

// aheadVerdict is what the coordinator says of a message about to go in a set.
type aheadVerdict int

const (
	// aheadTake: fetch it.
	aheadTake aheadVerdict = iota
	// aheadSkip: leave it for now.
	aheadSkip
	// aheadStop: fetch nothing more (the settings changed, the pass was replaced).
	aheadStop
)

// aheadAsk is how one call of FetchAhead is to go: the most a body may come to (Limit, bytes), a
// channel closed when other work takes the place of fetching ahead (Yield, looked at between
// sets), what the coordinator says of each message before it goes in a set (Admit), and what is
// told of each message once it is settled (Each: what it kept, or why not; false stops). nil
// funcs take every message and tell nothing.
type aheadAsk struct {
	Limit int
	Yield <-chan struct{}
	Admit func(id model.MessageID) aheadVerdict
	Each  func(id model.MessageID, k kept, err error) bool
	// Turn waits for the server's turn at fetching ahead before each fetch, never while the
	// account itself gives way: ok is false when ctx ended first, and end gives the turn back.
	Turn func(ctx context.Context) (end func(), ok bool)
}

func (a aheadAsk) admit(id model.MessageID) aheadVerdict {
	if a.Admit == nil {
		return aheadTake
	}
	return a.Admit(id)
}

// turn waits for the server's turn (Turn); a nil Turn is always this account's.
func (a aheadAsk) turn(ctx context.Context) (end func(), ok bool) {
	if a.Turn == nil {
		return func() {}, true
	}
	return a.Turn(ctx)
}

func (a aheadAsk) each(id model.MessageID, k kept, err error) bool {
	return a.Each == nil || a.Each(id, k, err)
}

func (a aheadAsk) yielded() bool {
	if a.Yield == nil {
		return false
	}
	select {
	case <-a.Yield:
		return true
	default:
		return false
	}
}

// aheadOneByOne is FetchAhead for a syncer that fetches one body at a time (fetch): each message
// admitted, fetched and told in turn, giving way between them.
func aheadOneByOne(ctx context.Context, ids []model.MessageID, ask aheadAsk,
	fetch func(ctx context.Context, id model.MessageID, limit int) (kept, error)) (int, error) {
	fetched := 0
	for _, id := range ids {
		if ask.yielded() || ctx.Err() != nil {
			return fetched, nil
		}
		switch ask.admit(id) {
		case aheadSkip:
			continue
		case aheadStop:
			return fetched, errAheadStopped
		}
		end, ok := ask.turn(ctx)
		if !ok {
			return fetched, nil
		}
		k, err := fetch(ctx, id, ask.Limit)
		end()
		if err == nil && len(k.ids) > 0 {
			fetched++
		}
		if !ask.each(id, k, err) {
			return fetched, errAheadStopped
		}
	}
	return fetched, nil
}

// FetchAhead fetches the bodies of ids, messages of folder not opened, by sets cut to
// aheadBatchTime, and keeps each as it came (never decrypted) in groups, telling ask.Each of every
// message. A message over ask.Limit is not fetched (errBodyTooLarge); one larger than a set is
// fetched alone in ranges (prefetchBody). A set the server refuses whole is asked for again one
// message at a time; a refusal of the folder (folderRefusal), a server asking to wait or a lost
// connection is told of the first message it left and ends the call, what came before it kept.
// It returns how many bodies it kept, early when ask.Yield closes.
func (s *Syncer) FetchAhead(ctx context.Context, folder model.FolderID, ids []model.MessageID, ask aheadAsk) (int, error) {
	if s.isRetired() {
		return 0, closedErr()
	}
	f, err := s.store.Folder(ctx, folder)
	if err != nil {
		return 0, storeErr(err)
	}
	// Its uids are JMAP's, not the server's, until the folder is renumbered (leaveJMAP).
	if numbered, err := s.numberedByJMAP(ctx, folder); err != nil || numbered {
		return 0, err
	}
	ask.Limit = max(ask.Limit, 1)
	pending := slices.Clone(ids)
	fetched := 0
	for len(pending) > 0 {
		if yielded, err := s.aheadCalm(ctx, ask.Yield); yielded || err != nil {
			return fetched, err
		}
		if !mayGoOn(ctx) {
			return fetched, errAheadStopped
		}
		set, rest, stop := s.aheadSet(ctx, f, pending, ask)
		pending = rest
		if stop {
			return fetched, errAheadStopped
		}
		if len(set) == 0 {
			continue
		}
		// The server's turn is waited for only now: giving way above holds no other account up.
		end, ok := ask.turn(ctx)
		if !ok {
			return fetched, &SyncError{Kind: KindCancelled, Err: ctx.Err()}
		}
		var n int
		if len(set) == 1 && sizeOf(set[0]) > s.aheadBudget() {
			n, err = s.aheadLarge(ctx, set[0], ask)
		} else {
			n, err = s.fetchSet(ctx, f, set, ask)
		}
		end()
		fetched += n
		if err != nil {
			return fetched, err
		}
	}
	return fetched, nil
}

// aheadCalm waits until fetching ahead need not give way to the owner (the broker's Calm); true
// when yield closed first.
func (s *Syncer) aheadCalm(ctx context.Context, yield <-chan struct{}) (bool, error) {
	b := s.brokerNow()
	if b == nil {
		return false, closedErr()
	}
	select {
	case <-yield:
		return true, nil
	default:
	}
	calm := b.Calm()
	select {
	case <-calm:
		return false, nil
	default:
	}
	// Giving way: other work has the connections. Past a moment (an open's short lease is over
	// sooner, and tells nothing) the piece says so until it goes on.
	told := time.NewTimer(aheadWaitTold)
	defer told.Stop()
	select {
	case <-calm:
		return false, nil
	case <-yield:
		return true, nil
	case <-ctx.Done():
		return false, &SyncError{Kind: KindCancelled, Err: ctx.Err()}
	case <-told.C:
	}
	if p := pieceOf(ctx); p != nil {
		p.Wait(activity.WaitConnection)
		defer p.Resume()
	}
	select {
	case <-calm:
		return false, nil
	case <-yield:
		return true, nil
	case <-ctx.Done():
		return false, &SyncError{Kind: KindCancelled, Err: ctx.Err()}
	}
}

// sizeOf is what a message counts for in a set.
func sizeOf(row model.MessageRow) int {
	if row.Size > 0 {
		return row.Size
	}
	return aheadUnknownSize
}

// aheadBudget is the bytes of the next set: what aheadBatchTime carries at the throughput
// measured, aheadFirstBatch before any.
func (s *Syncer) aheadBudget() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.aheadRate <= 0 {
		return aheadFirstBatch
	}
	return int(min(max(s.aheadRate*aheadBatchTime.Seconds(), aheadMinBatch), aheadMaxBatch))
}

// measured takes a set's bytes and how long it took into the throughput, the last sets weighing
// most.
func (s *Syncer) measured(bytes int, took time.Duration) {
	if bytes <= 0 || took <= 0 {
		return
	}
	rate := float64(bytes) / took.Seconds()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.aheadRate <= 0 {
		s.aheadRate = rate
		return
	}
	s.aheadRate = 0.5*s.aheadRate + 0.5*rate
}

// aheadSet is the next set to fetch from pending, in order, and what is left after it: each
// message looked up and admitted, the ones that cannot be fetched told at once. A message larger
// than a set goes alone. stop when the coordinator said so.
func (s *Syncer) aheadSet(ctx context.Context, f model.Folder, pending []model.MessageID, ask aheadAsk) (set []model.MessageRow, rest []model.MessageID, stop bool) {
	budget := s.aheadBudget()
	account := s.Account().ID
	bytes := 0
	for i, id := range pending {
		if len(set) >= aheadMaxSet {
			return set, pending[i:], false
		}
		row, err := s.store.Message(ctx, id)
		if err != nil {
			if !ask.each(id, kept{}, storeErr(err)) {
				return nil, nil, true
			}
			continue
		}
		if size := sizeOf(row); len(set) > 0 && bytes+size > budget {
			return set, pending[i:], false
		}
		switch ask.admit(id) {
		case aheadSkip:
			continue
		case aheadStop:
			return nil, nil, true
		}
		var refusal error
		switch {
		case row.Account != account:
			refusal = ErrNoSuchMessage
		case row.HasBody:
		case row.UID == 0 || row.Folder != f.ID:
			refusal = ErrNotOnServer
		case row.Size > ask.Limit:
			refusal = errBodyTooLarge
		default:
			set = append(set, row)
			bytes += sizeOf(row)
			if bytes >= budget {
				return set, pending[i+1:], false
			}
			continue
		}
		if !ask.each(id, kept{}, refusal) {
			return nil, nil, true
		}
	}
	return set, nil, false
}

// aheadLarge fetches one message larger than a set, in ranges (prefetchBody), and tells it.
func (s *Syncer) aheadLarge(ctx context.Context, row model.MessageRow, ask aheadAsk) (int, error) {
	k, err := s.prefetchBody(ctx, row.ID, ask.Limit)
	n := 0
	if err == nil && len(k.ids) > 0 {
		n = 1
	}
	if errors.Is(err, errAheadStopped) {
		return n, err
	}
	if !ask.each(row.ID, k, err) {
		return n, errAheadStopped
	}
	if err != nil && (stopsPass(err) || errors.As(err, new(*folderRefusal))) {
		return n, err
	}
	return n, nil
}

// aheadBody is a body that came in a set, for its group.
type aheadBody struct {
	row model.MessageRow
	raw []byte
}

// fetchSet fetches set's bodies with one UID FETCH, on a connection lent for fetching ahead with
// the folder selected, writing them in groups as they come, each write in the account's turn (held
// only for it: the owner's work that takes the turn never waits for the set's network time). What
// each came to is told once the turn is let go of: what is told may itself take the turn (an
// invitation handed to the calendar's intake). A set refused whole is asked for one message at a
// time. A kept connection the server let go of meanwhile is replaced, and the set asked for again,
// while nothing of it came.
func (s *Syncer) fetchSet(ctx context.Context, f model.Folder, set []model.MessageRow, ask aheadAsk) (int, error) {
	byUID := make(map[uint32]model.MessageRow, len(set))
	uids := make([]uint32, 0, len(set))
	for _, row := range set {
		byUID[row.UID] = row
		uids = append(uids, row.UID)
	}
	received := map[uint32]bool{}
	// sizes is each message's size as the server gave it, asked for (learnSizes) where the store
	// holds none.
	sizes := map[uint32]int{}
	for _, row := range set {
		if row.Size > 0 {
			sizes[row.UID] = row.Size
		}
	}
	var group []aheadBody
	// told is what each message came to, told to ask once the account's turn is let go of.
	type told struct {
		id  model.MessageID
		k   kept
		err error
	}
	var tells []told
	tell := func(id model.MessageID, k kept, err error) { tells = append(tells, told{id, k, err}) }
	// halted: fetching ahead may not go on (mayGoOn) mid-set; stopped: ask said stop.
	fetched, halted, stopped := 0, false, false
	flushed := s.aheadNow()
	// writing is how long the set's writes took (the account's turn waited for, and the write):
	// left out of the time the set is measured by, which is its network's.
	var writing time.Duration
	// unkept is a group write's failure: the pass ends with it, its group's messages told it.
	var unkept error
	flush := func() error {
		if len(group) == 0 {
			return nil
		}
		// The account's turn only around the write: the set's network time holds no one up.
		var ks []kept
		began := s.aheadNow()
		defer func() { writing += s.aheadNow().Sub(began) }()
		err := s.exclusive(ctx, func(ctx context.Context) error {
			var err error
			ks, err = s.keepAhead(ctx, f.Kind, group)
			return err
		})
		// A write that failed part of the way kept what it wrote; the rest is told the failure.
		for i, b := range group {
			switch {
			case i < len(ks) && len(ks[i].ids) > 0:
				fetched++
				tell(b.row.ID, ks[i], nil)
			case err != nil:
				tell(b.row.ID, kept{}, err)
			case i < len(ks):
				tell(b.row.ID, ks[i], nil)
			}
		}
		group, flushed = nil, s.aheadNow()
		if err != nil {
			unkept = err
			return err
		}
		if !mayGoOn(ctx) {
			halted = true
		}
		return nil
	}
	started, bytes := s.aheadNow(), 0
	again := func() bool { return len(received) == 0 && len(tells) == 0 }
	err := s.leased(ctx, RoleAhead, f.Path, apart, again, func(ctx context.Context, l *Lease) error {
		if err := selectFor(ctx, l, f); err != nil {
			return err
		}
		started, writing = s.aheadNow(), 0
		if err := learnSizes(ctx, l.Client(), byUID, sizes); err != nil {
			return err
		}
		for _, uid := range uids {
			if sized(sizes, uid) && sizes[uid] > ask.Limit && !received[uid] {
				// Over the cap by the server's word: not downloaded only to be thrown away.
				received[uid] = true
				tell(byUID[uid].ID, kept{}, errBodyTooLarge)
			}
		}
		asked := make([]uint32, 0, len(uids))
		for _, uid := range uids {
			if !received[uid] {
				asked = append(asked, uid)
			}
		}
		if len(asked) == 0 {
			return nil
		}
		// What the set may come to: twice each size the server gave (a size that is an estimate is
		// then still read, and found unfit), the cap where it gave none (or 0).
		within := 0
		for _, uid := range asked {
			if sized(sizes, uid) && sizes[uid] > 0 {
				within = saturating(within, saturating(sizes[uid], sizes[uid]))
			} else {
				within = saturating(within, ask.Limit)
			}
		}
		// The answer is bounded by what was asked; a stop told mid-set lets the rest go unread.
		err := l.Client().FetchBodiesWithin(ctx, asked, within, func(uid uint32, raw []byte) error {
			row, ok := byUID[uid]
			if !ok || received[uid] {
				return nil
			}
			received[uid] = true
			bytes += len(raw)
			switch {
			case len(raw) == 0:
				tell(row.ID, kept{}, errEmptyBody)
			case len(raw) > ask.Limit:
				tell(row.ID, kept{}, errBodyTooLarge)
			case sized(sizes, uid) && len(raw) != sizes[uid]:
				// The server's size is exact (RFC 3501 › 2.3.4): bytes of another length are not
				// the message whole.
				tell(row.ID, kept{}, errUnfitAhead)
			default:
				group = append(group, aheadBody{row: row, raw: raw})
			}
			if len(group) >= aheadGroup || s.aheadNow().Sub(flushed) >= aheadGroupTime {
				if err := flush(); err != nil {
					return err
				}
			}
			if halted {
				return errAheadStopped
			}
			return nil
		})
		if err == nil || errors.Is(err, errAheadStopped) {
			return err
		}
		// A failure of the connection breaks it (the broker closes it); one of the store is the
		// store's.
		return imapErr(err)
	})
	// The set's network time: until its last body came, its writes left out.
	network := s.aheadNow().Sub(started) - writing
	// What came before a failure is kept.
	if ferr := flush(); ferr != nil && err == nil {
		err = ferr
	}
	// Told outside the account's turn, in the order they came.
	for _, t := range tells {
		if !stopped && !ask.each(t.id, t.k, t.err) {
			stopped = true
		}
	}
	if unkept != nil {
		// The store cannot keep what comes: no more is fetched to be thrown away.
		return fetched, unkept
	}
	if err == nil || errors.Is(err, errAheadStopped) {
		s.measured(bytes, network)
	}
	if stopped || halted || errors.Is(err, errAheadStopped) {
		return fetched, errAheadStopped
	}
	left := make([]model.MessageRow, 0, len(set))
	for _, row := range set {
		if !received[row.UID] {
			left = append(left, row)
		}
	}
	switch {
	case err == nil:
		// Asked for and not answered: not on the server (any more).
		for _, row := range left {
			if !ask.each(row.ID, kept{}, imapErr(imap.ErrMessageGone)) {
				return fetched, errAheadStopped
			}
		}
		return fetched, nil
	case len(left) == 0:
		return fetched, nil
	case ctx.Err() != nil:
		return fetched, &SyncError{Kind: KindCancelled, Err: ctx.Err()}
	case len(set) > 1 && !stopsPass(err) && !errors.As(err, new(*folderRefusal)):
		// A refusal of the set: each message asked for alone, so one the server cannot give holds
		// back no other.
		for _, row := range left {
			n, err := s.fetchSet(ctx, f, []model.MessageRow{row}, ask)
			fetched += n
			// The server's refusal of that message alone was told for it: the next is asked.
			if err != nil && (errors.Is(err, errAheadStopped) || ctx.Err() != nil || breaks(err) || stopsPass(err) || errors.As(err, new(*folderRefusal))) {
				return fetched, err
			}
		}
		return fetched, nil
	}
	ask.each(left[0].ID, kept{}, err)
	return fetched, err
}

// saturating is a+b for sizes, at most the largest int.
func saturating(a, b int) int {
	if b > 0 && a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + max(b, 0)
}

// learnSizes asks the server, with one command, the sizes of the messages of byUID the store
// holds none for (synced before sizes were kept), into sizes.
func learnSizes(ctx context.Context, c *imap.Client, byUID map[uint32]model.MessageRow, sizes map[uint32]int) error {
	var unknown []uint32
	for uid := range byUID {
		if !sized(sizes, uid) {
			unknown = append(unknown, uid)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	slices.Sort(unknown)
	got, err := c.Sizes(ctx, unknown)
	if err != nil {
		return imapErr(err)
	}
	for uid, n := range got {
		sizes[uid] = n
	}
	return nil
}

// sized is whether the server's size of uid is known.
func sized(sizes map[uint32]int, uid uint32) bool {
	_, ok := sizes[uid]
	return ok
}

// selectFor selects f on the lease's connection unless it has it selected. A folder the server
// numbered anew since the store last synced it is refused for now: its uids held mean nothing until
// its next sync.
func selectFor(ctx context.Context, l *Lease, f model.Folder) error {
	if l.c.selected == f.Path {
		return nil
	}
	status, err := l.Client().Select(ctx, f.Path)
	if err != nil {
		l.Selected("")
		return selectErr(err)
	}
	l.Selected(f.Path)
	if f.UIDValidity != 0 && status.UIDValidity != 0 && status.UIDValidity != f.UIDValidity {
		return &folderRefusal{err: &SyncError{Kind: KindIMAP, Err: imap.ErrProtocolViolation}}
	}
	return nil
}

// keepAhead keeps a group of bodies fetched ahead.
func (s *Syncer) keepAhead(ctx context.Context, kind model.FolderKind, group []aheadBody) ([]kept, error) {
	return keepAheadGroup(ctx, s.store, s.protections, s.Account(), kind, group, aheadTell(s.tell))
}

// keepAheadGroup keeps each body of group as its message's, and its twins', in one group write
// (store.SetBodiesWritten), read with decryption off (aheadFacts); what each came to, by group's
// order (nothing for one gone or held meanwhile: the owner's open kept it, and counts it), and each
// row whose list facts changed told, also those a group that failed part of the way wrote.
func keepAheadGroup(ctx context.Context, st *store.Store, p *Protections, account model.Account, kind model.FolderKind,
	group []aheadBody, tell func(Change)) ([]kept, error) {
	ws := make([]store.BodyWrite, 0, len(group))
	before := map[model.MessageID]model.MessageRow{}
	for _, b := range group {
		facts, opened := p.aheadFacts(ctx, account, b.row, b.raw)
		p.learn(ctx, account, opened, kind)
		ws = append(ws, store.BodyWrite{ID: b.row.ID, Raw: b.raw, Facts: facts})
		before[b.row.ID] = b.row
		ids, err := st.BodyTwins(ctx, b.row.ID)
		if err != nil {
			continue
		}
		for _, t := range ids {
			if row, err := st.Message(ctx, t); err == nil {
				before[t] = row
			}
		}
	}
	written, err := st.SetBodiesWritten(ctx, ws)
	if err != nil && written == nil {
		return nil, storeErr(err)
	}
	out := make([]kept, len(group))
	for i, b := range group {
		if i >= len(written) {
			break
		}
		for _, id := range written[i] {
			out[i].bytes += len(b.raw)
			out[i].ids = append(out[i].ids, id)
			after, err := st.Message(ctx, id)
			if err != nil {
				continue
			}
			if was, ok := before[id]; !ok || shown(was) != shown(after) {
				tell(Change{Folder: after.Folder, Changed: []model.MessageID{id}})
			}
		}
	}
	return out, storeErr(err)
}

// aheadFacts is bodyFacts for a body fetched ahead, which is never decrypted: a message protected
// by its shape (its row's, or its body's, opensClosed) is read closed, by its outer facts alone,
// without asking a protection to open it; any other is read as the owner would, and should a
// protection still decrypt it, what it found is put aside for the closed facts.
func (p *Protections) aheadFacts(ctx context.Context, account model.Account, row model.MessageRow, raw []byte) (store.BodyFacts, model.OpenedMessage) {
	if !row.IsProtected && !opensClosed(raw) {
		facts, opened := p.bodyFacts(ctx, account, raw)
		if !facts.Decrypted {
			return facts, opened
		}
	}
	return closedFacts(raw), model.OpenedMessage{Content: raw}
}

// opensClosed is whether a body is in a shape any build's protection could open without the
// owner, so it is held closed until opened: an encrypted Content-Type (mime.IsEncryptedShape); a
// root S/MIME application/pkcs7-mime not named signed data (older clients name no smime-type, and
// its DER alone says it is enveloped); inline OpenPGP in its text (inlineArmored); or, at any depth
// up to armorDepth, a part of type application/pgp-encrypted or whose decoded body is an armored
// OpenPGP message (PGP/MIME as Exchange and Outlook.com rewrite it into a multipart/mixed). An
// unreadable message counts as not.
func opensClosed(raw []byte) bool {
	if mime.IsEncryptedShape(raw) || inlineArmored(raw) {
		return true
	}
	root, err := mime.ParseEntity(raw, mime.DefaultLimits())
	if err != nil {
		return false
	}
	if (root.Type == "application/pkcs7-mime" || root.Type == "application/x-pkcs7-mime") &&
		!strings.EqualFold(root.Params["smime-type"], "signed-data") {
		return true
	}
	return armoredPart(root, armorDepth)
}

// armorDepth is how deep opensClosed looks into parts: every shape a protection opens is the
// root's or its direct parts' (an encrypted part deeper inside a plain mail is never opened,
// EFAIL), so a few levels leave margin.
const armorDepth = 4

// armoredMessage begins an armored OpenPGP message (RFC 9580 §6.2).
var armoredMessage = []byte("-----BEGIN PGP MESSAGE-----")

// armoredPart is whether e or a part of it, depth levels down, is application/pgp-encrypted or
// holds an armored OpenPGP message.
func armoredPart(e *mime.Entity, depth int) bool {
	for _, p := range e.Parts {
		if p.Type == "application/pgp-encrypted" || bytes.HasPrefix(bytes.TrimLeft(p.Body, " \t\r\n"), armoredMessage) {
			return true
		}
		if depth > 1 && strings.HasPrefix(p.Type, "multipart/") {
			if inner, err := mime.ParseEntity(p.Raw, mime.DefaultLimits()); err == nil && armoredPart(inner, depth-1) {
				return true
			}
		}
	}
	return false
}

// inlineArmored is whether the message's text is inline OpenPGP (inlineArmor), which nothing in
// its Content-Type says: an unreadable message counts as not.
func inlineArmored(raw []byte) bool {
	m, err := mime.Parse(raw, mime.DefaultLimits())
	return err == nil && (strings.Contains(m.TextBody, inlineArmor) || strings.Contains(m.HTMLBody, inlineArmor))
}

// closedFacts is what a protected message not opened is kept with: protected, its invitation
// mark from its outer parts, and no words, files or preview.
func closedFacts(raw []byte) store.BodyFacts {
	m, err := mime.Parse(raw, mime.DefaultLimits())
	if err != nil {
		return store.BodyFacts{Protected: true}
	}
	return store.BodyFacts{Read: true, Protected: true, IsInvitation: m.Invitation}
}
