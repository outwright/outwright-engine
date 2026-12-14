// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/store"
)

// Fetching ahead by sets: one UID FETCH for many bodies, cut by time, giving way to the owner,
// keeping what came before a cut, and never decrypting.

// bodySets is the uids of each FETCH of whole bodies the server served, in order.
func bodySets(served []string) [][]uint32 {
	var out [][]uint32
	for _, line := range served {
		if !strings.Contains(line, "UID FETCH") || !strings.Contains(line, "BODY.PEEK[])") {
			continue
		}
		words := strings.Fields(line)
		i := slices.Index(words, "FETCH")
		if i < 0 || i+1 >= len(words) {
			continue
		}
		out = append(out, uidsIn(words[i+1]))
	}
	return out
}

// uidsIn is the uids of an IMAP uid set ("1:3,7").
func uidsIn(set string) []uint32 {
	var out []uint32
	for _, part := range strings.Split(set, ",") {
		from, to, ranged := strings.Cut(part, ":")
		a, err := strconv.ParseUint(from, 10, 32)
		if err != nil {
			continue
		}
		b := a
		if ranged {
			if b, err = strconv.ParseUint(to, 10, 32); err != nil {
				continue
			}
		}
		for u := a; u <= b && u-a < 10_000; u++ {
			out = append(out, uint32(u))
		}
	}
	return out
}

func countServed(served []string, word string) int {
	n := 0
	for _, line := range served {
		if strings.Contains(line, word) {
			n++
		}
	}
	return n
}

// deliverMany delivers n messages of about size bytes to the Inbox, the newest last.
func (h *harness) deliverMany(n, size int) {
	h.t.Helper()
	for i := range n {
		h.imap.Deliver(msg{subject: "m" + strconv.Itoa(i), date: daysAgo(float64(n-i) / 10),
			body: strings.Repeat("x", size)}.bytes(), "INBOX")
	}
}

func (h *harness) heldCount(folder model.FolderID) int {
	h.t.Helper()
	n := 0
	for _, r := range h.rowsIn(folder) {
		if r.HasBody {
			n++
		}
	}
	return n
}

// 30 small bodies come in at most one FETCH per page of the pass, after one SELECT.
func TestAheadFetchesBySets(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(30, 100)
	s := h.synced()
	// The account's throughput is known (a loopback's), so the first set is not the cautious one a
	// new account starts with: the messages, padded past a sync's sample, would not fit it.
	s.measured(4<<20, time.Second)
	h.imap.ForgetServedCommands()
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	inbox := h.folder(model.FolderInbox).ID
	if n := h.heldCount(inbox); n != 30 {
		t.Fatalf("held %d of 30", n)
	}
	served := h.imap.ServedCommands()
	if sets, most := bodySets(served), (30+prefetchBatch-1)/prefetchBatch; len(sets) > most {
		t.Errorf("%d FETCHes of bodies, want at most %d: %v", len(sets), most, sets)
	}
	if n := countServed(served, " SELECT "); n != 1 {
		t.Errorf("%d SELECTs, want 1: %q", n, served)
	}
}

