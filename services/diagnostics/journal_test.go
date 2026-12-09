// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package diagnostics

import (
	"bufio"
	"context"
	"errors"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/services/contacts"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

var start = time.Unix(1_800_000_000, 0).UTC()

// clock is a test's time, moved by hand.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) move(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func newJournal(t *testing.T, st *store.Store, c *clock) *Journal {
	t.Helper()
	return New(Config{Store: st, Now: c.Now})
}

// entries is every entry kept, oldest first.
func entries(t *testing.T, j *Journal) []Entry {
	t.Helper()
	list, err := j.Entries(context.Background(), 0, MaxEntries)
	if err != nil {
		t.Fatal(err)
	}
	for i, k := 0, len(list)-1; i < k; i, k = i+1, k-1 {
		list[i], list[k] = list[k], list[i]
	}
	return list
}

func brief(list []Entry) []string {
	out := make([]string, 0, len(list))
	for _, e := range list {
		out = append(out, e.Area+":"+e.Code)
	}
	return out
}

// DiagnosticsJournalTests.keepsEventsInOrder
func TestTheJournalKeepsEntriesInOrder(t *testing.T) {
	c := &clock{now: start}
	j := newJournal(t, openStore(t), c)
	id := model.NewAccountID()
	j.NoteSend(id, "", false)
	c.move(time.Second)
	j.NoteSync(id, "mail", "imap.net.timeout")
	got := entries(t, j)
	if strings.Join(brief(got), " ") != "send: mail:imap.net.timeout" {
		t.Fatalf("entries %v", brief(got))
	}
	if got[1].Account != id || !got[1].Time.Equal(start.Add(time.Second)) || !got[1].Retryable {
		t.Fatalf("the sync %+v", got[1])
	}
}

// A send is noted as tried again or not as the queue decided, whatever its code looks like: a
// Graph refusal for good is not, a lost connection is.
func TestASendIsRetryableAsNoted(t *testing.T) {
	c := &clock{now: start}
	j := newJournal(t, openStore(t), c)
	id := model.NewAccountID()
	j.NoteSend(id, "graph.forbidden", false)
	c.move(time.Second)
	j.NoteSend(id, "graph.net", true)
	got := entries(t, j)
	if len(got) != 2 || got[0].Retryable || !got[1].Retryable {
		t.Fatalf("entries %+v", got)
	}
}

// DiagnosticsJournalTests.dropsOlderThanSevenDays
func TestTheJournalDropsOlderThanSevenDays(t *testing.T) {
	c := &clock{now: start}
	j := newJournal(t, openStore(t), c)
	id := model.NewAccountID()
	j.NoteSync(id, "mail", "imap.bad")
	c.move(8 * 24 * time.Hour)
	j.NoteSync(id, "calendar", "")
	if got := brief(entries(t, j)); strings.Join(got, " ") != "calendar:" {
		t.Fatalf("entries %v", got)
	}
}

// DiagnosticsJournalTests.keepsOnlyTheNewestPastTheCap
func TestTheJournalKeepsOnlyTheNewestPastTheCap(t *testing.T) {
	c := &clock{now: start}
	j := newJournal(t, openStore(t), c)
	id := model.NewAccountID()
	for i := range MaxEntries + 10 {
		c.move(time.Millisecond)
		j.NoteSend(id, "smtp.rejected."+strconv.Itoa(i), false)
	}
	got := entries(t, j)
	if len(got) != MaxEntries {
		t.Fatalf("%d entries, want %d", len(got), MaxEntries)
	}
	if got[0].Code != "smtp.rejected.10" || !got[0].Time.Equal(start.Add(11*time.Millisecond)) {
		t.Fatalf("the oldest kept %+v", got[0])
	}
}

// TestTheJournalIsBounded: a journal noted for months keeps no more than the cap and nothing
// older than the age kept.
func TestTheJournalIsBounded(t *testing.T) {
	c := &clock{now: start}
	j := newJournal(t, openStore(t), c)
	id := model.NewAccountID()
	for range 90 * 24 {
		c.move(time.Hour)
		for _, area := range []string{"mail", "calendar", "contacts"} {
			j.NoteSync(id, area, "")
		}
	}
	got := entries(t, j)
	if len(got) == 0 || len(got) > MaxEntries {
		t.Fatalf("%d entries", len(got))
	}
	if oldest := c.Now().Sub(got[0].Time); oldest >= Kept {
		t.Fatalf("an entry %v old is kept", oldest)
	}
	if want := 7*24*3 - 3; len(got) < want {
		t.Fatalf("%d entries of the last week, want at least %d", len(got), want)
	}
}

