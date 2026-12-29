// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package compose

import (
	"encoding/json"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/activity"
)

// caught takes the broadcasts, the sticky ones by key.
type caught struct {
	events []protocol.Event
	sticky map[string]protocol.Event
	// toApps is what was broadcast to the apps alone; appHere is whether an app is connected.
	toApps  []protocol.Event
	appHere bool
}

func (c *caught) Broadcast(e protocol.Event) { c.events = append(c.events, e) }

func (c *caught) BroadcastSticky(key string, e protocol.Event) {
	if c.sticky == nil {
		c.sticky = map[string]protocol.Event{}
	}
	c.sticky[key] = e
	c.Broadcast(e)
}

func (c *caught) DropSticky(key string) { delete(c.sticky, key) }

func (c *caught) BroadcastToApps(e protocol.Event) bool {
	if c.appHere {
		c.toApps = append(c.toApps, e)
	}
	return c.appHere
}

// The coordinator's events reach the clients as protocol.md's mail and sync broadcasts: ids as
// opaque wire text, counts and states, never content; the sync state is kept for clients that
// subscribe later until the account goes.
func TestMailEventsAreBroadcast(t *testing.T) {
	b := &caught{}
	e := mailEvents{to: b}
	e.Mail("a1", 7, []model.MessageID{91}, []model.MessageID{12, 13}, nil, []model.MessageID{12, 91}, 4)
	e.Sync("a1", "offline", 2, time.Time{})
	if len(b.events) != 2 {
		t.Fatalf("%d broadcasts", len(b.events))
	}
	var mail map[string]any
	if b.events[0].Type != protocol.TypeMail || json.Unmarshal(b.events[0].Payload, &mail) != nil {
		t.Fatalf("mail %+v", b.events[0])
	}
	wantMail := map[string]any{"account": "a1", "folder": "f7", "added": []any{"m91"}, "changed": []any{"m12", "m13"},
		"removed": []any{}, "threads": []any{"t12", "t91"}, "unread": float64(4)}
	if !reflect.DeepEqual(mail, wantMail) {
		t.Errorf("mail %v, want %v", mail, wantMail)
	}
	var sync map[string]any
	if b.events[1].Type != protocol.TypeSync || json.Unmarshal(b.events[1].Payload, &sync) != nil {
		t.Fatalf("sync %+v", b.events[1])
	}
	wantSync := map[string]any{"account": "a1", "state": "offline", "pending": float64(2)}
	if !reflect.DeepEqual(sync, wantSync) {
		t.Errorf("sync %v, want %v", sync, wantSync)
	}
	if _, kept := b.sticky["a1"]; !kept {
		t.Error("the sync state is not kept for later subscribers")
	}
	e.Gone("a1")
	if _, kept := b.sticky["a1"]; kept {
		t.Error("a removed account's sync state is still kept")
	}
}

// What changed in an account's folders reaches the clients as protocol.md's folders broadcast:
// Mail brought into a folder is told to push, with its folder and how much came; a change that
// brought none is not.
func TestMailAddedIsToldToPush(t *testing.T) {
	type told struct {
		account model.AccountID
		folder  model.FolderID
		added   int
	}
	var got []told
	e := mailEvents{mailAdded: func(a model.AccountID, f model.FolderID, n int) { got = append(got, told{a, f, n}) }}
	e.Mail("a1", 7, []model.MessageID{91, 92}, nil, nil, nil, 4)
	e.Mail("a1", 7, nil, []model.MessageID{12}, nil, nil, 4)
	if !reflect.DeepEqual(got, []told{{"a1", 7, 2}}) {
		t.Fatalf("told %+v", got)
	}
}

// folder ids, never names.
func TestFoldersAreBroadcast(t *testing.T) {
	b := &caught{}
	e := mailEvents{to: b}
	e.Folders("a1", []model.FolderID{9}, []model.FolderID{4}, nil)
	if len(b.events) != 1 || b.events[0].Type != protocol.TypeFolders {
		t.Fatalf("broadcasts %+v", b.events)
	}
	var got map[string]any
	if err := json.Unmarshal(b.events[0].Payload, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"account": "a1", "added": []any{"f9"}, "changed": []any{"f4"}, "removed": []any{}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("folders %v, want %v", got, want)
	}
	if !protocol.IsBroadcast(b.events[0]) {
		t.Error("folders is no broadcast")
	}
}