// On a network of 100 KB/s, a set after the first carries about one to two seconds of it.
func TestAheadBatchesByTime(t *testing.T) {
	t.Parallel()
	const size, rate = 10_000, 100_000
	h := newHarness(t)
	h.deliverMany(30, size)
	s := h.synced()
	rows := h.rows(model.FolderInbox)
	ids := make([]model.MessageID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	s.aheadNow = (&networkClock{imap: h.imap, rate: rate}).now
	h.imap.ForgetServedCommands()
	if _, err := s.FetchAhead(ctx(), h.folder(model.FolderInbox).ID, ids, aheadAsk{Limit: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	sets := bodySets(h.imap.ServedCommands())
	if len(sets) < 2 {
		t.Fatalf("sets %v", sets)
	}
	for _, set := range sets[1 : len(sets)-1] {
		bytes := len(set) * size
		if bytes < rate*8/10 || bytes > rate*22/10 {
			t.Errorf("a set of %d bytes at %d a second: %v", bytes, rate, sets)
		}
	}
}

// Writes that wait for the account's turn (the owner's work, a sync) do not shrink the sets: a set
// is sized by the time its bodies took on the network, so on a network of 100 KB/s it still
// carries at least most of a second of it.
func TestAheadSetsAreSizedByTheNetworkNotTheWrites(t *testing.T) {
	t.Parallel()
	const size, rate = 10_000, 100_000
	h := newHarness(t)
	h.deliverMany(40, size)
	s := h.synced()
	rows := h.rows(model.FolderInbox)
	ids := make([]model.MessageID, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	clock := &networkClock{imap: h.imap, rate: rate}
	s.aheadNow = clock.now
	// Other work holds the account's turn, so each group of bodies waits 400 ms to be written: the
	// turn is held until a write waits for it, the clock moved on 400 ms, and the turn let go.
	done := make(chan struct{})
	held := make(chan struct{})
	go func() {
		defer close(held)
		for {
			if h.lock.Acquire(ctx()) != nil {
				return
			}
			waiting := false
			wait.Until(t, "a write to wait for the account's turn, or the fetch to end", func() bool {
				select {
				case <-done:
					return true
				default:
				}
				waiting = h.lock.Waiting() > 0
				return waiting
			})
			if waiting {
				clock.waited.Add(int64(400 * time.Millisecond))
			}
			h.lock.Release()
			if !waiting {
				return
			}
		}
	}()
	h.imap.ForgetServedCommands()
	_, err := s.FetchAhead(ctx(), h.folder(model.FolderInbox).ID, ids, aheadAsk{Limit: 1 << 20})
	close(done)
	wait.Recv(t, "the turn's holder to end", held)
	if clock.waited.Load() == 0 {
		t.Fatal("no write waited for the account's turn")
	}
	if err != nil {
		t.Fatal(err)
	}
	sets := bodySets(h.imap.ServedCommands())
	if len(sets) < 3 {
		t.Fatalf("sets %v", sets)
	}
	for _, set := range sets[1 : len(sets)-1] {
		if bytes := len(set) * size; bytes < rate*8/10 {
			t.Errorf("a set of %d bytes at %d a second, the writes' waits counted as the network's: %v", bytes, rate, sets)
		}
	}
}

// An open during fetching ahead runs while the set under way ends, and the next set waits for it.
func TestAheadYieldsToOwnerOpen(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(12, 100)
	s := h.synced()
	rows := h.rows(model.FolderInbox)
	slices.SortFunc(rows, func(a, b model.MessageRow) int { return int(a.UID) - int(b.UID) })
	opened := rows[len(rows)-1]
	var ids []model.MessageID
	for _, r := range rows[:len(rows)-1] {
		ids = append(ids, r.ID)
	}
	// One message a set: fetching ahead would go on through the open. Its first set is held, so the
	// open comes while a set is under way.
	s.mu.Lock()
	s.aheadRate = 1
	s.mu.Unlock()
	h.imap.ForgetServedCommands()
	h.imap.HoldBodies()
	defer h.imap.ReleaseBodies()
	board := activity.New(time.Now, nil, nil)
	piece := board.Start(s.Account().ID, activity.KindFetchAhead, h.folder(model.FolderInbox).ID)
	ahead := make(chan error, 1)
	go func() {
		_, err := s.FetchAhead(withPiece(ctx(), piece), h.folder(model.FolderInbox).ID, ids, aheadAsk{Limit: 1 << 20})
		ahead <- err
	}()
	wait.Until(t, "fetching ahead never started", func() bool { return len(bodySets(h.imap.ServedCommands())) > 0 })
	// The open's SELECT is held, so the open lasts as long as the test likes.
	h.imap.HoldSelects("INBOX")
	defer h.imap.ReleaseSelects()
	open := make(chan error, 1)
	go func() {
		_, err := s.TakeBody(ctx(), opened.ID)
		open <- err
	}()
	wait.Until(t, "the open never reached the server", func() bool { return countServed(h.imap.ServedCommands(), " SELECT ") > 0 })
	before := len(bodySets(h.imap.ServedCommands()))
	// The set under way ends; fetching ahead then gives way to the open, and says it waits.
	h.imap.ReleaseBodies()
	wait.Until(t, "fetching ahead to give way to the open", func() bool {
		w, ok := workOf(board, s.Account().ID, activity.KindFetchAhead)
		return ok && w.Waiting == activity.WaitConnection
	})
	during := len(bodySets(h.imap.ServedCommands())) - before
	h.imap.ReleaseSelects()
	if err := <-open; err != nil {
		t.Fatal(err)
	}
	if during > 1 {
		t.Errorf("%d sets fetched ahead while the open ran, want the one under way at most", during)
	}
	if err := <-ahead; err != nil {
		t.Fatal(err)
	}
	if n := h.heldCount(h.folder(model.FolderInbox).ID); n != len(rows) {
		t.Errorf("held %d of %d", n, len(rows))
	}
}

// A connection cut after 3 bodies of 5: the 3 are held, and the next run fetches the other 2
// alone.
func TestDropMidBatchKeepsWhatCame(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(5, 100)
	s := h.synced()
	inbox := h.folder(model.FolderInbox).ID
	var ids []model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		ids = append(ids, r.ID)
	}
	h.imap.DropFetchAfter(3)
	if _, err := s.FetchAhead(ctx(), inbox, ids, aheadAsk{Limit: 1 << 20}); err == nil {
		t.Fatal("a cut connection went unnoticed")
	}
	if n := h.heldCount(inbox); n != 3 {
		t.Fatalf("held %d after the cut, want the 3 that came", n)
	}
	h.imap.ForgetServedCommands()
	if _, err := s.FetchAhead(ctx(), inbox, ids, aheadAsk{Limit: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if n := h.heldCount(inbox); n != 5 {
		t.Fatalf("held %d after the next run", n)
	}
	var asked []uint32
	for _, set := range bodySets(h.imap.ServedCommands()) {
		asked = append(asked, set...)
	}
	if len(asked) != 2 {
		t.Errorf("the next run asked for %v, want the 2 left", asked)
	}
}

// holdIn is a message held without its body in folder, dated days ago.
func (h *harness) holdIn(folder model.FolderID, uid uint32, days float64) model.MessageID {
	h.t.Helper()
	ids, err := h.store.UpsertMessages(ctx(), folder, []model.MessageRow{{
		UID: uid, Thread: model.ThreadID("t" + strconv.Itoa(int(folder)) + "-" + strconv.Itoa(int(uid))),
		From: model.Address{Email: "bo@example.org"}, Subject: "Hej", Date: daysAgo(days), InboxClass: model.InboxFocused,
	}})
	must(h.t, err)
	return ids[0]
}

// The folder the owner lists has its bodies fetched first, before the Inbox's.
func TestScreenFolderFirst(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Projects", "")
	s := h.ahead()
	inbox, projects := h.folder(model.FolderInbox).ID, h.folderAt("Projects").ID
	in := h.holdIn(inbox, 1, 1)
	shown := h.holdIn(projects, 1, 2)
	c, _ := h.coordinator()
	c.Show(ctx(), projects)
	c.prefetch(ctx(), s)
	if got, want := s.askedFor(), []model.MessageID{shown, in}; !slices.Equal(got, want) {
		t.Fatalf("fetched ahead %v, want the folder on screen first %v", got, want)
	}
}

// orderSyncer records the order of lists synced and bodies fetched ahead, by folder.
type orderSyncer struct {
	*aheadSyncer
	mu     sync.Mutex
	events []string
}

func (o *orderSyncer) note(e string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, e)
}

func (o *orderSyncer) noted() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.events)
}

func (o *orderSyncer) SyncFolders(context.Context) error { return nil }

func (o *orderSyncer) SyncFolder(_ context.Context, f model.FolderID) error {
	o.note("list:" + strconv.Itoa(int(f)))
	return nil
}

func (o *orderSyncer) FetchNewInvitations(context.Context, model.FolderID) error { return nil }

func (o *orderSyncer) RunActions(context.Context) error { return nil }

func (o *orderSyncer) Disconnect() {}

func (o *orderSyncer) FetchAhead(ctx context.Context, f model.FolderID, ids []model.MessageID, ask aheadAsk) (int, error) {
	o.note("body:" + strconv.Itoa(int(f)))
	return o.aheadSyncer.FetchAhead(ctx, f, ids, ask)
}

// refreshed runs a refresh of the account on s and waits for fetching ahead to settle.
func (h *harness) refreshed(c *Coordinator, s mailSyncer) {
	h.t.Helper()
	p := &passes{}
	c.afterPrefetch = p.ended
	h.running(c, s)
	c.RefreshAll(ctx())
	wait.Until(h.t, "fetching ahead to settle", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.prefetching[h.account.ID]
	})
}

// Every kept folder's list is synced before any other folder's bodies are fetched ahead.
func TestListsBeforeOtherBodies(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Archive", `\Archive`)
	o := &orderSyncer{aheadSyncer: h.ahead()}
	inbox, sent, archive := h.folder(model.FolderInbox).ID, h.folder(model.FolderSent).ID, h.folderAt("Archive").ID
	for _, f := range []model.FolderID{inbox, sent, archive} {
		h.holdIn(f, 1, 1)
	}
	c, _ := h.coordinator()
	h.refreshed(c, o)
	events := o.noted()
	lastList := -1
	for i, e := range events {
		if strings.HasPrefix(e, "list:") {
			lastList = i
		}
	}
	for i, e := range events {
		if strings.HasPrefix(e, "body:") && e != "body:"+strconv.Itoa(int(inbox)) && i < lastList {
			t.Fatalf("bodies of another folder before every list: %v", events)
		}
	}
	for _, f := range []model.FolderID{inbox, sent, archive} {
		if !slices.Contains(events, "body:"+strconv.Itoa(int(f))) {
			t.Errorf("no bodies of folder %d fetched ahead: %v", f, events)
		}
	}
}

// A view of all mail (\All) has its list synced and its bodies fetched last.
func TestAllMailLast(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Archive", `\Archive`)
	h.imap.AddFolder("All", `\All`)
	o := &orderSyncer{aheadSyncer: h.ahead()}
	all := h.folderAt("All").ID
	must(t, h.store.SetFolderSyncMode(ctx(), all, store.ModeKept))
	inbox, archive := h.folder(model.FolderInbox).ID, h.folderAt("Archive").ID
	inAll := h.holdIn(all, 1, 0.5)
	inArchive := h.holdIn(archive, 1, 2)
	inInbox := h.holdIn(inbox, 1, 3)
	c, _ := h.coordinator()
	c.prefetch(ctx(), o)
	if got, want := o.askedFor(), []model.MessageID{inInbox, inArchive, inAll}; !slices.Equal(got, want) {
		t.Fatalf("fetched ahead %v, want \\All's last %v", got, want)
	}
	o.events = nil
	c2, _ := h.coordinator()
	h.refreshed(c2, o)
	var lists []string
	for _, e := range o.noted() {
		if strings.HasPrefix(e, "list:") {
			lists = append(lists, e)
		}
	}
	if len(lists) == 0 || lists[len(lists)-1] != "list:"+strconv.Itoa(int(all)) {
		t.Errorf("lists synced %v, want \\All's last", lists)
	}
}

// An OpenPGP message fetched ahead is kept closed: not decrypted, and none of its plaintext's
// words indexed.
func TestAheadLeavesProtectedClosed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(append([]byte("Date: "+daysAgo(1).Format(time.RFC1123Z)+"\r\n"), encryptedMime("Sealed")...), "INBOX")
	p := newFake(t)
	s := h.syncerWith(protections(p))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	rows := h.rows(model.FolderInbox)
	if len(rows) != 1 || !rows[0].HasBody {
		t.Fatalf("rows %+v", rows)
	}
	if rows[0].IsDecrypted || !rows[0].IsProtected {
		t.Errorf("fetched ahead decrypted: %+v", rows[0])
	}
	if got := h.found("Quarterly"); len(got) != 0 {
		t.Errorf("the plaintext's words were indexed: %v", got)
	}
	if told := p.toldAccounts(); len(told) != 0 {
		t.Errorf("a protection was asked to open it: %v", told)
	}
}

