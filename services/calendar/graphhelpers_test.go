// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
	shared  *GraphSyncer
	cal     model.CalendarID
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
	h.shared = h.syncer()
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

// heldEvent is the held event titled so (its first occurrence from now on, two months ahead).
func (h *graphHarness) heldEvent(title string) model.CalendarEvent {
	h.t.Helper()
	all, err := h.store.Occurrences(h.ctx, graphNow, graphNow.AddDate(0, 0, 60), nil)
	h.must(err)
	for _, o := range all {
		if o.Occurrence.Details.Title == title {
			return o
		}
	}
	h.t.Fatalf("no event %q in %v", title, h.held())
	return model.CalendarEvent{}
}

// occurrenceOn is the occurrence of the series titled so on the day starting at from.
func (h *graphHarness) occurrenceOn(title, from string) model.CalendarEvent {
	h.t.Helper()
	start := graphUTC(from)
	all, err := h.store.Occurrences(h.ctx, start, start.Add(24*time.Hour), nil)
	h.must(err)
	for _, o := range all {
		if o.Occurrence.Details.Title == title && o.Occurrence.RecurrenceID != nil {
			return o
		}
	}
	h.t.Fatalf("no occurrence of %q on %s", title, from)
	return model.CalendarEvent{}
}

func (h *graphHarness) calendarID() model.CalendarID { return h.cal }

func (h *graphHarness) requestsOf(method string) []graphserver.Request {
	var out []graphserver.Request
	for _, r := range h.graph.Requests() {
		if r.Method == method {
			out = append(out, r)
		}
	}
	return out
}

func (h *graphHarness) last(method string) graphserver.Request {
	h.t.Helper()
	all := h.requestsOf(method)
	if len(all) == 0 {
		h.t.Fatalf("no %s", method)
	}
	return all[len(all)-1]
}

func object(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	return m
}

func (h *graphHarness) serverEvent(id string) map[string]any {
	h.t.Helper()
	data, ok := h.graph.EventJSON(id)
	if !ok {
		h.t.Fatalf("no event %s", id)
	}
	return object(h.t, data)
}

func (h *graphHarness) lunch(title string) []byte {
	return graphEvent(title, "2026-03-04T11:00:00", "2026-03-04T12:00:00", map[string]any{
		"body":      map[string]any{"contentType": "html", "content": "<b>At noon</b>"},
		"attendees": []any{map[string]any{"emailAddress": map[string]any{"address": "a@example.org"}, "type": "required"}}})
}

func (h *graphHarness) standup(title string) []byte {
	return graphEvent(title, "2026-03-02T08:00:00", "2026-03-02T08:15:00", graphWeekly())
}

// invitation is someone else's meeting the account is invited to, not yet answered (as the
// invitee's copy).
func (h *graphHarness) invitation(title string, more map[string]any) []byte {
	return graphEvent(title, "2026-03-04T13:00:00", "2026-03-04T14:00:00", with(map[string]any{
		"isOrganizer": false, "iCalUId": "uid-" + title,
		"organizer": map[string]any{"emailAddress": map[string]any{"address": "boss@example.org", "name": "Boss"}},
		"attendees": []any{map[string]any{"emailAddress": map[string]any{"address": h.account.Email}, "type": "required",
			"status": map[string]any{"response": "none"}}},
		"responseStatus": map[string]any{"response": "notResponded"},
		"isReminderOn":   true, "reminderMinutesBeforeStart": 15,
	}, more))
}

func newGraphEvent(title string) model.EventDetails {
	return model.EventDetails{Title: title, Start: stockholm(2026, 3, 5, 10), End: stockholm(2026, 3, 5, 11), Reminder: count(15)}
}

// begin is a calendar of its own on Graph with the events given, synced; later creates go to it.
func (h *graphHarness) begin(name string, events ...[]byte) []string {
	h.t.Helper()
	home := h.graph.AddCalendar(graphserver.Calendar{Name: name})
	var ids []string
	for _, e := range events {
		ids = append(ids, h.graph.PutEvent(e, home))
	}
	h.must(h.shared.Sync(h.ctx))
	cals, err := h.store.Calendars(h.ctx, h.account.ID)
	h.must(err)
	for _, c := range cals {
		if c.Name == name {
			h.cal = c.ID
		}
	}
	return ids
}

func (h *graphHarness) rename(e model.CalendarEvent, title string) {
	h.t.Helper()
	d := e.Occurrence.Details
	d.Title = title
	h.must(h.store.UpdateEvent(h.ctx, e.ID, d, nil, model.EditScope{}))
}

// change edits the held event's details as the owner does.
func (h *graphHarness) change(e model.CalendarEvent, edit func(*model.EventDetails)) {
	h.t.Helper()
	d := e.Occurrence.Details
	edit(&d)
	h.must(h.store.UpdateEvent(h.ctx, e.ID, d, nil, model.EditScope{}))
}