// DiagnosticsJournalTests.twoWritersLoseNothing
func TestTwoWritersLoseNothing(t *testing.T) {
	st := openStore(t)
	c := &clock{now: start}
	first, second := newJournal(t, st, c), newJournal(t, st, c)
	var wg sync.WaitGroup
	for _, w := range []*Journal{first, second} {
		wg.Go(func() {
			for range 200 {
				w.NoteSend(model.NewAccountID(), "", false)
			}
		})
	}
	wg.Wait()
	if n := len(entries(t, first)); n != 400 {
		t.Fatalf("%d entries, want 400", n)
	}
}

// DiagnosticsJournalTests.holdsNoText: an entry holds its time, account, area, code and whether
// it is worth another try, and a note that is not a code keeps no text: the code is "unknown".
func TestTheJournalHoldsNoText(t *testing.T) {
	c := &clock{now: start}
	j := newJournal(t, openStore(t), c)
	id := model.NewAccountID()
	j.NoteSync(id, "calendar", "dav.status.401")
	j.NoteSync(id, "mail", "NO jk@example.org is not known here")
	j.NoteSync(id, "mail <jk@example.org>", "imap.bad")
	got := entries(t, j)
	if strings.Join(brief(got), " ") != "calendar:dav.status.401 mail:unknown" {
		t.Fatalf("entries %v", brief(got))
	}
}

// SyncJournalTests.aRepeatedFailureIsNotedOncePerQuarterHour, for every area the journal is
// told of: the same failure again is noted once per quarter of an hour, a change of outcome at
// once, and a send each time.
func TestARepeatedFailureIsNotedOncePerQuarterHour(t *testing.T) {
	c := &clock{now: start}
	j := newJournal(t, openStore(t), c)
	id, other := model.NewAccountID(), model.NewAccountID()
	j.NoteSync(id, "calendar", "dav.net")
	c.move(time.Minute)
	j.NoteSync(id, "calendar", "dav.net")
	j.NoteSync(id, "contacts", "dav.net")
	j.NoteSync(other, "calendar", "dav.net")
	j.NoteSend(id, "smtp.net", true)
	j.NoteSend(id, "smtp.net", true)
	if n := len(entries(t, j)); n != 5 {
		t.Fatalf("%d entries, want 5: %v", n, brief(entries(t, j)))
	}
	c.move(16 * time.Minute)
	j.NoteSync(id, "calendar", "dav.net")
	j.NoteSync(id, "calendar", "")
	j.NoteSync(id, "calendar", "")
	j.NoteSync(id, "calendar", "dav.net")
	if n := len(entries(t, j)); n != 9 {
		t.Fatalf("%d entries, want 9: %v", n, brief(entries(t, j)))
	}
}

