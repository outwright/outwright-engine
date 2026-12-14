// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"errors"
	"math"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// GraphCalendarSyncTests: an OAuth account signed in to a fake token endpoint, its calendars on a
// fake Graph and its mail on a fake IMAP server that takes its token.

// graphNow is 2026-03-01 12:00 UTC: the window runs from 2025-03-01 to 2028-03-01.
var graphNow = time.Unix(1_772_366_400, 0).UTC()

const graphProvider model.ProviderID = "example-oauth"

type graphTokenProvider struct{ tokens *accounts.Tokens }

func (p graphTokenProvider) ID() model.ProviderID         { return graphProvider }
func (p graphTokenProvider) Tokens() accounts.TokenSource { return p.tokens }

type graphHarness struct {
	t       *testing.T
	ctx     context.Context
	graph   *graphserver.Server
	oauth   *oauthserver.Server
	imap    *imapserver.Server
	store   *store.Store
	service *accounts.Service
	account model.Account
}

func withGraphCalendar(t *testing.T) *graphHarness {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "engine.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	o := oauthserver.Start(t, oauthserver.Config{})
	client := oauth.Client{Authorize: o.Authorize, Token: o.Token, ClientID: o.ClientID(), Redirect: "http://127.0.0.1:4711/",
		Scopes: []string{"offline_access"}}
	r := oauth.NewRequest()
	signIn, err := client.Exchange(context.Background(), o.IssueCode(oauth.Challenge(r.Verifier), client.Redirect), r.Verifier, client.Scopes)
	if err != nil {
		t.Fatal(err)
	}
	h := &graphHarness{t: t, ctx: context.Background(), graph: graphserver.Start(t), oauth: o, store: st,
		imap: imapserver.Start(t, imapserver.Options{})}
	h.imap.AddFolder("Drafts", `\Drafts`)
	h.imap.AcceptToken(signIn.Access.Reveal(), "")
	plain := string(lineconn.PlainLoopbackOnly)
	a := model.NewAccount(model.NewAccountID(), own, model.Endpoint{Host: h.imap.Host(), Port: h.imap.Port(), Security: plain},
		model.Endpoint{Host: "127.0.0.1", Port: 1, Security: plain})
	a.Auth, a.Provider, a.CalendarVia, a.ContactsVia = model.AuthOAuth, graphProvider, model.CalendarViaGraph, model.ContactsViaGraph
	h.account = a
	secrets := &fake.Secrets{}
	tokens := &accounts.Tokens{Secrets: secrets,
		Refresher: accounts.OAuthRefresher{Client: client, Scopes: func(accounts.Resource) []string { return client.Scopes }}}
	h.service = &accounts.Service{Store: st, Secrets: secrets, Providers: accounts.NewRegistry(accounts.Standard{}, graphTokenProvider{tokens: tokens})}
	h.must(st.SaveAccount(h.ctx, a))
	h.must(accounts.KeepSignIn(secrets, a, signIn))
	tokens.Hold(a.ID, accounts.ResourceMail, signIn)
	return h
}

func (h *graphHarness) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *graphHarness) syncerIn(a model.Account, zone *time.Location) *GraphSyncer {
	s := NewGraphSyncer(GraphConfig{Account: a, Store: h.store, Accounts: h.service, Base: h.graph.URL,
		Now: func() time.Time { return graphNow }, Zone: func() *time.Location { return zone }})
	h.t.Cleanup(s.Retire)
	return s
}

func (h *graphHarness) syncer() *GraphSyncer { return h.syncerIn(h.account, graphStockholm) }

type heldOccurrence struct {
	title string
	start time.Time
}

// held is every held occurrence in the window: title and start.
func (h *graphHarness) held() []heldOccurrence {
	h.t.Helper()
	all, err := h.store.Occurrences(h.ctx, graphNow.AddDate(0, 0, -400), graphNow.AddDate(0, 0, 800), nil)
	h.must(err)
	var out []heldOccurrence
	for _, o := range all {
		out = append(out, heldOccurrence{o.Occurrence.Details.Title, o.Occurrence.Start})
	}
	return out
}

func (h *graphHarness) titled(title string) []heldOccurrence {
	var out []heldOccurrence
	for _, o := range h.held() {
		if o.title == title {
			out = append(out, o)
		}
	}
	return out
}