// startOn is the server event's start as Graph writes it.
func (h *graphHarness) startOn(id string) string {
	h.t.Helper()
	start, _ := h.serverEvent(id)["start"].(map[string]any)
	text, _ := start["dateTime"].(string)
	return text
}

// guestResponse is the answer Graph holds for the guest at address.
func (h *graphHarness) guestResponse(id, address string) string {
	h.t.Helper()
	attendees, _ := h.serverEvent(id)["attendees"].([]any)
	for _, a := range attendees {
		attendee, _ := a.(map[string]any)
		email, _ := attendee["emailAddress"].(map[string]any)
		if email["address"] == address {
			status, _ := attendee["status"].(map[string]any)
			text, _ := status["response"].(string)
			return text
		}
	}
	return ""
}

func movedToThree(d *model.EventDetails) {
	d.Start, d.End = stockholm(2026, 3, 4, 15), stockholm(2026, 3, 4, 16)
}

// seriesThenOccurrence renames the standup series and then retitles its second occurrence, as one
// change.
func (h *graphHarness) seriesThenOccurrence(title string) {
	h.t.Helper()
	first := h.heldEvent(title)
	series, _, err := h.store.Series(h.ctx, first.ID)
	h.must(err)
	d := first.Occurrence.Details
	d.Title = title + " daily"
	h.must(h.store.UpdateEvent(h.ctx, first.ID, d, series.Rule, model.EditScope{}))
	second := h.occurrenceOn(title+" daily", "2026-03-09T00:00:00Z")
	o := second.Occurrence.Details
	o.Title = title + " special"
	h.must(h.store.UpdateEvent(h.ctx, second.ID, o, nil, model.EditScope{Occurrence: second.Occurrence.RecurrenceID}))
}

var graphStockholm = mustZone("Europe/Stockholm")

func mustZone(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return loc
}

func gJSON(object map[string]any) []byte {
	b, err := json.Marshal(object)
	if err != nil {
		panic(err)
	}
	return b
}

func gTime(text string, zone ...string) map[string]any {
	z := "UTC"
	if len(zone) > 0 {
		z = zone[0]
	}
	return map[string]any{"dateTime": text, "timeZone": z}
}

func with(object map[string]any, changes map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range object {
		out[k] = v
	}
	for k, v := range changes {
		out[k] = v
	}
	return out
}

// gWeekly is ten Mondays at 08:00 UTC (09:00 in Stockholm) from 2026-03-02, unless changed.
func gWeekly(changes map[string]any, pattern, rng map[string]any) map[string]any {
	if pattern == nil {
		pattern = map[string]any{"type": "weekly", "interval": 1, "daysOfWeek": []any{"monday"}, "firstDayOfWeek": "monday"}
	}
	if rng == nil {
		rng = map[string]any{"type": "numbered", "startDate": "2026-03-02", "numberOfOccurrences": 10}
	}
	return with(map[string]any{
		"id": "series-1", "@odata.etag": `W/"ck1"`, "type": "seriesMaster", "subject": "Standup",
		"start": gTime("2026-03-02T08:00:00.0000000"), "end": gTime("2026-03-02T08:15:00.0000000"),
		"originalStartTimeZone": "W. Europe Standard Time", "originalEndTimeZone": "W. Europe Standard Time",
		"recurrence": map[string]any{"pattern": pattern, "range": rng},
	}, changes)
}

func gSingle(changes map[string]any) map[string]any {
	return with(map[string]any{
		"id": "single-1", "@odata.etag": `W/"ck1"`, "type": "singleInstance", "subject": "Lunch",
		"body": map[string]any{"contentType": "text", "content": "At noon"}, "location": map[string]any{"displayName": "Café"},
		"start": gTime("2026-03-04T11:00:00.0000000"), "end": gTime("2026-03-04T12:00:00.0000000"),
		"originalStartTimeZone": "W. Europe Standard Time",
	}, changes)
}

func mustSeries(t *testing.T, object map[string]any, own ...string) model.EventSeries {
	t.Helper()
	s, ok := GraphSeries(gJSON(object), own)
	if !ok || s.Base == nil {
		t.Fatalf("not read: %v", object)
	}
	return s
}

func graphOccurrences(s model.EventSeries) []model.Occurrence {
	return model.Occurrences(s, time.Unix(1_767_225_600, 0), time.Unix(1_830_297_600, 0), graphStockholm)
}

func localHours(found []model.Occurrence) []int {
	var out []int
	for _, o := range found {
		out = append(out, o.Start.In(graphStockholm).Hour())
	}
	return out
}

func localDays(found []model.Occurrence) []string {
	var out []string
	for _, o := range found {
		out = append(out, o.Start.In(graphStockholm).Format("2006-01-02"))
	}
	return out
}

func rule(r model.RecurrenceRule) *model.RecurrenceRule {
	if r.Interval == 0 {
		r.Interval = 1
	}
	if r.WeekStart == 0 {
		r.WeekStart = 1
	}
	return &r
}

