// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/ical"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/mime"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// own is the account's address on every fake.
const own = imapserver.User

// meetOptions shape a meetHarness.
type meetOptions struct {
	// noScheduling: the CalDAV server does not schedule (RFC 6638 › 2).
	noScheduling bool
	// foldersUnlisted: the account's folders are not in the store yet (no Drafts).
	foldersUnlisted bool
	// calendars are the CalDAV calendars made, by name; read-only when true. Work alone when nil.
	calendars []namedCalendar
	// calDAVOff: the owner turns the calendar off after the first sync.
	calDAVOff bool
	wording   *MeetingWording
	// addresses are the account's extra sender addresses.
	addresses []model.SenderAddress
}

type namedCalendar struct {
	name     string
	readOnly bool
}

// meetHarness is the fake IMAP, SMTP and CalDAV servers, a store on disk, and the account on all
// three: the mail side the engine sends meeting mail through, the calendar side it schedules on.
type meetHarness struct {
	t       *testing.T
	ctx     context.Context
	imap    *imapserver.Server
	smtp    *smtpserver.Server
	caldav  *davserver.CalDAV
	store   *store.Store
	path    string
	service *accounts.Service
	account model.Account
	lock    *accounts.Lock
	urls    []*url.URL
	wording *MeetingWording
}

func withMeetings(t *testing.T, o meetOptions) *meetHarness {
	t.Helper()
	h := &meetHarness{t: t, ctx: context.Background(), imap: imapserver.Start(t, imapserver.Options{}),
		smtp: smtpserver.Start(t, smtpserver.Options{}), caldav: davserver.StartCalDAV(t, davserver.Options{}),
		lock: &accounts.Lock{}, wording: o.wording}
	for _, f := range [][2]string{{"Sent", `\Sent`}, {"Drafts", `\Drafts`}, {"Trash", `\Trash`}, {"Junk", `\Junk`}, {"Archive", `\Archive`}} {
		h.imap.AddFolder(f[0], f[1])
	}
	if o.noScheduling {
		h.caldav.StopAutoScheduling()
	}
	h.path = filepath.Join(t.TempDir(), "engine.db")
	h.open()
	plain := string(lineconn.PlainLoopbackOnly)
	h.account = model.NewAccount(model.NewAccountID(), own,
		model.Endpoint{Host: h.imap.Host(), Port: h.imap.Port(), Security: plain},
		model.Endpoint{Host: h.smtp.Host(), Port: h.smtp.Port(), Security: plain})
	h.account.DisplayName = "Göran"
	h.account.CalDAV = h.caldav.URL("/").String()
	h.account.Addresses = o.addresses
	h.must(h.store.SaveAccount(h.ctx, h.account))
	secrets := &fake.Secrets{}
	h.must(secrets.Set(accounts.PasswordKey(h.account.ID), model.NewSecret(imapserver.Password)))
	h.service = &accounts.Service{Store: h.store, Secrets: secrets, Providers: accounts.NewRegistry(accounts.Standard{})}
	calendars := o.calendars
	if calendars == nil {
		calendars = []namedCalendar{{name: "Work"}}
	}
	for _, c := range calendars {
		h.urls = append(h.urls, h.caldav.AddCalendar(c.name, davserver.Calendar{ReadOnly: c.readOnly}))
	}
	if !o.foldersUnlisted {
		h.must(h.mailSyncer().SyncFolders(h.ctx))
		h.must(h.mailSyncer().SyncFolder(h.ctx, h.folder(model.FolderInbox).ID))
	}
	h.must(h.calendarSyncer().Sync(h.ctx))
	if o.calDAVOff {
		h.account.CalDAV = ""
		h.account.CalDAVOff = true
		h.must(h.store.SaveAccount(h.ctx, h.account))
	}
	return h
}

// open opens the store at the harness's path (again, as a daemon started anew does).
func (h *meetHarness) open() {
	st, err := store.Open(h.path)
	h.must(err)
	h.t.Cleanup(func() { _ = st.Close() })
	h.store = st
	if h.service != nil {
		h.service.Store = st
	}
}