// Whether an entry is worth another try is the failure's own answer, read back from its code.
func TestRetryableIsTheFailuresOwn(t *testing.T) {
	var errs []interface {
		Code() string
		Retryable() bool
	}
	for k := imap.KindNet; k <= imap.KindCancelled; k++ {
		errs = append(errs, &mail.SyncError{Kind: mail.KindIMAP, Err: &imap.Error{Kind: k, Net: lineconn.ErrTimeout}})
	}
	for k := smtp.KindNet; k <= smtp.KindSMTPUTF8NotOffered; k++ {
		for _, status := range []int{0, 421, 450, 550, 554} {
			errs = append(errs, &mail.SyncError{Kind: mail.KindSMTP, Err: &smtp.Error{Kind: k, Code: status}})
		}
	}
	for _, d := range []string{"", mail.DetailNoSuchFolder, mail.DetailNoSuchMessage, mail.DetailNotOnServer, mail.DetailDraftUnreadable} {
		errs = append(errs, &mail.SyncError{Kind: mail.KindStore, Detail: d})
	}
	for k := mail.KindNoPassword; k <= mail.KindActionAbandoned; k++ {
		errs = append(errs, &mail.SyncError{Kind: k})
	}
	for k := dav.KindNet; k <= dav.KindTooLarge; k++ {
		e := &dav.Error{Kind: k, Status: 503}
		cal, con := &calendar.SyncError{Kind: calendar.KindDAV, Err: e}, &contacts.SyncError{Kind: contacts.KindDAV, Err: e}
		errs = append(errs, cal, con, &mail.SyncError{Kind: mail.KindDAV, Err: cal})
	}
	for k := graph.KindNet; k <= graph.KindLoop; k++ {
		e := &graph.Error{Kind: k, Status: 500}
		cal, con := &calendar.SyncError{Kind: calendar.KindGraph, Err: e}, &contacts.SyncError{Kind: contacts.KindGraph, Err: e}
		errs = append(errs, cal, con, &mail.SyncError{Kind: mail.KindDAV, Err: con})
	}
	for _, k := range []calendar.ErrorKind{calendar.KindStore, calendar.KindNoPassword, calendar.KindNeedsSignIn, calendar.KindSecrets} {
		errs = append(errs, &calendar.SyncError{Kind: k})
	}
	for _, k := range []contacts.ErrorKind{contacts.KindStore, contacts.KindNoPassword, contacts.KindNeedsSignIn, contacts.KindSecrets} {
		errs = append(errs, &contacts.SyncError{Kind: k})
	}
	for _, e := range errs {
		if got := Retryable(e.Code()); got != e.Retryable() {
			t.Errorf("%s: retryable %v, want %v", e.Code(), got, e.Retryable())
		}
	}
	if Retryable("") {
		t.Error("a success is no failure to try again")
	}
}

// refusingServer is an IMAP server on the loopback that refuses every sign-in with words naming
// an address and a host: what a server says is never a code.
func refusingServer(t *testing.T) (string, uint16) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = conn.Write([]byte("* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] jk@example.org on mail.example.org\r\n"))
				r := bufio.NewReader(conn)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					tag, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
					switch verb, _, _ := strings.Cut(rest, " "); strings.ToUpper(verb) {
					case "CAPABILITY":
						_, _ = conn.Write([]byte("* CAPABILITY IMAP4rev1 AUTH=PLAIN\r\n" + tag + " OK done\r\n"))
					case "LOGOUT":
						_, _ = conn.Write([]byte("* BYE jk@example.org\r\n" + tag + " OK bye\r\n"))
						return
					case "AUTHENTICATE", "LOGIN":
						_, _ = conn.Write([]byte(tag + " NO [AUTHENTICATIONFAILED] jk@example.org is not known on mail.example.org\r\n"))
					default:
						_, _ = conn.Write([]byte(tag + " OK done\r\n"))
					}
				}
			}()
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", uint16(addr.Port)
}

// TestNoContentReachesTheJournal: a sync whose server refuses with words naming an address and a
// host is journalled as its code alone.
func TestNoContentReachesTheJournal(t *testing.T) {
	st := openStore(t)
	host, port := refusingServer(t)
	plain := string(lineconn.PlainLoopbackOnly)
	a := model.NewAccount(model.NewAccountID(), "jk@example.org", model.Endpoint{Host: host, Port: port, Security: plain},
		model.Endpoint{Host: host, Port: port, Security: plain})
	if err := st.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	secrets := &fake.Secrets{}
	if err := secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret("pw")); err != nil {
		t.Fatal(err)
	}
	j := New(Config{Store: st, Now: time.Now})
	c := mail.NewCoordinator(mail.CoordinatorConfig{
		Store: st, Accounts: &accounts.Service{Store: st, Secrets: secrets, Providers: accounts.NewRegistry(accounts.Standard{})},
		Journal: j, SyncJournal: j, ActionDelay: time.Hour, PollInterval: time.Hour,
	})
	t.Cleanup(c.Stop)
	c.RefreshAll(context.Background())
	got := entries(t, j)
	if strings.Join(brief(got), " ") != "mail:imap.authentication_failed" {
		t.Fatalf("entries %v", brief(got))
	}
	if got[0].Account != a.ID {
		t.Fatalf("the account %q", got[0].Account)
	}
	if !errors.Is(c.LastError(a.ID), &mail.SyncError{Kind: mail.KindIMAP}) {
		t.Fatalf("the sync did not fail on the server: %v", c.LastError(a.ID))
	}
}