// eventGets is how often Graph was asked for one whole event by id (not its change key alone).
func (h *graphHarness) eventGets(id string) int {
	n := 0
	for _, r := range h.graph.Requests() {
		if r.Method == "GET" && strings.HasPrefix(r.Path, "/v1.0/me/events/"+id+"?") && !strings.Contains(r.Path, "id,changeKey") &&
			!strings.Contains(r.Path, "id%2CchangeKey") {
			n++
		}
	}
	return n
}

func graphEvent(subject, start, end string, more map[string]any) []byte {
	return gJSON(with(map[string]any{"subject": subject, "start": gTime(start), "end": gTime(end),
		"originalStartTimeZone": "W. Europe Standard Time"}, more))
}

// graphWeekly is Mondays at 08:00 UTC from 2026-03-02, four times.
func graphWeekly() map[string]any {
	return map[string]any{"recurrence": map[string]any{
		"pattern": map[string]any{"type": "weekly", "interval": 1, "daysOfWeek": []any{"monday"}, "firstDayOfWeek": "monday"},
		"range":   map[string]any{"type": "numbered", "startDate": "2026-03-02", "numberOfOccurrences": 4},
	}}
}

func graphUTC(text string) time.Time {
	t, err := time.Parse(time.RFC3339, text)
	if err != nil {
		panic(err)
	}
	return t
}

func TestGraphCalendarsArriveWithColourDefaultFirstAndReadOnly(t *testing.T) {
	h := withGraphCalendar(t)
	h.graph.AddCalendar(graphserver.Calendar{Name: "Holidays", ReadOnly: true})
	main := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar", Color: "#2f6fdb", Default: true})
	h.must(h.syncer().Sync(h.ctx))
	cals, err := h.store.Calendars(h.ctx, h.account.ID)
	h.must(err)
	if len(cals) != 2 || cals[0].Name != "Calendar" || cals[1].Name != "Holidays" {
		t.Fatalf("calendars %+v", cals)
	}
	if cals[0].Href != "me/calendars/"+main || cals[0].Color != 0x2F6FDB || cals[0].IsReadOnly || !cals[1].IsReadOnly {
		t.Errorf("calendars %+v", cals)
	}
}

func TestGraphSingleAndSeriesInTheWindowAreStored(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	h.graph.PutEvent(graphEvent("Lunch", "2026-03-04T11:00:00", "2026-03-04T12:00:00", nil), home)
	h.graph.PutEvent(graphEvent("Long ago", "2020-03-04T11:00:00", "2020-03-04T12:00:00", nil), home)
	h.graph.PutEvent(graphEvent("Standup", "2026-03-02T08:00:00", "2026-03-02T08:15:00", graphWeekly()), home)
	h.must(h.syncer().Sync(h.ctx))
	lunch := h.titled("Lunch")
	if len(h.titled("Standup")) != 4 || len(lunch) != 1 || !lunch[0].start.Equal(graphUTC("2026-03-04T11:00:00Z")) || len(h.titled("Long ago")) != 0 {
		t.Errorf("held %v", h.held())
	}
}

func TestUnchangedGraphVersionsAreNotFetchedAgain(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	lunch := h.graph.PutEvent(graphEvent("Lunch", "2026-03-04T11:00:00", "2026-03-04T12:00:00", nil), home)
	series := h.graph.PutEvent(graphEvent("Standup", "2026-03-02T08:00:00", "2026-03-02T08:15:00", graphWeekly()), home)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	h.must(s.Sync(h.ctx))
	if h.eventGets(lunch) != 1 || h.eventGets(series) != 1 {
		t.Fatalf("gets %d %d", h.eventGets(lunch), h.eventGets(series))
	}
	h.graph.EditEvent(lunch, "subject", "Dinner")
	h.must(s.Sync(h.ctx))
	if h.eventGets(lunch) != 2 || h.eventGets(series) != 1 || len(h.titled("Dinner")) != 1 {
		t.Errorf("gets %d %d", h.eventGets(lunch), h.eventGets(series))
	}
}