func (h *meetHarness) must(err error) {
	h.t.Helper()
	if err != nil {
		h.t.Fatal(err)
	}
}

func (h *meetHarness) work() *url.URL { return h.urls[0] }

func (h *meetHarness) calendarSyncerFor(a model.Account) *Syncer {
	s := NewSyncer(Config{Account: a, Store: h.store, Accounts: h.service, Lock: h.lock,
		Now: func() time.Time { return syncNow }, Zone: func() *time.Location { return syncZone }, Wording: h.wording})
	h.t.Cleanup(s.Retire)
	return s
}

func (h *meetHarness) calendarSyncer() *Syncer { return h.calendarSyncerFor(h.account) }

func (h *meetHarness) mailSyncerFor(a model.Account) *mail.Syncer {
	s := mail.NewSyncer(mail.Config{Account: a, Store: h.store, Accounts: h.service, Lock: h.lock,
		Now: func() time.Time { return syncNow }})
	h.t.Cleanup(s.Retire)
	return s
}

func (h *meetHarness) mailSyncer() *mail.Syncer { return h.mailSyncerFor(h.account) }

// round is one round: the calendar synced (its queue first), then the mail queue run.
func (h *meetHarness) round() {
	h.t.Helper()
	h.must(h.roundFor(h.account))
}

func (h *meetHarness) roundFor(a model.Account) error {
	if err := h.calendarSyncerFor(a).Sync(h.ctx); err != nil {
		return err
	}
	return h.mailSyncerFor(a).RunActions(h.ctx)
}

func (h *meetHarness) runChanges() {
	h.t.Helper()
	h.must(h.calendarSyncer().RunChanges(h.ctx))
}

func (h *meetHarness) sync() {
	h.t.Helper()
	h.must(h.calendarSyncer().Sync(h.ctx))
}

func (h *meetHarness) folder(kind model.FolderKind) model.Folder {
	h.t.Helper()
	all, err := h.store.Folders(h.ctx, h.account.ID)
	h.must(err)
	for _, f := range all {
		if f.Kind == kind {
			return f
		}
	}
	h.t.Fatalf("no %v folder", kind)
	return model.Folder{}
}

func (h *meetHarness) folderAt(path string) model.Folder {
	h.t.Helper()
	all, err := h.store.Folders(h.ctx, h.account.ID)
	h.must(err)
	for _, f := range all {
		if f.Path == path {
			return f
		}
	}
	h.t.Fatalf("no folder %q", path)
	return model.Folder{}
}

// rows are the messages held in the folder of kind.
func (h *meetHarness) rows(kind model.FolderKind) []model.MessageRow {
	h.t.Helper()
	index, err := h.store.FolderIndexRange(h.ctx, h.folder(kind).ID, 1, math.MaxUint32, math.MaxInt)
	h.must(err)
	var out []model.MessageRow
	for _, id := range index {
		row, err := h.store.Message(h.ctx, id)
		h.must(err)
		out = append(out, row)
	}
	return out
}

// receive delivers the mail to path, brings in its folder, fetches its body and hands it to the
// intake, as the coordinator does: the row.
func (h *meetHarness) receive(data []byte, path string) model.MessageRow {
	h.t.Helper()
	h.imap.Deliver(data, path)
	syncer := h.mailSyncer()
	h.must(syncer.SyncFolders(h.ctx))
	folder := h.folderAt(path)
	h.must(syncer.SyncFolder(h.ctx, folder.ID))
	index, err := h.store.FolderIndexRange(h.ctx, folder.ID, 1, math.MaxUint32, math.MaxInt)
	h.must(err)
	var top uint32
	for uid := range index {
		top = max(top, uid)
	}
	row, err := h.store.Message(h.ctx, index[top])
	h.must(err)
	h.must(syncer.FetchBody(h.ctx, row.ID))
	_, err = h.calendarSyncer().TakeInvitations(h.ctx, []model.MessageID{row.ID})
	h.must(err)
	return row
}