// A folder synced when opened is not synced by a refresh, is synced when the owner lists it, and
// again every interval while it is shown.
func TestOnOpenFolderSyncedWhenShown(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Projects", "")
	h.imap.Deliver(mail("first"), "Projects")
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.WatchInterval = 100 * time.Millisecond })
	h.start(c)
	h.idling()
	c.RefreshAll(ctx())
	projects := h.folderAt("Projects")
	if rows := h.rowsIn(projects.ID); len(rows) != 0 {
		t.Fatalf("a refresh synced a folder synced when opened: %d", len(rows))
	}
	c.Show(ctx(), projects.ID)
	wait.Until(t, "listing the folder did not sync it", func() bool { return len(h.rowsIn(projects.ID)) == 1 })
	h.imap.Deliver(mail("second"), "Projects")
	wait.Until(t, "the folder shown was not synced again", func() bool { return len(h.rowsIn(projects.ID)) == 2 })
}

// A folder not synced is synced neither by a refresh nor when listed.
func TestNoneFolderNeverSynced(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Old", "")
	h.imap.Deliver(mail("old"), "Old")
	h.imap.AddFolder("Family", "")
	h.imap.AddFolder("Projects", "")
	h.imap.Deliver(mail("a project"), "Projects")
	must(t, h.syncer().SyncFolders(ctx()))
	old := h.folderAt("Old")
	must(t, h.store.SetFolderSyncMode(ctx(), old.ID, store.ModeNone))
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.WatchInterval = 50 * time.Millisecond })
	h.start(c)
	h.idling()
	h.imap.ForgetServedCommands()
	c.RefreshAll(ctx())
	c.Show(ctx(), old.ID)
	// Barriers: a later pass of the watch, with the folder still shown, brings an alert folder's new
	// mail; and a later folder shown is synced on the path a show of the first would have taken.
	family := h.folderAt("Family")
	must(t, h.store.SetFolderAlerts(ctx(), family.ID, true))
	h.imap.Deliver(mail("for the family"), "Family")
	wait.Until(t, "a pass of the watch after the show", func() bool { return len(h.rowsIn(family.ID)) == 1 })
	projects := h.folderAt("Projects")
	c.Show(ctx(), projects.ID)
	wait.Until(t, "the next folder shown to be synced", func() bool { return len(h.rowsIn(projects.ID)) == 1 })
	if n := countServed(h.imap.ServedCommands(), `SELECT "OLD"`) + countServed(h.imap.ServedCommands(), "SELECT OLD"); n != 0 {
		t.Errorf("the folder was selected %d times", n)
	}
	if rows := h.rowsIn(old.ID); len(rows) != 0 {
		t.Errorf("rows %d", len(rows))
	}
}

