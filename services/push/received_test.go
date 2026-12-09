// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// fakeRefresh stands in for the one-shot refresh: it stores the mail that arrived at the server
// in the account's Inbox, or answers a failure, or stops answering.
type fakeRefresh struct {
	mu     sync.Mutex
	store  *store.Store
	inbox  map[model.AccountID]model.FolderID
	arrive []model.MessageRow
	calls  []model.AccountID
	answer mail.AccountRefresh
	err    error
	// hang, when not nil, holds the refresh until it is closed, whatever its context says.
	hang chan struct{}
	// ended counts the refreshes that returned.
	ended int
}

func (f *fakeRefresh) RefreshInbox(ctx context.Context, account model.AccountID, _ time.Time) (mail.AccountRefresh, error) {
	f.mu.Lock()
	f.calls = append(f.calls, account)
	arrive, answer, err, hang := f.arrive, f.answer, f.err, f.hang
	f.arrive = nil
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.ended++
		f.mu.Unlock()
	}()
	if len(arrive) > 0 {
		if _, err := f.store.UpsertMessages(ctx, f.inbox[account], arrive); err != nil {
			return mail.AccountRefresh{}, err
		}
	}
	if hang != nil {
		<-hang
	}
	return answer, err
}

func (f *fakeRefresh) deliver(rows ...model.MessageRow) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.arrive = append(f.arrive, rows...)
}

func (f *fakeRefresh) set(fn func(*fakeRefresh)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeRefresh) returned() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ended
}

func (f *fakeRefresh) called() []model.AccountID {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]model.AccountID(nil), f.calls...)
}

// pushedRig is a rig with push on for its account, whose Inbox the refresh fills, and the payload
// a push for it carries.
func pushedRig(t *testing.T) (*rig, *fakeRefresh, *mailServer, []byte) {
	t.Helper()
	g, server := jmapRig(t)
	refresh := &fakeRefresh{store: g.store, inbox: map[model.AccountID]model.FolderID{}}
	g.refresh = refresh
	g.service = g.relaunched()
	g.must(g.store.ReplaceFolders(ctx, g.account.ID,
		[]model.Folder{{Account: g.account.ID, Path: "INBOX", Name: "Inbox", Kind: model.FolderInbox, UIDValidity: 1}}))
	folders, err := g.store.Folders(ctx, g.account.ID)
	g.must(err)
	refresh.inbox[g.account.ID] = folders[0].ID
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	return g, refresh, server, apnsPayload(g.registration(g.account.ID).Subscription)
}

// apnsPayload is the relay's APNs payload for a subscription.
func apnsPayload(subscription string) []byte {
	b, _ := json.Marshal(map[string]any{"aps": map[string]any{"alert": map[string]string{"loc-key": "push.newMail"},
		"mutable-content": 1, "sound": "default"}, "s": subscription})
	return b
}

// mailAt is an unread Inbox message dated at the rig's now.
func (g *rig) mailAt(uid uint32, subject string) model.MessageRow {
	return model.MessageRow{UID: uid, Thread: model.ThreadID(subject), From: model.Address{Name: "Bo", Email: "bo@example.org"},
		To: []model.Address{{Email: "anna@example.org"}}, Subject: subject, Date: g.clock.Now(), InboxClass: model.InboxFocused}
}

func subjects(rows []model.MessageRow) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Subject)
	}
	return out
}

// A push refreshes its account, and the new mail is claimed once.
func TestReceivedFetchesAndAnswersNotices(t *testing.T) {
	g, refresh, _, payload := pushedRig(t)
	refresh.deliver(g.mailAt(1, "new one"))
	got := g.service.Received(ctx, payload, 5*time.Second)
	if !got.Known || got.Account != g.account.ID || got.Why != WhyFound || strings.Join(subjects(got.Mail), ",") != "new one" {
		t.Fatalf("received %+v", got)
	}
	if calls := refresh.called(); len(calls) != 1 || calls[0] != g.account.ID {
		t.Fatalf("refreshed %v", calls)
	}
	again := g.service.Received(ctx, payload, 5*time.Second)
	if !again.Known || again.Why != WhyNothingNew || len(again.Mail) != 0 {
		t.Fatalf("a second push %+v", again)
	}
}