// deliverAndTake delivers the mails to the Inbox in one batch, syncs it, fetches every body and
// hands them all to the intake together.
func (h *meetHarness) deliverAndTake(mails ...[]byte) []model.MessageRow {
	h.t.Helper()
	for _, m := range mails {
		h.imap.Deliver(m, "INBOX")
	}
	syncer := h.mailSyncer()
	h.must(syncer.SyncFolder(h.ctx, h.folder(model.FolderInbox).ID))
	rows := h.rows(model.FolderInbox)
	var ids []model.MessageID
	for _, r := range rows {
		h.must(syncer.FetchBody(h.ctx, r.ID))
		ids = append(ids, r.ID)
	}
	_, err := h.calendarSyncer().TakeInvitations(h.ctx, ids)
	h.must(err)
	return rows
}

// events are the events held, one per event.
func (h *meetHarness) events() []model.CalendarEvent {
	h.t.Helper()
	all, err := h.store.Occurrences(h.ctx, syncNow.AddDate(0, 0, -400), syncNow.AddDate(0, 0, 800), nil)
	h.must(err)
	seen := map[model.EventID]bool{}
	var out []model.CalendarEvent
	for _, o := range all {
		if !seen[o.ID] {
			seen[o.ID] = true
			out = append(out, o)
		}
	}
	return out
}

func (h *meetHarness) occurrences(from, to time.Time) []model.CalendarEvent {
	h.t.Helper()
	all, err := h.store.Occurrences(h.ctx, from, to, nil)
	h.must(err)
	return all
}

func (h *meetHarness) event(id model.EventID) model.CalendarEvent {
	h.t.Helper()
	for _, e := range h.events() {
		if e.ID == id {
			return e
		}
	}
	h.t.Fatalf("no event %v", id)
	return model.CalendarEvent{}
}

func (h *meetHarness) onlyEvent() model.CalendarEvent {
	h.t.Helper()
	all := h.events()
	if len(all) != 1 {
		h.t.Fatalf("%d events, want 1", len(all))
	}
	return all[0]
}

func (h *meetHarness) pending() int {
	h.t.Helper()
	n, err := h.store.PendingEventChangeCount(h.ctx, h.account.ID)
	h.must(err)
	return n
}

func (h *meetHarness) invitation(row model.MessageRow) (model.InvitationState, bool) {
	h.t.Helper()
	state, ok, err := h.store.Invitation(h.ctx, row.ID)
	h.must(err)
	return state, ok
}

func (h *meetHarness) recorded(row model.MessageRow) bool {
	h.t.Helper()
	ok, err := h.store.IsInvitationRecorded(h.ctx, row.ID)
	h.must(err)
	return ok
}

func (h *meetHarness) applied(row model.MessageRow) bool {
	state, ok := h.invitation(row)
	return ok && state.WasApplied
}

// sent is the mail the fake SMTP server took, read.
func (h *meetHarness) sent() []mime.Message {
	h.t.Helper()
	var out []mime.Message
	for _, m := range h.smtp.Received() {
		parsed, err := mime.Parse(m.Data, mime.DefaultLimits())
		h.must(err)
		out = append(out, parsed)
	}
	return out
}

func subjects(ms []mime.Message) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Subject)
	}
	return out
}

// methods are the iTIP methods of the mail sent, "" for one without a calendar part.
func (h *meetHarness) methods() []string {
	var out []string
	for _, m := range h.sent() {
		method := ""
		if m.Calendar != nil {
			if c, err := ical.Read(m.Calendar.Data); err == nil {
				if p, ok := c.First("METHOD"); ok {
					method = p.Value
				}
			}
		}
		out = append(out, method)
	}
	return out
}

func recipients(m mime.Message) []string {
	var out []string
	for _, a := range m.To {
		out = append(out, a.Email)
	}
	slices.Sort(out)
	return out
}