// A folder with alerts besides the Inbox is polled: its new mail comes without a refresh.
func TestAlertFolderPolled(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Family", "")
	must(t, h.syncer().SyncFolders(ctx()))
	family := h.folderAt("Family")
	must(t, h.store.SetFolderAlerts(ctx(), family.ID, true))
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.WatchInterval = 100 * time.Millisecond })
	h.start(c)
	h.idling()
	h.imap.Deliver(mail("from home"), "Family")
	wait.Until(t, "the folder with alerts was never polled", func() bool { return len(h.rowsIn(family.ID)) == 1 })
}

// A server that says wait stops fetching ahead, which does not ask again soon; the owner's open
// still goes to the server.
func TestThrottleStopsAheadFirst(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(3, 100)
	s := h.synced()
	h.imap.RefuseBodyFetches("NO [UNAVAILABLE] Try later")
	c, _ := h.coordinator()
	c.prefetch(ctx(), s)
	inbox := h.folder(model.FolderInbox).ID
	if n := h.heldCount(inbox); n != 0 {
		t.Fatalf("held %d while the server said wait", n)
	}
	h.imap.ForgetServedCommands()
	c.prefetch(ctx(), s)
	if sets := bodySets(h.imap.ServedCommands()); len(sets) != 0 {
		t.Errorf("fetching ahead asked again at once: %v", sets)
	}
	h.imap.RefuseBodyFetches("")
	id := h.rows(model.FolderInbox)[0].ID
	if err := c.FetchBody(ctx(), id); err != nil {
		t.Fatalf("the owner's open: %v", err)
	}
	if !h.hasBody(id) {
		t.Error("the open kept nothing")
	}
}

