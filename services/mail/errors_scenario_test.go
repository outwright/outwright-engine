// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"encoding/base64"
	"errors"
	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/dav"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/failure"
	"github.com/outwright/outwright-engine/services/syncerr"
)

// refreshAll refreshes every account through the coordinator, as the app's refresh does, and is
// the code the account's mail failed with ("" for none).
func (g *graphMail) refreshAll() string {
	g.t.Helper()
	g.c.RefreshAll(ctx())
	if err := g.c.LastError(g.account.ID); err != nil {
		return asSync(err).Code()
	}
	return ""
}

// lastNoted is the class of the last mail sync the coordinator noted in its journal.
func (g *graphMail) lastNoted() model.FailureClass {
	g.t.Helper()
	classes := g.r.noteClasses()
	if len(classes) == 0 {
		g.t.Fatal("no sync noted")
	}
	return classes[len(classes)-1]
}

// davOf names the DAV failures of the codes' test as a calendar's.
type davOf struct{}

func (davOf) SyncOf() string { return "calendar" }

// TestAFailureIsNamedAndClassedByWhatItWas is how a failure of the mail service says what it was:
// a code that names the case and keeps what tells two refusals apart but nothing a server or a
// message said, the class that says how it stands (passing, refused, sign-in, the owner's), and
// what each protocol's failure comes to when the coordinator notes it.
func TestAFailureIsNamedAndClassedByWhatItWas(t *testing.T) {
	t.Parallel()
	if !t.Run("a code names the failure from the outermost case to the innermost", func(t *testing.T) {
		for _, c := range []struct {
			err  *SyncError
			code string
		}{
			{&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet, Net: lineconn.ErrTimeout}}, "imap.net.timeout"},
			{&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNet, Net: errors.New("x")}}, "imap.net.io"},
			{&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Text: "a@b.example secret"}}, "imap.no"},
			{&SyncError{Kind: KindIMAP, Err: imap.ErrAuthenticationFailed}, "imap.authentication_failed"},
			{&SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindRejected, Code: 550, Text: "no such user bo@example.org"}}, "smtp.rejected.550"},
			{&SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindRecipientRejected, Code: 550, Recipient: "bo@example.org"}}, "smtp.recipient_rejected.550"},
			{ErrNoPassword, "no_password"},
			{ErrNoSuchFolder, "store.no_such_folder"},
			{ErrActionAbandoned, "action_abandoned"},
		} {
			if got := c.err.Code(); got != c.code {
				t.Errorf("%s: code %q", c.code, got)
			}
			if msg := c.err.Error(); strings.Contains(msg, "example") || strings.Contains(msg, "secret") {
				t.Errorf("%s: %q carries server text", c.code, msg)
			}
		}
	}) {
		return
	}

	if !t.Run("a code keeps what tells refusals apart, never what the server said, and a 5xx with a status is refused for good", func(t *testing.T) {
		dav403 := func(condition string) *SyncError {
			return &SyncError{Kind: KindDAV, Area: AreaCalendar, Err: &syncerr.Error[davOf]{Kind: syncerr.KindDAV,
				Err: &dav.Error{Kind: dav.KindStatus, Status: 403, Condition: condition}}}
		}
		for _, c := range []struct {
			a, b *SyncError
			head string
		}{
			{&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Code: "OVERQUOTA", Text: "bo@example.org"}},
				&SyncError{Kind: KindIMAP, Err: &imap.Error{Kind: imap.KindNo, Code: "NOPERM"}}, "imap.no"},
			{&SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindRecipientRejected, Code: 550, Status: "5.1.1", Text: "bo@example.org"}},
				&SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindRecipientRejected, Code: 550, Status: "5.7.1"}}, "smtp.recipient_rejected.550"},
			{&SyncError{Kind: KindJMAP, Err: &jmap.HTTPError{Status: 400, Problem: "limit"}},
				&SyncError{Kind: KindJMAP, Err: &jmap.HTTPError{Status: 400, Problem: "not_request"}}, "jmap.status.400"},
			{dav403("need-privileges"), dav403("valid-calendar-data"), "dav.status.403"},
		} {
			a, b := c.a.Code(), c.b.Code()
			if a == b || !strings.HasPrefix(a, c.head+".") || !strings.HasPrefix(b, c.head+".") {
				t.Errorf("%s: %q and %q", c.head, a, b)
			}
			for _, code := range []string{a, b} {
				if code != strings.ToLower(code) || strings.Contains(code, "example") || strings.ContainsAny(code, " @") {
					t.Errorf("%s: %q", c.head, code)
				}
			}
		}
		refused := &SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindRejected, Code: 554, Status: "5.7.1"}}
		if failure.Of(refused) != model.FailureRefused || asksToWait(refused) {
			t.Errorf("%s: %q, asks to wait %v", refused.Code(), failure.Of(refused), asksToWait(refused))
		}
	}) {
		return
	}

	if !t.Run("an error says how it stands and matches its kind and its protocol's error", func(t *testing.T) {
		for _, c := range []struct {
			err   *SyncError
			class model.FailureClass
		}{
			{&SyncError{Kind: KindIMAP, Err: imap.ErrNet}, model.FailurePassing},
			{&SyncError{Kind: KindIMAP, Err: imap.ErrNo}, model.FailurePassing},
			{&SyncError{Kind: KindIMAP, Err: imap.ErrBad}, model.FailureRefused},
			{&SyncError{Kind: KindIMAP, Err: imap.ErrAuthenticationFailed}, model.FailureSignIn},
			{&SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindRecipientRejected, Code: 450}}, model.FailurePassing},
			{&SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindRecipientRejected, Code: 550}}, model.FailureRefused},
			{&SyncError{Kind: KindSMTP, Err: &smtp.Error{Kind: smtp.KindAuthenticationFailed, Code: 535}}, model.FailureSignIn},
			{ErrNoPassword, model.FailureSignIn},
			{ErrActionAbandoned, model.FailureOwner},
			{&SyncError{Kind: KindFolderChangeRefused}, model.FailureRefused},
			{&SyncError{Kind: KindStore}, model.FailurePassing},
			{&SyncError{Kind: KindStore, Detail: DetailDraftUnreadable}, model.FailureRefused},
		} {
			if got := failure.Of(c.err); got != c.class {
				t.Errorf("%s: class %q, want %q", c.err.Code(), got, c.class)
			}
		}
		err := error(&SyncError{Kind: KindIMAP, Err: imap.ErrAuthenticationFailed})
		if !errors.Is(err, imap.ErrAuthenticationFailed) || errors.Is(err, ErrNoPassword) {
			t.Error("matched wrongly")
		}
		if !errors.Is(&SyncError{Kind: KindStore, Detail: DetailNoSuchFolder}, ErrNoSuchFolder) ||
			errors.Is(&SyncError{Kind: KindStore, Detail: DetailNoSuchMessage}, ErrNoSuchFolder) {
			t.Error("store details matched wrongly")
		}
	}) {
		return
	}

	if !t.Run("over Graph a 403 to mail is the owner's, a 401 after the renewal needs a sign-in, a throttle only waits", func(t *testing.T) {
		g := newGraphMail(t)
		g.graph.FailNextWith(graphserver.Failure{Status: 403, Code: "ErrorAccessDenied"})
		if code := g.refreshAll(); code != "graph.mail_blocked" {
			t.Fatalf("failed with %q", code)
		}
		if got := g.lastNoted(); got != model.FailureOwner {
			t.Errorf("a 403 noted as %q", got)
		}
		g.graph.SetAcceptedTokens([]string{})
		if code := g.refreshAll(); code == "" {
			t.Fatal("a refused token worked")
		}
		if state, _, err := g.c.SyncState(ctx(), g.account.ID); err != nil || state != StateSignInNeeded {
			t.Errorf("state %q, %v", state, err)
		}
		if got := g.lastNoted(); got != model.FailureSignIn {
			t.Errorf("a 401 noted as %q", got)
		}
		w := newGraphMail(t)
		for range lasting(http.StatusTooManyRequests) {
			w.graph.FailNext(http.StatusTooManyRequests)
		}
		w.c.RefreshAll(ctx())
		if state, _, err := w.c.SyncState(ctx(), w.account.ID); err != nil || state == StateError {
			t.Errorf("state %q, %v", state, err)
		}
		if got := w.lastNoted(); got != model.FailurePassing {
			t.Errorf("a throttle noted as %q", got)
		}
	}) {
		return
	}

	t.Run("over JMAP an import answered 503 is looked for before it is sent again", func(t *testing.T) {
		j := newJMAPMail(t)
		c, _ := j.coordinator()
		must(t, c.AccountsChanged(ctx()))
		c.RefreshAll(ctx())
		s, _ := c.Syncer(j.account.ID)
		j.enqueue(model.Send(j.localDraft(0, draftData(t, ""), "maybe-taken@example.org")))
		j.srv.AnswerDoneWith("Email/import", http.StatusServiceUnavailable)
		err := s.RunActions(ctx())
		if err == nil {
			t.Fatal("a 503 was taken as an answer")
		}
		if asksToWait(err) || failure.Of(err) != model.FailurePassing {
			t.Errorf("%v read as an ask to wait (%v), class %q", err, asksToWait(err), failure.Of(err))
		}
		j.srv.ForgetRequests()
		must(t, s.RunActions(ctx()))
		asked := j.srv.Requests()
		if i := slices.Index(asked, "Email/import"); i >= 0 && !slices.Contains(asked[:i], "Email/query") {
			t.Errorf("imported again before looking: %v", asked)
		}
		if sent := j.inMailbox("Sent"); len(sent) != 1 {
			t.Errorf("%d copies in Sent", len(sent))
		}
		j.noneLeft()
	})
}