// sentEvent is the first VEVENT of the calendar part of a mail sent.
func sentEvent(t *testing.T, m mime.Message) ical.Component {
	t.Helper()
	if m.Calendar == nil {
		t.Fatal("no calendar part")
	}
	c, err := ical.Read(m.Calendar.Data)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range c.Components {
		if e.Name == "VEVENT" {
			return e
		}
	}
	t.Fatal("no VEVENT")
	return ical.Component{}
}

// serverObjects are the fake's objects in the calendar, by name.
func (h *meetHarness) serverObjects(cal *url.URL) map[string]string { return h.caldav.Events(cal) }

// serverObject is the calendar's one object.
func (h *meetHarness) serverObject(cal *url.URL) string {
	h.t.Helper()
	all := h.caldav.Events(cal)
	if len(all) != 1 {
		h.t.Fatalf("%d objects, want 1", len(all))
	}
	for _, v := range all {
		return v
	}
	return ""
}

// serverPartstats are the account's PARTSTATs in Work's only object, one per VEVENT.
func (h *meetHarness) serverPartstats() []string {
	for _, v := range h.caldav.Events(h.work()) {
		return davserver.OwnPartstats(v, own)
	}
	return nil
}

func (h *meetHarness) serverReplies() []string {
	var out []string
	for _, r := range h.caldav.ServerReplies() {
		out = append(out, r.Partstat)
	}
	return out
}

func (h *meetHarness) requests(method, prefix string) int {
	n := 0
	for _, r := range h.caldav.Requests() {
		if r.Method == method && strings.HasPrefix(r.Path, prefix) {
			n++
		}
	}
	return n
}

func (h *meetHarness) puts() int { return h.requests("PUT", "") }

// invitationEvent is the event held for uid.
func (h *meetHarness) invitationEvent(uid string) model.EventID {
	h.t.Helper()
	id, ok, err := h.store.InvitationEvent(h.ctx, h.account.ID, uid)
	h.must(err)
	if !ok {
		h.t.Fatalf("no event for %q", uid)
	}
	return id
}

func (h *meetHarness) scheduleTag(id model.EventID) string {
	h.t.Helper()
	tag, err := h.store.ScheduleTag(h.ctx, id)
	h.must(err)
	return tag
}

func (h *meetHarness) pendingChanges() []store.PendingEventChange {
	h.t.Helper()
	all, err := h.store.PendingEventChanges(h.ctx, h.account.ID)
	h.must(err)
	return all
}

func (h *meetHarness) eventObject(id model.EventID) string {
	h.t.Helper()
	data, err := h.store.EventObject(h.ctx, id)
	h.must(err)
	return string(data)
}

func (h *meetHarness) series(id model.EventID) model.EventSeries {
	h.t.Helper()
	s, ok, err := h.store.Series(h.ctx, id)
	h.must(err)
	if !ok {
		h.t.Fatalf("no series for %v", id)
	}
	return s
}

func expect(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Errorf(format, args...)
	}
}

func equal[T any](t *testing.T, got, want T, what string) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

// iMIPMail is a mail carrying ics as its calendar alternative, as iMIP (RFC 6047) sends it.
func iMIPMail(ics, method, from, subject, date string) []byte {
	if date == "" {
		date = "Thu, 05 Nov 2026 10:00:00 +0000"
	}
	lines := []string{
		"From: Org <" + from + ">", "To: " + own, "Subject: " + subject, "Date: " + date,
		"Message-ID: <" + newUID()[9:] + "@example.org>", "MIME-Version: 1.0",
		`Content-Type: multipart/alternative; boundary="b1"`, "",
		"--b1", "Content-Type: text/plain; charset=utf-8", "", "You are invited.", "",
		"--b1", "Content-Type: text/calendar; charset=utf-8; method=" + method, "", ics,
		"--b1--", "",
	}
	return []byte(strings.Join(lines, "\r\n"))
}
