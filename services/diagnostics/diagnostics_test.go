// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package diagnostics

import (
	"bufio"
	"context"
	"errors"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/fakes/logs"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/failure"
	"github.com/outwright/outwright-engine/services/fault"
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

// world is the one store, clock and journal the whole scenario shares.
type world struct {
	st *store.Store
	c  *clock
	j  *Journal
}

// entriesOf is the entries kept for the account, oldest first.
func entriesOf(t *testing.T, j *Journal, id model.AccountID) []Entry {
	t.Helper()
	list, err := j.Entries(context.Background(), 0, MaxEntries)
	if err != nil {
		t.Fatal(err)
	}
	var out []Entry
	for _, e := range slices.Backward(list) {
		if e.Account == id {
			out = append(out, e)
		}
	}
	return out
}

func brief(list []Entry) string {
	out := make([]string, 0, len(list))
	for _, e := range list {
		out = append(out, e.Area+":"+e.Code)
	}
	return strings.Join(out, " ")
}

// newAccount saves an account with real-looking addresses and hosts.
func newAccount(t *testing.T, st *store.Store, email string) model.Account {
	t.Helper()
	a := model.NewAccount(model.NewAccountID(), email, model.Endpoint{Host: "imap.example.org", Port: 993, Security: "tls"},
		model.Endpoint{Host: "smtp.example.org", Port: 465, Security: "tls"})
	a.DisplayName, a.User = "Anna Andersson", "anna"
	a.CalDAV, a.CardDAVUnconfirmed = "https://calendar.example.org/dav/", "https://contacts.example.net/dav/"
	if err := st.SaveAccount(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	return a
}

func export(t *testing.T, j *Journal) string {
	t.Helper()
	b, err := j.Export(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// numberOf is the number the export gives the account, read from its summary line.
func numberOf(t *testing.T, text string, id model.AccountID) string {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		if n, rest, ok := strings.Cut(strings.TrimPrefix(line, "account "), " "); ok && strings.HasPrefix(line, "account ") &&
			strings.HasPrefix(rest, fingerprint(id)) {
			return n
		}
	}
	t.Fatalf("the account has no summary in the export:\n%s", text)
	return ""
}

// summaryOf is the account's lines of the summary.
func summaryOf(text string, id model.AccountID) string {
	_, rest, _ := strings.Cut(text, "Summary:\n")
	rest, _, _ = strings.Cut(rest, "\n\n")
	var out []string
	in := false
	for _, line := range strings.Split(rest, "\n") {
		if strings.HasPrefix(line, "account ") {
			in = strings.Contains(line, " "+fingerprint(id)+" ")
		}
		if in {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

func workFor(t *testing.T, st *store.Store, id model.AccountID) []WorkSum {
	t.Helper()
	sums, err := New(Config{Store: st}).Work(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []WorkSum
	for _, s := range sums {
		if s.Account == id {
			out = append(out, s)
		}
	}
	return out
}

func flushed(t *testing.T, j *Journal) {
	t.Helper()
	if err := j.FlushWork(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func attentionIDs(t *testing.T, j *Journal, account model.AccountID) []string {
	t.Helper()
	items, err := j.Attention(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, i := range items {
		out = append(out, i.ID+":"+i.Code)
	}
	return out
}

// standing is the account's queue standing of area, as the export reads it.
func standing(t *testing.T, st *store.Store, id model.AccountID, area string) store.QueueStanding {
	t.Helper()
	standings, err := st.QueueStandings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range standings {
		if q.Account == id && q.Area == area {
			return q
		}
	}
	t.Fatalf("no %s standing in %+v", area, standings)
	return store.QueueStanding{}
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

// TestJournalWorkAndExport is the diagnostics of the engine: the journal of each sync and send by
// code, the work summed per day that outlives a restart, what needs attention, and the export,
// all on one store and one hand-moved clock.
func TestJournalWorkAndExport(t *testing.T) {
	ctx := context.Background()
	w := &world{st: openStore(t), c: &clock{now: start}}
	w.j = New(Config{Store: w.st, Now: w.c.Now})
	c, st, j := w.c, w.st, w.j

	if !t.Run("an export with no accounts still exports", func(t *testing.T) {
		text := export(t, j)
		for _, want := range []string{"Accounts: 0", "Sync problems:\nnone", "Summary:\nnone", "Journal:"} {
			if !strings.Contains(text, want) {
				t.Errorf("%q is not in the export:\n%s", want, text)
			}
		}
	}) {
		return
	}
	if !t.Run("entries are kept in order and a send is classed as noted", func(t *testing.T) {
		id := model.NewAccountID()
		j.NoteSend(id, "", model.FailureNone)
		c.move(time.Second)
		j.NoteSync(id, "mail", "imap.net.timeout", model.FailurePassing)
		c.move(time.Second)
		j.NoteSend(id, "graph.forbidden", model.FailureRefused)
		c.move(time.Second)
		j.NoteSend(id, "graph.net", model.FailurePassing)
		got := entriesOf(t, j, id)
		if brief(got) != "send: mail:imap.net.timeout send:graph.forbidden send:graph.net" {
			t.Fatalf("entries %v", brief(got))
		}
		if got[1].Account != id || !got[1].Time.Equal(start.Add(time.Second)) || got[1].Class != model.FailurePassing {
			t.Fatalf("the sync %+v", got[1])
		}
		if got[2].Class != model.FailureRefused || got[3].Class != model.FailurePassing {
			t.Fatalf("the sends %+v %+v", got[2], got[3])
		}
	}) {
		return
	}
	if !t.Run("a repeated failure is noted once per quarter hour and counted in between", func(t *testing.T) {
		id, other := model.NewAccountID(), model.NewAccountID()
		j.NoteSync(id, "calendar", "dav.net", model.FailurePassing)
		c.move(time.Minute)
		j.NoteSync(id, "calendar", "dav.net", model.FailurePassing)
		j.NoteSync(id, "contacts", "dav.net", model.FailurePassing)
		j.NoteSync(other, "calendar", "dav.net", model.FailurePassing)
		j.NoteSend(id, "smtp.net", model.FailurePassing)
		j.NoteSend(id, "smtp.net", model.FailurePassing)
		if n := len(entriesOf(t, j, id)); n != 4 {
			t.Fatalf("%d entries, want 4: %v", n, brief(entriesOf(t, j, id)))
		}
		c.move(16 * time.Minute)
		j.NoteSync(id, "calendar", "dav.net", model.FailurePassing)
		j.NoteSync(id, "calendar", "", model.FailureNone)
		j.NoteSync(id, "calendar", "", model.FailureNone)
		j.NoteSync(id, "calendar", "dav.net", model.FailurePassing)
		if n := len(entriesOf(t, j, id)); n != 8 {
			t.Fatalf("%d entries, want 8: %v", n, brief(entriesOf(t, j, id)))
		}
		// A repeat noted while the first one's entry is still being kept is counted on it.
		mid := model.NewAccountID()
		var again *Journal
		inner := false
		again = New(Config{Store: st, Now: c.Now, Noted: func(model.AccountID) {
			if !inner {
				inner = true
				again.NoteSync(mid, "mail", "imap.net.timeout", model.FailurePassing)
			}
		}})
		again.NoteSync(mid, "mail", "imap.net.timeout", model.FailurePassing)
		if got := entriesOf(t, j, mid); len(got) != 1 || got[0].Repeats != 1 {
			t.Fatalf("entries %+v, want one with one repeat", got)
		}
		// Ten a minute apart are ten in a row in the summary, though the journal keeps one entry.
		many := model.NewAccountID()
		j.NoteSync(many, "mail", "", model.FailureNone)
		for range 10 {
			c.move(time.Minute)
			j.NoteSync(many, "mail", "imap.net.timeout", model.FailurePassing)
		}
		kept := entriesOf(t, j, many)
		if len(kept) != 2 {
			t.Fatalf("%d entries kept", len(kept))
		}
		if h := healthOf(kept); h.inARow != 10 || h.lastError != "imap.net.timeout" {
			t.Errorf("ten failures stand as %d in a row, last error %q", h.inARow, h.lastError)
		}
	}) {
		return
	}
	if !t.Run("no text ever reaches the journal", func(t *testing.T) {
		id := model.NewAccountID()
		j.NoteSync(id, "calendar", "dav.status.401", model.FailurePassing)
		j.NoteSync(id, "mail", "NO jk@example.org is not known here", model.FailurePassing)
		j.NoteSync(id, "mail <jk@example.org>", "imap.bad", model.FailureRefused)
		if got := brief(entriesOf(t, j, id)); got != "calendar:dav.status.401 mail:unknown" {
			t.Fatalf("entries %v", got)
		}
	}) {
		return
	}
	if !t.Run("two writers lose nothing", func(t *testing.T) {
		id := model.NewAccountID()
		first, second := New(Config{Store: st, Now: c.Now}), New(Config{Store: st, Now: c.Now})
		var wg sync.WaitGroup
		for _, writer := range []*Journal{first, second} {
			wg.Go(func() {
				for range 20 {
					writer.NoteSend(id, "", model.FailureNone)
				}
			})
		}
		wg.Wait()
		if n := len(entriesOf(t, first, id)); n != 40 {
			t.Fatalf("%d entries, want 40", n)
		}
	}) {
		return
	}
	if !t.Run("what needs attention is the newest mail and send, a refused password a sign-in needed", func(t *testing.T) {
		var noted []model.AccountID
		att := New(Config{Store: st, Now: c.Now, Noted: func(id model.AccountID) { noted = append(noted, id) }})
		a, b := model.AccountID("att-a"), model.AccountID("att-b")
		if got := attentionIDs(t, att, a); len(got) != 0 {
			t.Fatalf("nothing noted: %v", got)
		}
		att.NoteSync(a, "mail", "imap.net", model.FailurePassing)
		att.NoteSend(a, "smtp.rejected.550", model.FailureRefused)
		att.NoteSend(b, "smtp.rejected.550", model.FailureRefused)
		if got := attentionIDs(t, att, a); !slices.Equal(got, []string{"mail.failed:imap.net", "send.failed:smtp.rejected.550"}) {
			t.Errorf("attention %v", got)
		}
		c.move(time.Second)
		att.NoteSync(a, "mail", "", model.FailureNone)
		att.NoteSend(a, "smtp.net", model.FailurePassing)
		if got := attentionIDs(t, att, a); len(got) != 0 {
			t.Errorf("attention %v: a send to be tried again with none waiting needs nothing", got)
		}
		att.NoteSend(a, "", model.FailureNone)
		if got := attentionIDs(t, att, a); len(got) != 0 {
			t.Errorf("attention %v after a send went through", got)
		}
		if !slices.Contains(noted, a) || !slices.Contains(noted, b) {
			t.Errorf("noted %v", noted)
		}
		// A journal begun later reads what was noted before from the store.
		if got := attentionIDs(t, New(Config{Store: st, Now: c.Now}), b); !slices.Equal(got, []string{"send.failed:smtp.rejected.550"}) {
			t.Errorf("read again %v", got)
		}
		// A password the servers refused is a sign-in needed, never a failure that mends by itself.
		id := model.NewAccountID()
		refusedIMAP := &mail.SyncError{Kind: mail.KindIMAP, Err: &imap.Error{Kind: imap.KindAuthenticationFailed}}
		refusedSMTP := &mail.SyncError{Kind: mail.KindSMTP, Err: &smtp.Error{Kind: smtp.KindAuthenticationFailed, Code: 535}}
		j.NoteSync(id, AreaMail, refusedIMAP.Code(), failure.Of(refusedIMAP))
		c.move(time.Second)
		j.NoteSend(id, refusedSMTP.Code(), failure.Of(refusedSMTP))
		for _, e := range entriesOf(t, j, id) {
			if e.Class != model.FailureSignIn || e.Class.Retryable() {
				t.Errorf("%s %s: class %q", e.Area, e.Code, e.Class)
			}
		}
		items, err := j.Attention(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if len(items) != 1 || items[0].ID != AttentionMail || items[0].Class != model.FailureSignIn || items[0].Class.Retryable() {
			t.Fatalf("attention %+v", items)
		}
	}) {
		return
	}
	if !t.Run("the work is summed per day, account and kind, and outlives a restart", func(t *testing.T) {
		a := newAccount(t, st, "work@example.org")
		wj := New(Config{Store: st, Now: c.Now})
		day := c.Now().Format(time.DateOnly)
		wj.NoteWork(a.ID, "fetch_ahead", "", 20, 3_000_000, 7*time.Second, "done")
		wj.NoteWork(a.ID, "fetch_ahead", "", 20, 2_000_000, 9*time.Second, "imap.net.timeout")
		wj.NoteWork(a.ID, "sync", "calendar", 0, 0, time.Second, "done")
		wj.NoteWork(a.ID, "watch", "", 0, 0, 5*time.Hour, "stopped")
		flushed(t, wj)
		got := workFor(t, st, a.ID)
		want := []WorkSum{
			{Day: day, Account: a.ID, Kind: "fetch_ahead", Runs: 2, NotDone: 1, Count: 40, Bytes: 5_000_000, MS: 16_000, SlowestMS: 9_000},
			{Day: day, Account: a.ID, Kind: "sync.calendar", Runs: 1, MS: 1_000, SlowestMS: 1_000},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("sums %+v, want %+v (a watch is not summed)", got, want)
		}
		// A second engine on the store (the notification extension's) adds to what the first kept.
		extension := New(Config{Store: st, Now: c.Now})
		extension.NoteWork(a.ID, "fetch_ahead", "", 5, 500_000, 2*time.Second, "done")
		wj.NoteWork(a.ID, "fetch_ahead", "", 5, 500_000, 4*time.Second, "done")
		flushed(t, extension)
		flushed(t, wj)
		got = workFor(t, st, a.ID)
		if got[0].Runs != 4 || got[0].Count != 50 || got[0].Bytes != 6_000_000 || got[0].MS != 22_000 || got[0].SlowestMS != 9_000 {
			t.Fatalf("sums %+v", got)
		}
		// The export carries the sums, each account by its number, never its id.
		text := export(t, New(Config{Store: st}))
		at := strings.Index(text, "Work:")
		if at < strings.Index(text, "Summary:") || at > strings.Index(text, "Journal:") {
			t.Fatalf("no work between the summary and the journal:\n%s", text)
		}
		if strings.Contains(text, string(a.ID)) {
			t.Fatalf("the account's id is in the export:\n%s", text)
		}
		if !strings.Contains(text[at:strings.Index(text, "Journal:")], "account "+numberOf(t, text, a.ID)+" fetch_ahead") {
			t.Fatalf("no line for the account's work:\n%s", text)
		}
	}) {
		return
	}
	if !t.Run("sums that do not read are passed over, old days let go", func(t *testing.T) {
		a := newAccount(t, st, "old@example.org")
		kept := `[{"day":"x","account":"Anna Andersson","kind":"sync","runs":1},` +
			`{"day":"2027-01-15","account":"` + string(a.ID) + `","kind":"sync","runs":2,"ms":5}, 7]`
		if err := st.SetSetting(ctx, workKey, kept); err != nil {
			t.Fatal(err)
		}
		if got := workFor(t, st, a.ID); len(got) != 1 || got[0].Runs != 2 {
			t.Fatalf("sums %+v", got)
		}
		if err := st.SetSetting(ctx, workKey, "not JSON"); err != nil {
			t.Fatal(err)
		}
		if got := workFor(t, st, a.ID); len(got) != 0 {
			t.Fatalf("sums %+v", got)
		}
		wj := New(Config{Store: st, Now: c.Now})
		wj.NoteWork(a.ID, "sync", "", 1, 1, time.Second, "done")
		oldDay := c.Now().Format(time.DateOnly)
		flushed(t, wj)
		c.move(Kept + 48*time.Hour)
		wj.NoteWork(a.ID, "sync", "", 1, 1, time.Second, "done")
		flushed(t, wj)
		got := workFor(t, st, a.ID)
		if len(got) != 1 || got[0].Day != c.Now().Format(time.DateOnly) || got[0].Day == oldDay {
			t.Fatalf("sums %+v", got)
		}
	}) {
		return
	}
	if !t.Run("an entry older than seven days is dropped", func(t *testing.T) {
		id := model.NewAccountID()
		j.NoteSync(id, "mail", "imap.bad", model.FailureRefused)
		c.move(8 * 24 * time.Hour)
		j.NoteSync(id, "calendar", "", model.FailureNone)
		if got := brief(entriesOf(t, j, id)); got != "calendar:" {
			t.Fatalf("entries %v", got)
		}
	}) {
		return
	}
	if !t.Run("past the cap only the newest are kept", func(t *testing.T) {
		capped := New(Config{Store: st, Now: c.Now, MaxEntries: 5})
		id := model.NewAccountID()
		for i := range 7 {
			c.move(time.Millisecond)
			capped.NoteSend(id, "smtp.rejected."+strconv.Itoa(i), model.FailureRefused)
		}
		list, err := capped.Entries(ctx, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 5 || list[0].Code != "smtp.rejected.6" || list[4].Code != "smtp.rejected.2" {
			t.Fatalf("%d entries, the newest %+v", len(list), list)
		}
	}) {
		return
	}
	if !t.Run("the export names no address or host and shows each protocol's health", func(t *testing.T) {
		a := model.NewAccount(model.NewAccountID(), "jk@example.org", model.Endpoint{Host: "mail.example.org", Port: 993, Security: "tls"},
			model.Endpoint{Host: "mail.example.org", Port: 465, Security: "tls"})
		a.DisplayName = "Göran Ekström"
		if err := st.SaveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		other := newAccount(t, st, "anna@example.org")
		failed := &mail.SyncError{Kind: mail.KindIMAP, Err: &imap.Error{Kind: imap.KindAuthenticationFailed,
			Text: "jk@example.org is not known on mail.example.org"}}
		ej := New(Config{Store: st, Now: c.Now, Version: "1.2.3", System: "darwin arm64", LastError: func(id model.AccountID) error {
			if id == a.ID {
				return failed
			}
			return nil
		}})
		ej.NoteSync(a.ID, "mail", failed.Code(), model.FailureSignIn)
		ej.NoteSync(other.ID, "calendar", "dav.status.401", model.FailurePassing)
		ej.NoteSync(other.ID, "contacts", "", model.FailureNone)
		ej.NoteSend(other.ID, "", model.FailureNone)
		ej.NoteSend(a.ID, "smtp.recipient_rejected.550", model.FailureRefused)
		text := export(t, ej)
		lowered := strings.ToLower(text)
		for _, leaked := range []string{"jk@example.org", "mail.example.org", "göran", "ekström", "andersson", "imap.example.org",
			"smtp.example.org", "calendar.example.org", "contacts.example.net", "not known", string(a.ID), string(other.ID)} {
			if strings.Contains(lowered, leaked) {
				t.Errorf("%q is in the export:\n%s", leaked, text)
			}
		}
		na, no := numberOf(t, text, a.ID), numberOf(t, text, other.ID)
		for _, want := range []string{"imap.authentication_failed", "account " + na + ": imap.authentication_failed", "Version: 1.2.3",
			"System: darwin arm64", "sync account " + na + " mail imap.authentication_failed",
			"send account " + na + " smtp.recipient_rejected.550", "sync account " + no + " calendar dav.status.401 passing",
			"send account " + no + " ok"} {
			if !strings.Contains(text, want) {
				t.Errorf("%q is not in the export:\n%s", want, text)
			}
		}
		problems, summary, journal := strings.Index(text, "Sync problems:"), strings.Index(text, "Summary:"), strings.Index(text, "Journal:")
		if problems < 0 || problems > summary || summary > journal {
			t.Errorf("out of order:\n%s", text)
		}

		// The summary shows each protocol's health, with the failures counted, and heals.
		h := newAccount(t, st, "health@example.org")
		ok1 := c.Now()
		ej.NoteSync(h.ID, "mail", "", model.FailureNone)
		c.move(time.Minute)
		ej.NoteSync(h.ID, "mail", "imap.net.timeout", model.FailurePassing)
		c.move(time.Minute)
		ej.NoteSync(h.ID, "mail", "imap.net.closed", model.FailurePassing)
		c.move(time.Minute)
		ej.NoteSend(h.ID, "smtp.authentication_failed", model.FailureSignIn)
		sum := summaryOf(export(t, ej), h.ID)
		for _, want := range []string{"  mail: last ok " + stamp(ok1) + ", last error imap.net.closed, 2 in a row",
			"  send: never ok, last error smtp.authentication_failed, 1 in a row"} {
			if !strings.Contains(sum, want) {
				t.Errorf("%q is not in the summary:\n%s", want, sum)
			}
		}
		if strings.Contains(sum, "  calendar:") {
			t.Errorf("a protocol with no entries is in the summary:\n%s", sum)
		}
		c.move(time.Minute)
		ej.NoteSync(h.ID, "mail", "", model.FailureNone)
		if sum := summaryOf(export(t, ej), h.ID); !strings.Contains(sum, "  mail: ok "+stamp(c.Now())) {
			t.Errorf("the mail healed is not in the summary:\n%s", sum)
		}
	}) {
		return
	}
	if !t.Run("an account is named by fingerprint and kind, a removed one by fingerprint alone", func(t *testing.T) {
		const id = model.AccountID("6f1e2d3c-4b5a-4978-8695-a4b3c2d1e0f9")
		a := model.NewAccount(id, "fp@example.org", model.Endpoint{Host: "imap.example.org", Port: 993},
			model.Endpoint{Host: "smtp.example.org", Port: 465})
		if err := st.SaveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		text := export(t, j)
		if !strings.Contains(text, " 19f1d18a "+string(model.Standard)+"\n") {
			t.Errorf("the account is not named by its fingerprint and provider:\n%s", text)
		}
		if err := st.RemoveAccount(ctx, id); err != nil {
			t.Fatal(err)
		}
		j.NoteSync(id, "mail", "", model.FailureNone)
		text = export(t, j)
		if strings.Contains(text, " 19f1d18a "+string(model.Standard)) {
			t.Errorf("a removed account is in the summary:\n%s", text)
		}
		if !strings.Contains(text, "sync 19f1d18a mail ok") {
			t.Errorf("a removed account's entry is not listed by its fingerprint:\n%s", text)
		}
	}) {
		return
	}
	if !t.Run("the export caps the journal's lines and lists the work running and the queued changes", func(t *testing.T) {
		a := newAccount(t, st, "queue@example.org")
		running := []RunningWork(nil)
		ej := New(Config{Store: st, Now: c.Now, ExportLines: 3, Running: func() []RunningWork { return running }})
		text := export(t, ej)
		at := strings.Index(text, "\nRunning:\n")
		section, _, _ := strings.Cut(text[at+len("\nRunning:\n"):], "\n\n")
		if at < 0 || strings.Contains(section, "account") {
			t.Fatalf("running work listed with none running: %q", section)
		}
		running = []RunningWork{{Account: a.ID, Kind: "fetch_ahead", Folder: 7, Done: 0, Total: 100, Waiting: "connection", For: 20 * time.Minute}}
		text = export(t, ej)
		at = strings.Index(text, "\nRunning:\n")
		line, _, _ := strings.Cut(text[at+len("\nRunning:\n"):], "\n")
		for _, want := range []string{"account " + numberOf(t, text, a.ID), "fetch_ahead", "folder 7", "0 of 100", "1200 s", "connection"} {
			if !strings.Contains(line, want) {
				t.Errorf("%q is not in the running piece's line %q", want, line)
			}
		}
		// The summary is made from every entry, the listing only from the newest three.
		for range 5 {
			c.move(time.Second)
			ej.NoteSend(a.ID, "", model.FailureNone)
		}
		c.move(time.Second)
		ej.NoteSend(a.ID, "smtp.net", model.FailurePassing)
		text = export(t, ej)
		n := numberOf(t, text, a.ID)
		if got := strings.Count(text, " send account "+n+" "); got != 3 {
			t.Errorf("%d journal lines, want 3", got)
		}
		if sum := summaryOf(text, a.ID); !strings.Contains(sum, "  send: last ok "+stamp(c.Now().Add(-time.Second))+", last error smtp.net, 1 in a row") {
			t.Errorf("the summary:\n%s", sum)
		}

		// Queued changes: how many, since when, the most tries and that one's code; never what they change.
		for _, name := range []string{"Secret Project", "Secret Plans"} {
			if _, err := st.CreateFolder(ctx, a.ID, name, name, nil, ""); err != nil {
				t.Fatal(err)
			}
		}
		queued, err := st.Pending(ctx, a.ID, 10)
		if err != nil || len(queued) != 2 || queued[0].QueuedAt.IsZero() {
			t.Fatalf("%+v %v", queued, err)
		}
		for range 3 {
			if _, err := st.Fail(ctx, queued[1].ID, "imap.no.overquota"); err != nil {
				t.Fatal(err)
			}
		}
		q := standing(t, st, a.ID, "mail")
		if q.Count != 2 || !q.Oldest.Equal(queued[0].QueuedAt) || q.Attempts != 3 || q.Code != "imap.no.overquota" {
			t.Errorf("the mail's queue stands as %+v", q)
		}
		if text := export(t, ej); strings.Contains(strings.ToLower(text), "secret") {
			t.Errorf("a folder's name is in the export:\n%s", text)
		}
	}) {
		return
	}
	if !t.Run("a sync whose server refuses with an address is journalled as its code alone", func(t *testing.T) {
		host, port := refusingServer(t)
		plain := string(lineconn.PlainLoopbackOnly)
		a := model.NewAccount(model.NewAccountID(), "jk@example.org", model.Endpoint{Host: host, Port: port, Security: plain},
			model.Endpoint{Host: host, Port: port, Security: plain})
		if err := st.SaveAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
		secrets := &fake.Secrets{}
		if err := secrets.Set(accounts.PasswordKey(a.ID), model.NewSecret("pw")); err != nil {
			t.Fatal(err)
		}
		cj := New(Config{Store: st, Now: time.Now})
		coord := mail.NewCoordinator(mail.CoordinatorConfig{
			Store: st, Accounts: &accounts.Service{Store: st, Secrets: secrets, Providers: accounts.NewRegistry(accounts.Standard{})},
			Journal: cj, SyncJournal: cj, ActionDelay: time.Hour, PollInterval: time.Hour,
		})
		t.Cleanup(coord.Stop)
		coord.RefreshAll(ctx)
		got := entriesOf(t, cj, a.ID)
		if brief(got) != "mail:imap.authentication_failed" {
			t.Fatalf("entries %v", brief(got))
		}
		if !errors.Is(coord.LastError(a.ID), &mail.SyncError{Kind: mail.KindIMAP}) {
			t.Fatalf("the sync did not fail on the server: %v", coord.LastError(a.ID))
		}
	}) {
		return
	}
	t.Run("a note the store cannot keep is logged", func(t *testing.T) {
		failures := logs.New()
		cj := New(Config{Store: st, Now: time.Now, Log: failures.Logger()})
		_ = st.Close()
		cj.NoteSend("a1", "smtp.refused", model.FailureRefused)
		if n := failures.Count(); n != 1 {
			t.Errorf("%d failures logged for one note not kept", n)
		}
	})
}

// A sync that Graph refuses for a request of ours is a fault of ours, told once an hour (a send it refuses is the owner's, never);
// a permission refused is told too; everything of the user's side and the network is not.
func TestJournalTellsFaultsOfOurs(t *testing.T) {
	var told []string
	c := &clock{now: start}
	j := New(Config{Store: openStore(t), Now: c.Now,
		Fault: fault.New(fault.Config{Now: c.Now, Told: func(k, _ string) bool { told = append(told, k); return true }})})
	id := model.NewAccountID()
	kinds := func() []string {
		out := told
		told = nil
		return out
	}
	graphErr := func(e *graph.Error) string { return "graph." + failure.GraphCode(e) }
	for name, c2 := range map[string]struct {
		err  *graph.Error
		want []string
	}{
		"a 400":          {&graph.Error{Kind: graph.KindStatus, Status: 400}, []string{"graph.request"}},
		"malformed":      {&graph.Error{Kind: graph.KindMalformed}, []string{"graph.request"}},
		"a 403":          {&graph.Error{Kind: graph.KindForbidden}, []string{"graph.forbidden"}},
		"a 500":          {&graph.Error{Kind: graph.KindStatus, Status: 500}, nil},
		"a 401":          {&graph.Error{Kind: graph.KindUnauthorized}, nil},
		"a throttle":     {&graph.Error{Kind: graph.KindThrottled, Status: 429}, nil},
		"the network":    {&graph.Error{Kind: graph.KindNet}, nil},
		"a missing item": {&graph.Error{Kind: graph.KindNotFound}, nil},
	} {
		c.move(fault.Every)
		j.NoteSync(id, "mail", graphErr(c2.err), model.FailureRefused)
		if got := kinds(); !slices.Equal(got, c2.want) {
			t.Errorf("sync, %s: told %v, want %v", name, got, c2.want)
		}
		// A send Graph refuses is the owner's (a mistyped recipient, no right to send as), whatever its status.
		c.move(fault.Every)
		j.NoteSend(id, graphErr(c2.err), model.FailureRefused)
		if got := kinds(); len(got) != 0 {
			t.Errorf("send, %s: told %v, a refused send is the owner's", name, got)
		}
	}
	c.move(fault.Every)
	for _, code := range []string{"imap.status.400", "dav.status.400", "dav.malformed", "smtp.rejected", ""} {
		j.NoteSync(id, "mail", code, model.FailureRefused)
	}
	if got := kinds(); len(got) != 0 {
		t.Errorf("another protocol's failure told %v", got)
	}
	j.NoteSync(id, "mail", "graph.status.400", model.FailureRefused)
	j.NoteSync(id, "calendar", "graph.status.400", model.FailureRefused)
	if got := kinds(); !slices.Equal(got, []string{"graph.request"}) {
		t.Errorf("a repeat within the hour: told %v", got)
	}
}