// The series' change keys are asked for side by side, never more than Graph's four at once.
func TestGraphSeriesKeysAreAskedForSideBySide(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	for i := range 8 {
		h.graph.PutEvent(graphEvent("Series "+string(rune('a'+i)), "2026-03-02T08:00:00", "2026-03-02T08:15:00", graphWeekly()), home)
	}
	// Every series' key is held at the server's door, and let in one at a time only once the
	// syncer has as many out as it ever may: a ninth asked beside them is seen at once.
	gate := &heldKeys{next: graph.NewHTTPClient(lineconn.Options{}).Transport, in: make(chan chan struct{}, 8)}
	s := NewGraphSyncer(GraphConfig{Account: h.account, Store: h.store, Accounts: h.service, Base: h.graph.URL,
		HTTP: &http.Client{Transport: gate}, Now: func() time.Time { return graphNow }, Zone: func() *time.Location { return graphStockholm }})
	t.Cleanup(s.Retire)
	synced := make(chan error, 1)
	go func() { synced <- s.Sync(h.ctx) }()
	var waiting []chan struct{}
	for left := 8; left > 0; left-- {
		wait.Until(t, "the series' keys asked side by side", func() bool { return gate.out() == min(4, left) })
		for len(waiting) < gate.out() {
			waiting = append(waiting, wait.Recv(t, "a key held", gate.in))
		}
		close(waiting[0])
		waiting = waiting[1:]
	}
	h.must(wait.Recv(t, "the sync's end", synced))
	if most := gate.most(); most < 2 || most > 4 {
		t.Errorf("%d at once", most)
	}
	if len(h.held()) != 32 {
		t.Errorf("%d held", len(h.held()))
	}
}

// heldKeys holds every request for a series' change key until the test lets it in, and counts
// how many are out at once.
type heldKeys struct {
	next http.RoundTripper
	in   chan chan struct{}

	mu            sync.Mutex
	held, mostOut int
}

func (g *heldKeys) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Query().Get("$select") != "id,changeKey" {
		return g.next.RoundTrip(r)
	}
	letIn := make(chan struct{})
	g.mu.Lock()
	g.held++
	g.mostOut = max(g.mostOut, g.held)
	g.mu.Unlock()
	g.in <- letIn
	select {
	case <-letIn:
	case <-r.Context().Done():
	}
	g.mu.Lock()
	g.held--
	g.mu.Unlock()
	return g.next.RoundTrip(r)
}

func (g *heldKeys) out() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.held
}

func (g *heldKeys) most() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.mostOut
}

func TestACancelledGraphOccurrenceRefetchesTheSeries(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	series := h.graph.PutEvent(graphEvent("Standup", "2026-03-02T08:00:00", "2026-03-02T08:15:00", graphWeekly()), home)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	h.graph.CancelOccurrence(series, "2026-03-09")
	h.must(s.Sync(h.ctx))
	held := h.held()
	for _, o := range held {
		if o.start.Equal(graphUTC("2026-03-09T08:00:00Z")) {
			t.Error("the cancelled one is held")
		}
	}
	if len(held) != 3 {
		t.Errorf("%d held", len(held))
	}
}

// Only the window is listed: never every event the calendar has held.
func TestTheGraphCalendarsWholeHistoryIsNotListed(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	h.graph.PutEvent(graphEvent("Standup", "2026-03-02T08:00:00", "2026-03-02T08:15:00", graphWeekly()), home)
	h.must(h.syncer().Sync(h.ctx))
	for _, r := range h.graph.Requests() {
		if strings.Contains(r.Path, "calendars/"+home+"/events") {
			t.Errorf("listed: %s", r.Path)
		}
	}
	if len(h.held()) != 4 {
		t.Errorf("%d held", len(h.held()))
	}
}

func TestAMovedGraphExceptionRefetchesTheSeries(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	series := h.graph.PutEvent(graphEvent("Standup", "2026-03-02T08:00:00", "2026-03-02T08:15:00", graphWeekly()), home)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	h.graph.AddException(series, graphUTC("2026-03-16T08:00:00Z"), gJSON(map[string]any{"subject": "Standup, later",
		"start": gTime("2026-03-16T10:00:00"), "end": gTime("2026-03-16T10:15:00")}))
	h.must(s.Sync(h.ctx))
	later := h.titled("Standup, later")
	if len(h.held()) != 4 || len(later) != 1 || !later[0].start.Equal(graphUTC("2026-03-16T10:00:00Z")) {
		t.Errorf("held %v", h.held())
	}
}