// A NO with a code that refuses the account for now (RFC 5530 LIMIT, as a server answers past its
// rate) stops fetching ahead as UNAVAILABLE does, read off the wire: no other message is asked for,
// and fetching ahead does not ask again soon.
func TestALimitAnsweredToABodyFetchStopsAhead(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(3, 100)
	s := h.synced()
	h.imap.RefuseBodyFetches("NO [LIMIT] Too many requests")
	c, _ := h.coordinator()
	h.imap.ForgetServedCommands()
	c.prefetch(ctx(), s)
	// The one fetch, sent again by the client retry.Tries times before the LIMIT is the service's.
	sets := bodySets(h.imap.ServedCommands())
	if len(sets) != lastingNo {
		t.Fatalf("fetching ahead went on past the limit: %v", sets)
	}
	for _, set := range sets {
		if !slices.Equal(set, sets[0]) {
			t.Fatalf("fetching ahead asked for another message: %v", sets)
		}
	}
	h.imap.ForgetServedCommands()
	c.prefetch(ctx(), s)
	if sets := bodySets(h.imap.ServedCommands()); len(sets) != 0 {
		t.Errorf("fetching ahead asked again at once: %v", sets)
	}
}

// A Gmail account past the day's allowance waits (backoff) until the next day; opens still fetch.
func TestDailyAllowanceStopsAhead(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	h.imap.Deliver(msg{subject: "one", date: daysAgo(1)}.bytes(), "INBOX")
	h.imap.Deliver(msg{subject: "two", date: daysAgo(2)}.bytes(), "INBOX")
	s := h.synced()
	clock := &testClock{now: fixedNow}
	c, _ := h.coordinator(clock.shape)
	c.aheadSpent[h.account.ID] = daySpent{day: fixedNow.UTC().Truncate(24 * time.Hour), bytes: gmailAheadAllowance}
	c.prefetch(ctx(), s)
	ids := h.inboxIDs()
	if h.hasBody(ids["one"]) || h.hasBody(ids["two"]) {
		t.Fatalf("held one %v, two %v: want nothing past the allowance", h.hasBody(ids["one"]), h.hasBody(ids["two"]))
	}
	waiting := false
	for _, w := range c.Board().Work(h.account.ID) {
		if w.Kind == activity.KindFetchAhead && w.Waiting == activity.WaitBackoff {
			waiting = true
		}
	}
	if !waiting {
		t.Errorf("fetching ahead is not waiting on the board: %+v", c.Board().Work(h.account.ID))
	}
	clock.add(time.Hour)
	c.prefetch(ctx(), s)
	if h.hasBody(ids["two"]) {
		t.Fatal("fetched ahead past the allowance the same day")
	}
	if _, err := s.TakeBody(ctx(), ids["two"]); err != nil || !h.hasBody(ids["two"]) || h.hasBody(ids["one"]) {
		t.Fatalf("the owner's open: %v", err)
	}
	h.imap.Deliver(msg{subject: "three", date: fixedNow.Add(12 * time.Hour)}.bytes(), "INBOX")
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	clock.add(24 * time.Hour)
	c.prefetch(ctx(), s)
	if !h.hasBody(h.inboxIDs()["three"]) || !h.hasBody(ids["one"]) {
		t.Error("the next day fetched nothing ahead")
	}
}