// The sync broadcast says when the account's last sync ended, in RFC 3339, and leaves it out
// before the first.
func TestSyncBroadcastCarriesSyncedAt(t *testing.T) {
	b := &caught{}
	e := mailEvents{to: b}
	e.Sync("a1", "syncing", 0, time.Time{})
	e.Sync("a1", "synced", 0, time.Date(2026, 12, 1, 7, 14, 2, 0, time.UTC))
	var first, second map[string]any
	if len(b.events) != 2 || json.Unmarshal(b.events[0].Payload, &first) != nil || json.Unmarshal(b.events[1].Payload, &second) != nil {
		t.Fatalf("broadcasts %+v", b.events)
	}
	if _, ok := first["synced_at"]; ok {
		t.Errorf("synced_at before the first sync: %v", first)
	}
	if second["synced_at"] != "2026-12-01T07:14:02Z" {
		t.Errorf("synced_at %v", second["synced_at"])
	}
}

// Work in a part of an account rather than one folder is broadcast with that part as its area.
func TestActivityBroadcastCarriesTheArea(t *testing.T) {
	b := &caught{}
	e := &mailEvents{to: b}
	board := activity.New(time.Now, e.Activity, nil)
	board.StartIn("a1", activity.KindSync, activity.AreaContacts)
	var a1 map[string]any
	if ev, ok := b.sticky["activity:a1"]; !ok || json.Unmarshal(ev.Payload, &a1) != nil {
		t.Fatalf("a1's activity kept %+v", b.sticky)
	}
	want := map[string]any{"account": "a1", "work": []any{map[string]any{"kind": "sync", "area": "contacts"}}}
	if !reflect.DeepEqual(a1, want) {
		t.Errorf("a1 %v, want %v", a1, want)
	}
}

// Each account's work is broadcast as protocol.md's activity, and the last one per account is
// kept for clients that subscribe later, apart from its sync state; a removed account's goes.
func TestActivityBroadcastIsStickyPerAccount(t *testing.T) {
	b := &caught{}
	e := &mailEvents{to: b}
	clock := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
	board := activity.New(func() time.Time { return clock }, e.Activity, nil)
	e.Sync("a1", "synced", 0, time.Time{})
	ahead := board.Start("a1", activity.KindFetchAhead, 7)
	clock = clock.Add(time.Second)
	ahead.Progress(340, 3258)
	search := board.Start("a2", activity.KindSearch, 0)
	search.Wait(activity.WaitServer)

	if _, ok := b.sticky["a1"]; !ok {
		t.Error("the sync state was replaced by the activity")
	}
	var a1, a2 map[string]any
	if ev, ok := b.sticky["activity:a1"]; !ok || ev.Type != protocol.TypeActivity || json.Unmarshal(ev.Payload, &a1) != nil {
		t.Fatalf("a1's activity kept %+v", b.sticky)
	}
	want1 := map[string]any{"account": "a1", "work": []any{map[string]any{"kind": "fetch_ahead", "folder": "f7", "done": float64(340), "total": float64(3258)}}}
	if !reflect.DeepEqual(a1, want1) {
		t.Errorf("a1 %v, want %v", a1, want1)
	}
	if ev, ok := b.sticky["activity:a2"]; !ok || json.Unmarshal(ev.Payload, &a2) != nil {
		t.Fatalf("a2's activity kept %+v", b.sticky)
	}
	want2 := map[string]any{"account": "a2", "work": []any{map[string]any{"kind": "search", "waiting": "server"}}}
	if !reflect.DeepEqual(a2, want2) {
		t.Errorf("a2 %v, want %v", a2, want2)
	}
	if !protocol.IsBroadcast(b.sticky["activity:a1"]) {
		t.Error("activity is no broadcast")
	}

	ahead.End("done", 340, 0)
	var rest map[string]any
	if json.Unmarshal(b.sticky["activity:a1"].Payload, &rest) != nil || !reflect.DeepEqual(rest["work"], []any{}) {
		t.Errorf("an account at rest %v", rest)
	}
	e.Gone("a1")
	if _, kept := b.sticky["activity:a1"]; kept {
		t.Error("a removed account's activity is still kept")
	}
}

// lockedCaught is caught safe to read while broadcasts arrive from a timer.
type lockedCaught struct {
	mu sync.Mutex
	caught
}

func (c *lockedCaught) Broadcast(e protocol.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.caught.Broadcast(e)
}

func (c *lockedCaught) BroadcastSticky(key string, e protocol.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.caught.BroadcastSticky(key, e)
}

func (c *lockedCaught) DropSticky(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.caught.DropSticky(key)
}

func (c *lockedCaught) BroadcastToApps(e protocol.Event) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.caught.BroadcastToApps(e)
}