func TestAnEventGoneFromTheGraphViewIsRemoved(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	lunch := h.graph.PutEvent(graphEvent("Lunch", "2026-03-04T11:00:00", "2026-03-04T12:00:00", nil), home)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	h.graph.RemoveEvent(lunch)
	h.must(s.Sync(h.ctx))
	if len(h.held()) != 0 {
		t.Errorf("held %v", h.held())
	}
}

func TestAGraphEventWithAnUnsentChangeIsKept(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	lunch := h.graph.PutEvent(graphEvent("Lunch", "2026-03-04T11:00:00", "2026-03-04T12:00:00", nil), home)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	e := h.heldEvent("Lunch")
	edited := e.Occurrence.Details
	edited.Title = "Mine"
	h.must(h.store.UpdateEvent(h.ctx, e.ID, edited, nil, model.EditScope{}))
	h.graph.RemoveEvent(lunch)
	_ = s.Sync(h.ctx)
	if len(h.titled("Mine")) != 1 {
		t.Errorf("held %v", h.held())
	}
}

func TestAnUnreadableGraphEventIsRefusedOnce(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	odd := h.graph.PutEvent(graphEvent("Odd", "2026-03-02T08:00:00", "2026-03-02T09:00:00", map[string]any{"recurrence": map[string]any{
		"pattern": map[string]any{"type": "lunar", "interval": 1},
		"range":   map[string]any{"type": "numbered", "startDate": "2026-03-02", "numberOfOccurrences": 3}}}), home)
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	h.must(s.Sync(h.ctx))
	if len(h.held()) != 0 || h.eventGets(odd) != 1 {
		t.Errorf("held %v, %d gets", h.held(), h.eventGets(odd))
	}
}

func TestASecondGraph401OnTheCalendarNeedsSignIn(t *testing.T) {
	h := withGraphCalendar(t)
	h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	h.graph.SetAcceptedTokens([]string{})
	if err := h.syncer().Sync(h.ctx); !errors.Is(err, &SyncError{Kind: KindNeedsSignIn}) {
		t.Fatalf("err = %v", err)
	}
}

func TestAGraph429StopsTheRun(t *testing.T) {
	h := withGraphCalendar(t)
	h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	for range lasting(429) {
		h.graph.FailNext(429)
	}
	var se *SyncError
	if err := h.syncer().Sync(h.ctx); !errors.As(err, &se) || se.Code() != "graph.throttled" {
		t.Fatalf("err = %v", err)
	}
}

func TestAGraphCalendarSyncerLeavesAnAccountNotOverGraphAlone(t *testing.T) {
	h := withGraphCalendar(t)
	plain := h.account
	plain.Auth, plain.CalendarVia, plain.ContactsVia = model.AuthPassword, model.CalendarViaCalDAV, model.ContactsViaCardDAV
	h.must(h.syncerIn(plain, graphStockholm).Sync(h.ctx))
	if n := len(h.graph.Requests()); n != 0 {
		t.Errorf("%d requests", n)
	}
}

// MARK: GraphInvitationTests: Exchange puts an invitation in the calendar itself and answers
// through Graph: the mail's card shows the meeting the calendar holds, and nothing is added to
// the calendar from the mail.

const exchangeUID = "meeting1@example.org"

// exchangeID is the iCalUId Graph gives a meeting from outside Exchange: its GlobalObjectId, with
// the invitation's UID embedded after "vCal-Uid".
func exchangeID() string {
	return goid(nil, append(append([]byte("vCal-Uid"), 1, 0, 0, 0), append([]byte(exchangeUID), 0)...))
}

// exchangeCopy is Exchange's copy of the meeting in the account's calendar, as the invitee holds it.
func (h *graphHarness) exchangeCopy() []byte {
	return graphEvent("Review", "2026-03-04T13:00:00", "2026-03-04T14:00:00", map[string]any{
		"isOrganizer": false, "iCalUId": exchangeID(),
		"organizer":      map[string]any{"emailAddress": map[string]any{"address": "boss@example.org", "name": "Boss"}},
		"attendees":      []any{map[string]any{"emailAddress": map[string]any{"address": h.account.Email}, "type": "required"}},
		"responseStatus": map[string]any{"response": "notResponded"},
	})
}