// TestAFolderStillAskedToWait: a folder whose server still asks to wait after every resend leaves
// the account syncing, never synced and never in error, and is synced again on the backoff, not at
// the next poll. The poll's and a network change's requests can wait; the owner's sync's do not.
func TestAFolderStillAskedToWait(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Archive", `\Archive`)
	h.imap.Deliver(mail("filed"), "Archive")
	h.imap.Refuse("SELECT", "Archive", "NO [UNAVAILABLE]", lastingNo)
	comp := &companion{}
	refreshed := make(chan struct{}, 16)
	c, _ := h.coordinator(withCompanion(comp), func(cfg *CoordinatorConfig) {
		cfg.AfterRefresh = append(cfg.AfterRefresh, func(context.Context, model.AccountID) { refreshed <- struct{}{} })
	})
	asked := make(chan time.Duration, 16)
	again := make(chan time.Time)
	c.backoff = func(d time.Duration) <-chan time.Time {
		asked <- d
		return again
	}
	h.start(c)
	wait.Recv(t, "the poll's first pass", refreshed)
	h.idling()
	state := func() string {
		t.Helper()
		s, _, err := c.SyncState(ctx(), h.account.ID)
		must(t, err)
		return s
	}
	if got := state(); got != StateSyncing || c.LastError(h.account.ID) != nil || len(h.rows(model.FolderArchive)) != 0 {
		t.Fatalf("state %q, error %v, %d in Archive: want the account still syncing", got, c.LastError(h.account.ID),
			len(h.rows(model.FolderArchive)))
	}
	if !comp.spaced() {
		t.Error("the poll's calendars were not requests that can wait")
	}
	if d := wait.Recv(t, "the sync to come back", asked); d <= 0 || d > BackoffMax {
		t.Errorf("waits %v", d)
	}
	again <- time.Time{}
	wait.Until(t, "Archive synced on the backoff", func() bool { return len(h.rows(model.FolderArchive)) == 1 && state() == StateSynced })
	wait.Recv(t, "the hooks after the sync that came back", refreshed)

	c.RefreshAll(ctx())
	if comp.spaced() {
		t.Error("the owner's sync was spaced")
	}
	refreshes := comp.count("refresh")
	c.NetworkChanged()
	wait.Until(t, "the calendars synced after the network change", func() bool { return comp.count("refresh") > refreshes })
	if !comp.spaced() {
		t.Error("a network change's calendars were not requests that can wait")
	}
}