func count(n int) *int { return &n }

// goid is a GlobalObjectId ([MS-OXCICAL] 2.1.3.1.1.20.26) as hex: the class id, the instance
// date, eight bytes of creation time, eight zero, then the data's length and the data.
func goid(date []byte, data []byte) string {
	if date == nil {
		date = []byte{0, 0, 0, 0}
	}
	b := []byte{0x04, 0x00, 0x00, 0x00, 0x82, 0x00, 0xE0, 0x00, 0x74, 0xC5, 0xB7, 0x10, 0x1A, 0x82, 0xE0, 0x08}
	b = append(b, date...)
	b = append(b, slices.Repeat([]byte{7}, 8)...)
	b = append(b, make([]byte, 8)...)
	n := len(data)
	b = append(b, byte(n), byte(n>>8), byte(n>>16), byte(n>>24))
	b = append(b, data...)
	return strings.ToUpper(fmt.Sprintf("%x", b))
}

func bodyKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func plan() model.EventDetails {
	return model.EventDetails{Title: "Plan", Place: "Room 1", Notes: "Agenda", Start: stockholm(2026, 3, 5, 10), End: stockholm(2026, 3, 5, 11),
		Reminder: count(15), Attendees: []model.Attendee{{Email: "a@example.org", Name: "A"}}}
}

// asJSON is a body as Graph receives it.
func asJSON(t *testing.T, body map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func heldOf(s model.EventSeries) *GraphHeld { return &GraphHeld{Base: s.Base, Rule: s.Rule} }

// graphEventSeeds are FuzzGraphEvent's seeds, run as unit cases by TestGraphEventSeeds.
func graphEventSeeds(_ testing.TB, add func(data []byte)) {
	for _, object := range []map[string]any{gWeekly(nil, nil, nil), gSingle(nil),
		gSingle(map[string]any{"onlineMeeting": map[string]any{"joinUrl": "https://teams.microsoft.com/l/x"}}),
		gSingle(map[string]any{"isOrganizer": true, "allowNewTimeProposals": false, "attendees": []any{map[string]any{
			"emailAddress":    map[string]any{"address": "bo@example.org"},
			"proposedNewTime": map[string]any{"start": gTime("2026-03-05T09:00:00"), "end": gTime("2026-03-05T10:00:00")}}}}),
		gWeekly(map[string]any{"cancelledOccurrences": []any{"OID.series-1.2026-03-09"}, "exceptionOccurrences": []any{
			map[string]any{"originalStart": "2026-03-16T08:00:00Z", "start": gTime("2026-03-16T10:00:00"), "end": gTime("2026-03-16T10:15:00")}}}, nil, nil)} {
		add(gJSON(object))
	}
}

// checkGraphEvent reads data and, when it is an event, lays it out and writes it back: never a
// trap, and the caps hold.
func checkGraphEvent(t *testing.T, data []byte) {
	s, ok := GraphSeries(data, []string{"me@example.org"})
	if !ok {
		return
	}
	model.Occurrences(s, time.Unix(1_767_225_600, 0), time.Unix(1_830_297_600, 0), graphStockholm)
	if s.Base != nil {
		if len([]rune(s.Base.Title)) > graphMaxText || len([]rune(s.Base.Notes)) > graphMaxText || len(s.Base.Attendees) > graphMaxAttendees+1 {
			t.Errorf("past a cap: %d %d %d", len([]rune(s.Base.Title)), len([]rune(s.Base.Notes)), len(s.Base.Attendees))
		}
		if link, ok := model.JoinLink(s.Base.JoinURL); s.Base.JoinURL != "" && (!ok || link != s.Base.JoinURL) {
			t.Errorf("join link kept unchecked: %q", s.Base.JoinURL)
		}
		for _, p := range s.Base.Proposals {
			if !Proposable(p.Start, p.End, time.UTC) || len(s.Base.Proposals) > graphMaxAttendees {
				t.Errorf("proposal kept unchecked: %+v", p)
			}
		}
		GraphBody(*s.Base, s.Rule, nil, time.Local)
	}
}

func checkGraphEventAndUID(t *testing.T, data []byte) {
	checkGraphEvent(t, data)
	graphUID(string(data))
}

func (h *graphHarness) eventByIDGraph(id model.EventID) model.CalendarEvent {
	h.t.Helper()
	e, ok, err := h.store.Event(h.ctx, id, nil)
	h.must(err)
	if !ok {
		h.t.Fatalf("no event %v", id)
	}
	return e
}

// heldKeys holds every request for a series' change key until the test lets it in, and counts
// how many are out at once. release lets every one in.
type heldKeys struct {
	next    http.RoundTripper
	in      chan chan struct{}
	release chan struct{}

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
	case <-g.release:
	case <-r.Context().Done():
	case <-wait.Timeout():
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