// invitationMail is an iMIP mail from boss@example.org inviting the account to the meeting.
func (h *graphHarness) invitationMail() []byte {
	ics := icsText([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:REQUEST", "BEGIN:VEVENT",
		"UID:" + exchangeUID, "DTSTAMP:20260301T080000Z", "SEQUENCE:0", "DTSTART:20260304T130000Z", "DTEND:20260304T140000Z",
		"SUMMARY:Review", "ORGANIZER;CN=Boss:mailto:boss@example.org",
		"ATTENDEE;PARTSTAT=NEEDS-ACTION;RSVP=TRUE:mailto:" + h.account.Email, "END:VEVENT", "END:VCALENDAR"})
	return iMIPMail(ics, "REQUEST", "boss@example.org", "Invitation: Review", "Thu, 05 Nov 2026 10:00:00 +0000")
}

// intake is the CalDAV syncer's invitation intake for the account (it reads Graph accounts too).
func (h *graphHarness) intake() *Syncer {
	s := NewSyncer(Config{Account: h.account, Store: h.store, Accounts: h.service,
		Now: func() time.Time { return graphNow }, Zone: func() *time.Location { return graphStockholm }})
	h.t.Cleanup(s.Retire)
	return s
}

// receive delivers the mail to the Inbox, brings it in, fetches its body and hands it to the
// intake: the row.
func (h *graphHarness) receive(data []byte) model.MessageRow {
	h.t.Helper()
	row, _ := h.receiveTaken(data)
	return row
}

// receiveTaken is receive, and whether the intake says the server's calendars are ahead for it.
func (h *graphHarness) receiveTaken(data []byte) (model.MessageRow, bool) {
	h.t.Helper()
	h.imap.Deliver(data, "INBOX")
	m := mail.NewSyncer(mail.Config{Account: h.account, Store: h.store, Accounts: h.service, Now: func() time.Time { return graphNow }})
	h.t.Cleanup(m.Retire)
	h.must(m.SyncFolders(h.ctx))
	folders, err := h.store.Folders(h.ctx, h.account.ID)
	h.must(err)
	var inbox model.Folder
	for _, f := range folders {
		if f.Path == "INBOX" {
			inbox = f
		}
	}
	h.must(m.SyncFolder(h.ctx, inbox.ID))
	index, err := h.store.FolderIndexRange(h.ctx, inbox.ID, 1, math.MaxUint32, math.MaxInt)
	h.must(err)
	var top uint32
	for uid := range index {
		top = max(top, uid)
	}
	row, err := h.store.Message(h.ctx, index[top])
	h.must(err)
	h.must(m.FetchBody(h.ctx, row.ID))
	behind, err := h.intake().TakeInvitations(h.ctx, []model.MessageID{row.ID})
	h.must(err)
	return row, behind
}

func (h *graphHarness) pendingChanges() int {
	h.t.Helper()
	n, err := h.store.PendingEventChangeCount(h.ctx, h.account.ID)
	h.must(err)
	return n
}

func (h *graphHarness) invitationOf(row model.MessageRow) (model.InvitationState, bool) {
	h.t.Helper()
	state, ok, err := h.store.Invitation(h.ctx, row.ID)
	h.must(err)
	return state, ok
}

func (h *graphHarness) recorded(row model.MessageRow) bool {
	h.t.Helper()
	ok, err := h.store.IsInvitationRecorded(h.ctx, row.ID)
	h.must(err)
	return ok
}

func TestAnInvitationMailShowsTheMeetingExchangeHolds(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	h.graph.PutEvent(h.exchangeCopy(), home)
	h.must(h.syncer().Sync(h.ctx))
	row := h.receive(h.invitationMail())
	state, ok := h.invitationOf(row)
	if !ok || !state.WasApplied || state.Event == nil || state.Event.ID != h.heldEvent("Review").ID {
		t.Fatalf("state %+v", state)
	}
	if h.pendingChanges() != 0 || len(h.held()) != 1 {
		t.Errorf("%d pending, %d held", h.pendingChanges(), len(h.held()))
	}
}

func TestAnInvitationBeforeExchangesCopyWaitsForTheCalendar(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	row := h.receive(h.invitationMail())
	if h.recorded(row) || h.pendingChanges() != 0 {
		t.Fatal("recorded before Exchange held it")
	}
	h.graph.PutEvent(h.exchangeCopy(), home)
	h.must(s.Sync(h.ctx))
	h.must(h.intake().RetakeInvitations(h.ctx, 0, true))
	state, ok := h.invitationOf(row)
	if !h.recorded(row) || !ok || !state.WasApplied || state.Event == nil || state.Event.ID != h.heldEvent("Review").ID || len(h.held()) != 1 {
		t.Errorf("state %+v, %d held", state, len(h.held()))
	}
}