// Fetching ahead never passes the day's allowance by a set: what a set may bring is weighed
// against what is left of it before the set is asked for.
func TestASetDoesNotPassTheDailyAllowance(t *testing.T) {
	t.Parallel()
	h := gmailHarness(t)
	for i, subject := range []string{"one", "two", "three"} {
		h.imap.Deliver(beyondSample(msg{subject: subject, date: daysAgo(float64(i + 1))}.bytes()), "INBOX")
	}
	s := h.synced()
	size := h.rows(model.FolderInbox)[0].Size
	if size <= 0 {
		t.Fatal("the server gave no size")
	}
	c, _ := h.coordinator()
	today := fixedNow.UTC().Truncate(24 * time.Hour)
	// Room left for one message and a little more, not for two.
	c.aheadSpent[h.account.ID] = daySpent{day: today, bytes: gmailAheadAllowance - int64(size) - int64(size)/2}
	c.prefetch(ctx(), s)
	if spent := c.aheadSpent[h.account.ID].bytes; spent > gmailAheadAllowance {
		t.Errorf("fetching ahead took %d bytes past the day's allowance", spent-gmailAheadAllowance)
	}
}

// The Graph syncer fetches ahead through the seam (FetchAhead), each body kept and told.
func TestGraphOnNewSeam(t *testing.T) {
	t.Parallel()
	g := newGraphMail(t)
	for _, subject := range []string{"One", "Two"} {
		g.graph.PutMail(g.folders["inbox"], g.message(subject, fixedNow.Add(-time.Hour)))
	}
	s := g.syncer()
	g.sync(s, model.FolderInbox)
	rows := g.rows(model.FolderInbox)
	var ids []model.MessageID
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	var told []model.MessageID
	n, err := s.FetchAhead(ctx(), rows[0].Folder, ids, aheadAsk{Limit: 1 << 20, Each: func(id model.MessageID, k kept, err error) bool {
		if err == nil && len(k.ids) > 0 {
			told = append(told, id)
		}
		return true
	}})
	if err != nil || n != 2 || len(told) != 2 {
		t.Fatalf("fetched %d, told %v, %v", n, told, err)
	}
	for _, r := range g.rows(model.FolderInbox) {
		if !r.HasBody {
			t.Errorf("%q has no body", r.Subject)
		}
	}
}