// A push whose subscription no account has (removed, or from before the upgrade) answers
// unknown and fetches nothing, as does a payload that is no push of ours.
func TestReceivedUnknownSubscription(t *testing.T) {
	g, refresh, _, _ := pushedRig(t)
	refresh.deliver(g.mailAt(1, "waiting"))
	for _, payload := range [][]byte{apnsPayload("sub-unknown"), nil, []byte("not json"), []byte(`{"s":""}`), []byte(`{"s":42}`),
		apnsPayload(strings.Repeat("x", 200)), []byte(`[]`)} {
		got := g.service.Received(ctx, payload, 5*time.Second)
		if got.Known || got.Why != WhyUnknownSubscription || got.Account != "" || len(got.Mail) != 0 {
			t.Fatalf("%q: %+v", payload, got)
		}
	}
	if calls := refresh.called(); len(calls) != 0 {
		t.Fatalf("refreshed %v", calls)
	}
}

// A server that stops answering is given up on at the budget; the mark stays below the mail
// that was not fetched in time, so the next push announces it.
func TestReceivedBudgetCutsShort(t *testing.T) {
	g, refresh, _, payload := pushedRig(t)
	hang := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-hang:
		default:
			close(hang)
		}
	})
	refresh.set(func(f *fakeRefresh) { f.hang = hang })
	refresh.deliver(g.mailAt(1, "slow"))
	// The refresh never answers: the answer comes at the budget all the same.
	var got Received
	wait.Returns(t, "the answer at the budget", func() { got = g.service.Received(ctx, payload, 300*time.Millisecond) })
	if !got.Known || got.Why != WhyOutOfTime || len(got.Mail) != 0 {
		t.Fatalf("received %+v", got)
	}
	close(hang)
	refresh.set(func(f *fakeRefresh) { f.hang = nil })
	if got := g.service.Received(ctx, payload, wait.Limit); got.Why != WhyFound || strings.Join(subjects(got.Mail), ",") != "slow" {
		t.Fatalf("the next push %+v", got)
	}
	// A refresh the deadline cut short says so the same way.
	refresh.set(func(f *fakeRefresh) { f.answer = mail.AccountRefresh{Incomplete: true} })
	refresh.deliver(g.mailAt(2, "cut"))
	if got := g.service.Received(ctx, payload, wait.Limit); got.Why != WhyOutOfTime || len(got.Mail) != 0 {
		t.Fatalf("cut short %+v", got)
	}
}

// A refresh the budget left behind is waited for by Close: the engine closes the store after it,
// and the refresh writes the mail it fetched there.
func TestCloseWaitsForARefreshLeftBehind(t *testing.T) {
	g, refresh, _, payload := pushedRig(t)
	hang := make(chan struct{})
	refresh.set(func(f *fakeRefresh) { f.hang = hang })
	if got := g.service.Received(ctx, payload, 100*time.Millisecond); got.Why != WhyOutOfTime {
		t.Fatalf("received %+v", got)
	}
	closed := make(chan struct{})
	go func() {
		g.service.Close()
		close(closed)
	}()
	go func() {
		defer close(hang)
		wait.Until(t, "Close to begin closing", func() bool {
			g.service.mu.Lock()
			defer g.service.mu.Unlock()
			return g.service.closing
		})
	}()
	wait.Recv(t, "Close's end", closed)
	if refresh.returned() != 1 {
		t.Fatal("Close returned while the refresh still ran")
	}
}

// A push that comes after Close fetches nothing: the store the refresh would write to is closing.
func TestAClosedServiceStartsNoRefresh(t *testing.T) {
	g, refresh, _, payload := pushedRig(t)
	g.service.Close()
	if got := g.service.Received(ctx, payload, wait.Limit); got.Why != WhyOutOfTime || len(got.Mail) != 0 {
		t.Fatalf("received %+v", got)
	}
	if calls := refresh.called(); len(calls) != 0 {
		t.Fatalf("refreshed %v after the close", calls)
	}
}

// A refresh that failed says whether signing in or the server failed, and claims nothing.
func TestReceivedFailureSaysWhy(t *testing.T) {
	g, refresh, _, payload := pushedRig(t)
	codes := map[string]Why{"imap.authentication_failed": WhySignInFailed, "graph.unauthorized": WhySignInFailed,
		"imap.net.timeout": WhySignInFailed, "no_password": WhySignInFailed, "needs_sign_in": WhySignInFailed,
		"secrets": WhySignInFailed, "imap.no": WhyServerFailed, "store": WhyServerFailed}
	for code, want := range codes {
		refresh.set(func(f *fakeRefresh) { f.answer = mail.AccountRefresh{Failed: true, Code: code} })
		refresh.deliver(g.mailAt(uint32(len(refresh.called())+1), code))
		if got := g.service.Received(ctx, payload, 5*time.Second); got.Why != want || len(got.Mail) != 0 || !got.Known {
			t.Fatalf("%s: %+v", code, got)
		}
	}
	refresh.set(func(f *fakeRefresh) { f.answer = mail.AccountRefresh{} })
	if got := g.service.Received(ctx, payload, wait.Limit); got.Why != WhyFound || len(got.Mail) != len(codes) {
		t.Fatalf("after the failures %+v", got)
	}
}