// An invitation read before Exchange's copy has come down says it waits for the calendar, so the
// owner and an agent learn why it cannot be answered yet; once the copy is in, it no longer waits.
func TestAnInvitationWaitingForExchangesCopySaysSo(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	row := h.receive(h.invitationMail())
	if state, ok := h.invitationOf(row); !ok || !state.WaitsForCalendar || state.Event != nil {
		t.Fatalf("before Exchange's copy: %+v, %v", state, ok)
	}
	h.graph.PutEvent(h.exchangeCopy(), home)
	h.must(s.Sync(h.ctx))
	h.must(h.intake().RetakeInvitations(h.ctx, 0, true))
	if state, ok := h.invitationOf(row); !ok || state.WaitsForCalendar || state.Event == nil {
		t.Errorf("after Exchange's copy: %+v, %v", state, ok)
	}
}

// An invitation before Exchange's copy has come down says the calendars are behind, so they are
// synced for it at once rather than at their next turn; taken again after that sync, it does not.
func TestAnInvitationWaitingForExchangesCopySaysTheCalendarsAreBehind(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	if _, behind := h.receiveTaken(h.invitationMail()); !behind {
		t.Fatal("not behind before Exchange's copy")
	}
	h.graph.PutEvent(h.exchangeCopy(), home)
	h.must(s.Sync(h.ctx))
	h.must(h.intake().RetakeInvitations(h.ctx, 0, true))
}

// A guest's answer by mail to the owner's own meeting on Graph is Exchange's to write in the
// organiser's copy: the calendars are behind for it. Not for a meeting the account does not hold.
func TestAGuestsAnswerToAGraphMeetingSaysTheCalendarsAreBehind(t *testing.T) {
	h := withGraphCalendar(t)
	home := h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	h.graph.PutEvent(graphEvent("Review", "2026-03-04T13:00:00", "2026-03-04T14:00:00", map[string]any{
		"isOrganizer": true, "iCalUId": "own-graph@example.org",
		"organizer": map[string]any{"emailAddress": map[string]any{"address": h.account.Email}},
		"attendees": []any{map[string]any{"emailAddress": map[string]any{"address": "bo@example.org"}, "type": "required",
			"status": map[string]any{"response": "none"}}},
	}), home)
	h.must(h.syncer().Sync(h.ctx))
	reply := func(uid string) []byte {
		ics := icsText([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//Example//EN", "METHOD:REPLY", "BEGIN:VEVENT",
			"UID:" + uid, "DTSTAMP:20260302T080000Z", "SEQUENCE:0", "DTSTART:20260304T130000Z", "DTEND:20260304T140000Z",
			"SUMMARY:Review", "ORGANIZER:mailto:" + h.account.Email, "ATTENDEE;PARTSTAT=ACCEPTED:mailto:bo@example.org",
			"END:VEVENT", "END:VCALENDAR"})
		return iMIPMail(ics, "REPLY", "bo@example.org", "Accepted: Review", "Thu, 05 Nov 2026 10:00:00 +0000")
	}
	if _, behind := h.receiveTaken(reply("unheld@example.org")); behind {
		t.Error("behind for a meeting not held")
	}
	if _, behind := h.receiveTaken(reply("own-graph@example.org")); !behind {
		t.Error("not behind for the owner's meeting")
	}
}

// A meeting Exchange still does not hold after a calendar sync never will: the mail waits no
// longer, so it is not read again on every sync.
func TestAnInvitationExchangeNeverHoldsWaitsOnce(t *testing.T) {
	h := withGraphCalendar(t)
	h.graph.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	s := h.syncer()
	h.must(s.Sync(h.ctx))
	row := h.receive(h.invitationMail())
	if h.recorded(row) {
		t.Fatal("recorded at once")
	}
	h.must(s.Sync(h.ctx))
	h.must(h.intake().RetakeInvitations(h.ctx, 0, true))
	state, ok := h.invitationOf(row)
	if !h.recorded(row) || (ok && state.WasApplied) || h.pendingChanges() != 0 {
		t.Errorf("state %+v", state)
	}
}