// A body fetched ahead closed is opened as any other: the open decrypts it and keeps what it
// found, its real subject among it.
func TestAnOpenDecryptsABodyFetchedAheadClosed(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.Deliver(append([]byte("Date: "+daysAgo(1).Format(time.RFC1123Z)+"\r\n"), encryptedMime("...")...), "INBOX")
	p := newFake(t)
	s := h.syncerWith(protections(p))
	must(t, s.SyncFolder(ctx(), h.folder(model.FolderInbox).ID))
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Protections = protections(p) })
	c.prefetch(ctx(), s)
	id := h.rows(model.FolderInbox)[0].ID
	opened, err := c.Open(ctx(), id)
	must(t, err)
	if opened.Row.Subject != "Budget" || !opened.Row.IsDecrypted {
		t.Errorf("opened %+v", opened.Row)
	}
}

// Fetching ahead giving way before a set (the owner's lease out, or a sync waiting for a
// connection) says on its piece that it waits for a connection, so the status line never shows
// it downloading while nothing comes; once it goes on, the wait is over.
func TestAheadGivingWayIsToldAsAWait(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(3, 100)
	s := h.synced()
	var ids []model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		ids = append(ids, r.ID)
	}
	b := s.brokerNow()
	if b == nil {
		t.Fatal("no broker")
	}
	owner, err := b.Borrow(ctx(), RoleOwner, "")
	if err != nil {
		t.Fatal(err)
	}
	board := activity.New(time.Now, nil, nil)
	account := s.Account().ID
	piece := board.Start(account, activity.KindFetchAhead, h.folder(model.FolderInbox).ID)
	ahead := make(chan error, 1)
	go func() {
		_, err := s.FetchAhead(withPiece(ctx(), piece), h.folder(model.FolderInbox).ID, ids, aheadAsk{Limit: 1 << 20})
		ahead <- err
	}()
	waiting := func() activity.Wait {
		for _, w := range board.Work(account) {
			if w.Kind == activity.KindFetchAhead {
				return w.Waiting
			}
		}
		return ""
	}
	wait.Until(t, "fetching ahead giving way is told as", func() bool { return waiting() == activity.WaitConnection })
	owner.Return(nil)
	if err := <-ahead; err != nil {
		t.Fatal(err)
	}
	if w := waiting(); w != "" {
		t.Errorf("fetching ahead gone on is still told as waiting (%q)", w)
	}
}