// A running engine's sync keeps the Inbox itself: a push to it claims what is there.
func TestReceivedOnARunningEngineClaimsWhatIsThere(t *testing.T) {
	g, refresh, _, payload := pushedRig(t)
	refresh.set(func(f *fakeRefresh) { f.err = mail.ErrRunning })
	refresh.deliver(g.mailAt(1, "synced"))
	if got := g.service.Received(ctx, payload, wait.Limit); got.Why != WhyFound || len(got.Mail) != 1 {
		t.Fatalf("received %+v", got)
	}
}

// A push renews its subscription's server side when that is due, as the extension did (beside
// the answer, within the budget).
func TestReceivedRenewsTheSubscriptionWhenDue(t *testing.T) {
	g, _, server, payload := pushedRig(t)
	reg := g.registration(g.account.ID)
	g.clock.advance(time.Hour)
	g.service.Received(ctx, payload, 5*time.Second)
	want := g.clock.Now().Add(Lifetime)
	wait.Until(t, "expires", func() bool { return server.subscriptions()[reg.Handle].expires.Equal(want) })
}

// A renewal due as the push comes runs beside the answer and never holds it back: a slow mail
// server delays no notice.
func TestReceivedAnswersWithoutWaitingForTheRenewal(t *testing.T) {
	g, refresh, server, payload := pushedRig(t)
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	server.mu.Lock()
	server.renewHold = hold
	server.mu.Unlock()
	refresh.deliver(g.mailAt(1, "new one"))
	// The renewal is held for good, its budget past the wait's: the answer comes all the same.
	var got Received
	wait.Returns(t, "the answer while the renewal is held", func() { got = g.service.Received(ctx, payload, 2*wait.Limit) })
	if got.Why != WhyFound || len(got.Mail) != 1 {
		t.Fatalf("received %+v", got)
	}
}

// A push that comes as the engine closes starts no renewal: the store it would write to is closing.
func TestAClosedServiceStartsNoRenewal(t *testing.T) {
	g, _, server, payload := pushedRig(t)
	reg := g.registration(g.account.ID)
	before := server.subscriptions()[reg.Handle].expires
	g.clock.advance(time.Hour)
	g.service.Close()
	g.service.Received(ctx, payload, 5*time.Second)
	g.service.Close()
	if after := server.subscriptions()[reg.Handle].expires; !after.Equal(before) {
		t.Fatalf("renewed after the close: expires %v, was %v", after, before)
	}
}

// receivedPayloadRig sets up what FuzzReceivedPayload reads against, hands its seeds to add and
// gives back its check; TestReceivedPayloadSeeds runs the seeds as unit cases.
func receivedPayloadRig(f testing.TB, add func(payload []byte)) func(*testing.T, []byte) {
	db, err := store.Open(filepath.Join(f.TempDir(), "outwright.db"))
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = db.Close() })
	e := model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"}
	a := model.NewAccount(model.NewAccountID(), "anna@example.org", e, e)
	if err := db.SaveAccount(ctx, a); err != nil {
		f.Fatal(err)
	}
	if err := db.SavePushRegistration(ctx, store.PushRegistration{Subscription: "sub-1", PushURL: "https://push.example.org/v1/push/sub-1",
		Account: a, Method: KindJMAP, Handle: "ps1"}); err != nil {
		f.Fatal(err)
	}
	s := New(Config{Store: db, Secrets: &fake.Secrets{}, Refresh: &fakeRefresh{store: db}})
	f.Cleanup(s.Close)
	add(apnsPayload("sub-1"))
	add(apnsPayload("sub-2"))
	add([]byte(`{"s":"sub-1","s":"sub-2"}`))
	add([]byte(`{"s":"\u0000"}`))
	add([]byte{0xff, 0xfe})
	return func(t *testing.T, payload []byte) {
		got := s.Received(ctx, payload, time.Second)
		if got.Known != (got.Account == a.ID) || (!got.Known && got.Why != WhyUnknownSubscription) {
			t.Fatalf("%q: %+v", payload, got)
		}
	}
}

func TestReceivedPayloadSeeds(t *testing.T) {
	var cases []func()
	var check func(*testing.T, []byte)
	check = receivedPayloadRig(t, func(payload []byte) { cases = append(cases, func() { check(t, payload) }) })
	for _, c := range cases {
		c()
	}
}