// mailPayloads is every mail broadcast so far.
func (c *lockedCaught) mailPayloads() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []map[string]any
	for _, e := range c.events {
		var p map[string]any
		if e.Type == protocol.TypeMail && json.Unmarshal(e.Payload, &p) == nil {
			out = append(out, p)
		}
	}
	return out
}

// joins holds the joins a mailEvents started, for a test that ends them by hand.
type joins struct {
	mu  sync.Mutex
	all []*join
}

// join is one join started: its length, what it tells at its end, and whether it was stopped.
type join struct {
	d       time.Duration
	tell    func()
	stopped bool
}

func (j *joins) start(d time.Duration, tell func()) func() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	one := &join{d: d, tell: tell}
	j.all = append(j.all, one)
	return func() bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		was := !one.stopped
		one.stopped = true
		return was
	}
}

// started is every join started so far.
func (j *joins) started() []*join {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]*join(nil), j.all...)
}

// What fetching ahead changes in a folder is told joined, at most once a joinAhead, so a fast pass
// does not flood the clients; the owner's own change is told at once.
func TestAheadMailBroadcastsJoinedPerFolder(t *testing.T) {
	b := &lockedCaught{}
	j := &joins{}
	e := &mailEvents{to: b, join: j.start}
	for i := range 20 {
		e.MailAhead("a1", 7, []model.MessageID{model.MessageID(100 + i)}, []model.MessageID{model.MessageID(100 + i)}, 3)
	}
	e.Mail("a1", 8, nil, []model.MessageID{5}, nil, []model.MessageID{5}, 1)
	if got := b.mailPayloads(); len(got) != 1 || got[0]["folder"] != "f8" {
		t.Fatalf("told before the joined change %v", got)
	}
	started := j.started()
	if len(started) != 1 || started[0].d != joinAhead {
		t.Fatalf("%d joins started for one folder's pass, want one of joinAhead", len(started))
	}
	started[0].tell()
	got := b.mailPayloads()
	if len(got) != 2 || got[1]["folder"] != "f7" {
		t.Fatalf("mail told %v", got)
	}
	if changed, _ := got[1]["changed"].([]any); len(changed) != 20 || got[1]["unread"] != float64(3) {
		t.Errorf("the joined change %v", got[1])
	}
	// Told, the join has nothing left: its end again tells nothing, and no other join waits.
	started[0].tell()
	if n := len(b.mailPayloads()); n != 2 || len(j.started()) != 1 {
		t.Errorf("%d mail broadcasts and %d joins, want 2 and 1", n, len(j.started()))
	}

	// An owner's change in the same folder tells what was gathered at once; what fetching ahead
	// changes after it is gathered for its own joinAhead, never cut short by the join of the change
	// told already, even one whose stop came too late.
	e.MailAhead("a1", 7, []model.MessageID{200}, []model.MessageID{200}, 3)
	e.Mail("a1", 7, nil, []model.MessageID{6}, nil, []model.MessageID{6}, 2)
	if n := len(b.mailPayloads()); n != 4 {
		t.Fatalf("%d mail broadcasts after the owner's change, want the gathered one and the owner's", n)
	}
	cut := j.started()[1]
	e.MailAhead("a1", 7, []model.MessageID{201}, []model.MessageID{201}, 2)
	e.MailAhead("a1", 7, []model.MessageID{202}, []model.MessageID{202}, 2)
	cut.tell()
	if n := len(b.mailPayloads()); n != 4 {
		t.Error("fetching ahead's change told before its join")
	}
	started = j.started()
	if len(started) != 3 {
		t.Fatalf("%d joins started, want one more for what came after the owner's change", len(started))
	}
	started[2].tell()
	got = b.mailPayloads()
	if changed, _ := got[len(got)-1]["changed"].([]any); len(got) != 5 || len(changed) != 2 {
		t.Errorf("after the owner's change, fetching ahead's told %v, want one broadcast of both", got[4:])
	}
}

// A fault is told to the apps alone, and the fault service is told whether one received it, so
// that a fault no app received is held and not silenced for the hour.
func TestFaultGoesToTheApps(t *testing.T) {
	b := &caught{}
	e := &mailEvents{}
	if e.Fault("a.b", "x") {
		t.Fatal("received with no server")
	}
	e.to = b
	if e.Fault("a.b", "x") || len(b.events) != 0 {
		t.Fatalf("received with no app connected: %+v", b.events)
	}
	b.appHere = true
	if !e.Fault("a.b", "x") || len(b.toApps) != 1 || b.toApps[0].Type != protocol.TypeFault || len(b.events) != 0 {
		t.Fatalf("an app is told, and nobody else: %+v %+v", b.toApps, b.events)
	}
}