// A sync waiting for a connection makes fetching ahead give way, told as a wait (#250: a new
// account's first sync took the connections and the line said "0 of 100").
func TestAheadGivingWayToASyncIsToldAsAWait(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.deliverMany(3, 100)
	s := h.synced()
	var ids []model.MessageID
	for _, r := range h.rows(model.FolderInbox) {
		ids = append(ids, r.ID)
	}
	b := s.brokerNow()
	if b == nil {
		t.Fatal("no broker")
	}
	// The background's connections all lent, and one more sync waits for one.
	var held []*Lease
	for range 8 {
		l := lentOrWaiting(t, b, RoleSync, "")
		if l == nil {
			break
		}
		held = append(held, l)
	}
	waits := make(chan *Lease, 1)
	go func() {
		l, err := b.Borrow(ctx(), RoleSync, "")
		if err != nil {
			waits <- nil
			return
		}
		waits <- l
	}()
	board := activity.New(time.Now, nil, nil)
	account := s.Account().ID
	piece := board.Start(account, activity.KindFetchAhead, h.folder(model.FolderInbox).ID)
	ahead := make(chan error, 1)
	go func() {
		_, err := s.FetchAhead(withPiece(ctx(), piece), h.folder(model.FolderInbox).ID, ids, aheadAsk{Limit: 1 << 20})
		ahead <- err
	}()
	waiting := func() activity.Wait {
		for _, w := range board.Work(account) {
			if w.Kind == activity.KindFetchAhead {
				return w.Waiting
			}
		}
		return ""
	}
	wait.Until(t, "fetching ahead giving way to a sync told as a wait for a connection", func() bool { return waiting() == activity.WaitConnection })
	for _, l := range held {
		l.Return(nil)
	}
	if l := <-waits; l != nil {
		l.Return(nil)
	}
	if err := <-ahead; err != nil {
		t.Fatal(err)
	}
}

// networkClock is the clock of a network that carries rate bytes a second: the bytes the server has
// sent so far, over the rate, and the time the test has moved it on by hand (waited).
type networkClock struct {
	imap   *imapserver.Server
	rate   int64
	waited atomic.Int64
}

func (c *networkClock) now() time.Time {
	return time.Unix(0, 0).Add(time.Duration(c.imap.Sent()*int64(time.Second)/c.rate + c.waited.Load()))
}