// heldWaits are pauses whose clock stands still and whose waits the test lets end: asked is told
// each wait, and letGo ends it and every later one.
type heldWaits struct {
	*retry.Waits
	asked chan time.Duration
	mu    sync.Mutex
	held  []func()
	gone  bool
	now   time.Time
}

func newHeldWaits() *heldWaits {
	h := &heldWaits{asked: make(chan time.Duration, 64), now: fixedNow}
	h.Waits = &retry.Waits{Now: func() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.now }, After: func(d time.Duration, f func()) func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.gone {
			go f()
		} else {
			h.held = append(h.held, f)
			h.asked <- d
		}
		return func() bool { return false }
	}}
	return h
}

// paced has the server name asked to wait once, its pause over, and the next paced request's
// place taken: the one after it waits.
func (h *heldWaits) paced(t *testing.T, name string) {
	t.Helper()
	h.Busy("test", name, "x", "429", 0)
	h.mu.Lock()
	h.now = h.now.Add(time.Minute)
	h.mu.Unlock()
	must(t, h.Pace(ctx(), name))
}

func (h *heldWaits) letGo() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gone = true
	for _, f := range h.held {
		go f()
	}
	h.held = nil
}

// TestASpacedSyncHoldsNoTurn: while a sync nobody waits for waits for its place on a server that
// asked to wait, the owner's own work in the account is answered at once, over IMAP and JMAP.
func TestASpacedSyncHoldsNoTurn(t *testing.T) {
	t.Parallel()
	for _, over := range []string{"IMAP", "JMAP"} {
		h := newHarness(t)
		waits := newHeldWaits()
		t.Cleanup(waits.letGo)
		var server string
		if over == "IMAP" {
			h.imap.Deliver(mail("held"), "INBOX")
			server = net.JoinHostPort(h.account.IMAP.Host, strconv.Itoa(int(h.account.IMAP.Port)))
		} else {
			j := jmapMailOn(t, h)
			j.deliver("Inbox", msg{subject: "held"}.bytes())
			u, err := url.Parse(j.srv.URL())
			must(t, err)
			h.accounts.JMAPHTTP = httpx.New(httpx.Config{Protocol: "jmap", Waits: waits.Waits})
			server = httpx.PauseKey(u, "Basic "+base64.StdEncoding.EncodeToString([]byte(imapserver.User+":"+imapserver.Password)))
		}
		c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.waits = waits.Waits })
		must(t, c.AccountsChanged(ctx()))
		c.RefreshAll(ctx())
		s, ok := c.Syncer(h.account.ID)
		if !ok {
			t.Fatal("no syncer")
		}
		inbox := h.folder(model.FolderInbox).ID
		waits.paced(t, server)
		synced := make(chan error, 1)
		go func() { synced <- s.SyncFolder(retry.Paced(ctx()), inbox) }()
		wait.Recv(t, over+": the sync nobody waits for to be spaced", waits.asked)
		var err error
		wait.Returns(t, over+": the owner's older mail, held behind the spaced sync's turn", func() {
			_, err = s.Older(ctx(), inbox, 1)
		})
		must(t, err)
		waits.letGo()
		must(t, wait.Recv(t, over+": the spaced sync", synced))
	}

	// Over Graph, on the syncer itself.
	g := newGraphMail(t)
	waits := newHeldWaits()
	t.Cleanup(waits.letGo)
	gs := g.own(func(Change) {})
	must(t, gs.SyncFolders(ctx()))
	gs.http = httpx.New(httpx.Config{Protocol: "graph", Waits: waits.Waits})
	inbox := g.folder(model.FolderInbox).ID
	must(t, gs.SyncFolder(ctx(), inbox))
	u, err := url.Parse(g.graph.URL)
	must(t, err)
	waits.paced(t, httpx.PauseKey(u, "Bearer graph-access"))
	synced := make(chan error, 1)
	go func() { synced <- gs.SyncFolder(retry.Paced(ctx()), inbox) }()
	wait.Recv(t, "Graph: the sync nobody waits for to be spaced", waits.asked)
	wait.Returns(t, "Graph: the owner's older mail, held behind the spaced sync's turn", func() {
		_, err = gs.Older(ctx(), inbox, 1)
	})
	must(t, err)
	waits.letGo()
	must(t, wait.Recv(t, "Graph: the spaced sync", synced))
}
