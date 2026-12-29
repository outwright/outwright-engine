// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/sieve"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/fakes/sieveserver"
	"github.com/outwright/outwright-engine/model"
)

// vacationSieve is a ManageSieve server that takes automatic replies with a period.
var vacationSieve = []string{"fileinto", "vacation", "date", "relational"}

// repliesOn is the harness's account with a fake ManageSieve on its IMAP host, and the
// coordinator that finds it there.
func repliesOn(t *testing.T, o sieveserver.Options) (*harness, *sieveserver.Server, *Coordinator) {
	t.Helper()
	h := newHarness(t)
	h.imap.AddFolder("Junk", `\Junk`)
	h.synced()
	o.Users = map[string]string{imapserver.User: imapserver.Password}
	srv := sieveserver.Start(t, o)
	h.accounts.TLS.RootCAs = srv.RootCAs()
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) {
		cfg.SievePort = func(model.Account) uint16 { return srv.Port() }
	})
	// Paused, no flush runs behind a change: the test's own are the only ones.
	pause(t, c)
	return h, srv, c
}

// jmapReplies is the harness's account on a fake JMAP server offering o, ManageSieve nowhere.
func jmapReplies(t *testing.T, o jmapserver.Options) (*harness, *jmapserver.Server, *Coordinator) {
	t.Helper()
	h := newHarness(t)
	srv := jmapserver.New(t, o)
	srv.AcceptPassword(imapserver.User, imapserver.Password)
	h.accounts.JMAPHost = func(model.Account) string { return srv.URL() }
	h.account.MailVia = model.MailViaJMAP
	must(t, h.store.SaveAccount(ctx(), h.account))
	port := closedPort(t)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.SievePort = func(model.Account) uint16 { return port } })
	pause(t, c)
	return h, srv, c
}

func repliesOf(t *testing.T, c *Coordinator, account model.AccountID) model.AutoReplies {
	t.Helper()
	got, err := c.AutoReplies().Get(ctx(), string(account))
	must(t, err)
	return got
}

// setAndFlush sets the account's automatic replies and writes them to its server.
func setAndFlush(t *testing.T, c *Coordinator, a model.Account, s model.AutoReplySetting) {
	t.Helper()
	must(t, c.AutoReplies().Set(ctx(), string(a.ID), s))
	must(t, c.AutoReplies().Flush(ctx(), a))
}

// activeScript is the user's active script on the fake.
func activeScript(srv *sieveserver.Server) string {
	content, _ := srv.Script(imapserver.User, srv.Active(imapserver.User))
	return content
}

// TestAutomaticReplies is the owner's automatic replies kept on the server: where they can be kept
// (a JMAP Sieve script or VacationResponse, ManageSieve, Graph) is looked for in order, a setting is
// written into the script beside the blocked senders and the owner's own rules, one set elsewhere
// replaces ours and is told, a refusal rolls the setting back, and the owner is told when a period
// ends.
func TestAutomaticReplies(t *testing.T) {
	t.Parallel()
	if !t.Run("where replies can be kept is looked for in order, and a silent or refusing server decides nothing", func(t *testing.T) {
		path := func(t *testing.T, c *Coordinator, a model.Account) model.AutoReplyPath {
			t.Helper()
			must(t, c.AutoReplies().Flush(ctx(), a))
			return repliesOf(t, c, a.ID).Path
		}
		jh, _, jc := jmapReplies(t, jmapserver.Options{Sieve: true, Vacation: true})
		if p := path(t, jc, jh.account); p != model.AutoReplyPathJMAPSieve {
			t.Errorf("jmap sieve: path %q", p)
		}
		vh, _, vc := jmapReplies(t, jmapserver.Options{Vacation: true})
		if p := path(t, vc, vh.account); p != model.AutoReplyPathJMAPVacation {
			t.Errorf("jmap vacation response: path %q", p)
		}
		mh, _, mc := repliesOn(t, sieveserver.Options{Sieve: vacationSieve})
		if p := path(t, mc, mh.account); p != model.AutoReplyPathManageSieve || !repliesOf(t, mc, mh.account.ID).CanSchedule {
			t.Errorf("managesieve with vacation: path %q", p)
		}
		nh, _, nc := repliesOn(t, sieveserver.Options{Sieve: []string{"fileinto"}})
		if p := path(t, nc, nh.account); p != model.AutoReplyPathNone {
			t.Errorf("managesieve without vacation: path %q", p)
		}
		g := newGraphMail(t)
		if p := path(t, g.c, g.account); p != model.AutoReplyPathGraph {
			t.Errorf("graph: path %q", p)
		}
		lh := newHarness(t)
		port := closedPort(t)
		lc, _ := lh.coordinator(func(cfg *CoordinatorConfig) { cfg.SievePort = func(model.Account) uint16 { return port } })
		if p := path(t, lc, lh.account); p != model.AutoReplyPathNone {
			t.Errorf("nothing listening: path %q", p)
		}
		sh := newHarness(t)
		silent, accepted := silentListener(t)
		sc, _ := sh.coordinator(func(cfg *CoordinatorConfig) { cfg.SievePort = func(model.Account) uint16 { return silent } })
		if err := givenUp(t, accepted, func(waiting context.Context) error { return sc.AutoReplies().Flush(waiting, sh.account) }); err == nil {
			t.Error("a silent server decided a path")
		}
		if p := repliesOf(t, sc, sh.account.ID).Path; p != model.AutoReplyPathUndecided {
			t.Errorf("silent: path %q", p)
		}
		// A sign-in ManageSieve refuses (a wrong password being fixed) decides nothing.
		rh := newHarness(t)
		refusing := sieveserver.Start(t, sieveserver.Options{Sieve: vacationSieve, Users: map[string]string{imapserver.User: "another"}})
		rh.accounts.TLS.RootCAs = refusing.RootCAs()
		rc, _ := rh.coordinator(func(cfg *CoordinatorConfig) { cfg.SievePort = func(model.Account) uint16 { return refusing.Port() } })
		if err := rc.AutoReplies().Flush(ctx(), rh.account); err == nil {
			t.Error("a refused sign-in decided the path")
		}
		if p := repliesOf(t, rc, rh.account.ID).Path; p != model.AutoReplyPathUndecided {
			t.Errorf("refused sign-in: path %q", p)
		}
		// The look the blocked senders took at a ManageSieve that refuses STARTTLS is shared.
		th, tsrv, tc := repliesOn(t, sieveserver.Options{Sieve: vacationSieve, NoStartTLS: true})
		must(t, tc.Blocks().Flush(ctx(), th.account))
		seen := tsrv.Connections()
		if seen == 0 {
			t.Fatal("the blocks never looked")
		}
		must(t, tc.AutoReplies().Flush(ctx(), th.account))
		if tsrv.Connections() != seen || repliesOf(t, tc, th.account.ID).Path != model.AutoReplyPathNone {
			t.Errorf("the replies looked again: %d connections, %d before", tsrv.Connections(), seen)
		}
	}) {
		return
	}

	if !t.Run("a setting is written as a region of Outwright's script, kept beside the blocked senders, turned off, and needs a message", func(t *testing.T) {
		h, srv, c := repliesOn(t, sieveserver.Options{Sieve: vacationSieve})
		h.account.Addresses = []model.SenderAddress{{Email: "alias@example.org"}}
		must(t, h.store.SaveAccount(ctx(), h.account))
		on := model.AutoReplySetting{Enabled: true, Message: "Away until Monday.",
			Start: fixedNow.Add(-time.Hour), End: fixedNow.Add(72 * time.Hour)}
		setAndFlush(t, c, h.account, on)
		if srv.Active(imapserver.User) != "outwright" {
			t.Fatalf("active %q", srv.Active(imapserver.User))
		}
		v, ok := sieve.ReadVacation(activeScript(srv))
		if !ok || v.Message != on.Message || !v.Start.Equal(on.Start) || !v.End.Equal(on.End) ||
			!strings.Contains(strings.Join(v.Addresses, ","), "alias@example.org") || v.From != h.account.Email {
			t.Fatalf("the region holds %+v (%v)", v, ok)
		}
		if got := repliesOf(t, c, h.account.ID); !got.Enabled || got.Message != on.Message {
			t.Fatalf("held %+v", got)
		}
		setAndFlush(t, c, h.account, model.AutoReplySetting{Message: on.Message})
		if _, ok := srv.Script(imapserver.User, "outwright"); ok {
			t.Fatal("Outwright's own script stayed with nothing in it")
		}
		if got := repliesOf(t, c, h.account.ID); got.Message != on.Message {
			t.Fatalf("off kept no message for next time: %+v", got)
		}
		// With blocked senders in Outwright's script, turning the replies off leaves it.
		block(t, h.store, h.account.ID, blockedA, fixedNow)
		must(t, c.Blocks().Flush(ctx(), h.account))
		setAndFlush(t, c, h.account, on)
		setAndFlush(t, c, h.account, model.AutoReplySetting{Message: on.Message})
		if got := sieve.Blocked(activeScript(srv)); len(got) != 1 || got[0] != blockedA {
			t.Fatalf("the blocks went with the replies: %q", activeScript(srv))
		}
		if err := c.AutoReplies().Set(ctx(), string(h.account.ID), model.AutoReplySetting{Enabled: true, Message: " \n"}); err == nil {
			t.Fatal("an empty reply was taken")
		}
		// The owner is told while the period stands, and not at its end.
		now := fixedNow
		var mu sync.Mutex
		clocked, _ := h.coordinator(func(cfg *CoordinatorConfig) {
			cfg.Now = func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			}
		})
		end := fixedNow.Add(time.Hour)
		must(t, h.store.SettleAutoReplies(ctx(), string(h.account.ID), model.AutoReplies{AutoReplySetting: model.AutoReplySetting{
			Enabled: true, Start: fixedNow.Add(-time.Hour), End: end}, Path: model.AutoReplyPathManageSieve}, nil))
		items, err := clocked.AutoReplies().Attention(ctx(), h.account.ID)
		must(t, err)
		if len(items) != 1 || items[0].ID != AttentionAutoRepliesOn || !items[0].At.Equal(end) {
			t.Fatalf("before the end %+v", items)
		}
		mu.Lock()
		now = end
		mu.Unlock()
		if items, _ := clocked.AutoReplies().Attention(ctx(), h.account.ID); len(items) != 0 {
			t.Fatalf("at the end %+v", items)
		}
	}) {
		return
	}

	if !t.Run("the blocks and the replies share the owner's script, and a vacation set there by another replaces ours", func(t *testing.T) {
		h, srv, c := repliesOn(t, sieveserver.Options{Sieve: vacationSieve})
		// The owner's own rules, with no reply of their own (one would be another app's).
		srv.SetScript(imapserver.User, "main", "require [\"fileinto\"];\r\nif header :contains \"subject\" \"x\" { fileinto \"X\"; }\r\n", true)
		block(t, h.store, h.account.ID, blockedA, fixedNow)
		must(t, c.AutoReplies().Set(ctx(), string(h.account.ID), model.AutoReplySetting{Enabled: true, Message: "Away"}))
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		wg.Go(func() { errs <- c.Blocks().Flush(ctx(), h.account) })
		wg.Go(func() { errs <- c.AutoReplies().Flush(ctx(), h.account) })
		wg.Wait()
		close(errs)
		for err := range errs {
			must(t, err)
		}
		script := activeScript(srv)
		if _, ok := sieve.ReadVacation(script); !ok || len(sieve.Blocked(script)) != 1 {
			t.Fatalf("one region lost: %q", script)
		}
		srv.SetScript(imapserver.User, "main", activeScript(srv)+"vacation \"Theirs\";\n", true)
		must(t, c.AutoReplies().Flush(ctx(), h.account))
		script = activeScript(srv)
		if _, ok := sieve.ReadVacation(script); ok || !strings.Contains(script, "Theirs") {
			t.Fatalf("ours stayed, or theirs went: %q", script)
		}
		got := repliesOf(t, c, h.account.ID)
		if !got.SetElsewhere || !got.ReplacedByOther || got.Enabled {
			t.Fatalf("held %+v", got)
		}
		// While theirs stands, an owner's change is not written.
		setAndFlush(t, c, h.account, model.AutoReplySetting{Enabled: true, Message: "Ours again"})
		if _, ok := sieve.ReadVacation(activeScript(srv)); ok {
			t.Fatal("ours was written beside theirs")
		}
	}) {
		return
	}

	if !t.Run("a change queued for a server out of reach is not hidden by a refresh of the server's state", func(t *testing.T) {
		h := newHarness(t)
		h.imap.AddFolder("Junk", `\Junk`)
		h.synced()
		srv := sieveserver.Start(t, sieveserver.Options{Sieve: vacationSieve,
			Users: map[string]string{imapserver.User: imapserver.Password}})
		h.accounts.TLS.RootCAs = srv.RootCAs()
		silent, accepted := silentListener(t)
		port := srv.Port()
		var mu sync.Mutex
		c, _ := h.coordinator(func(cfg *CoordinatorConfig) {
			cfg.SievePort = func(model.Account) uint16 {
				mu.Lock()
				defer mu.Unlock()
				return port
			}
		})
		setAndFlush(t, c, h.account, model.AutoReplySetting{Enabled: true, Message: "Away"})
		c.Wait()
		// Paused, no flush runs behind the change: the one the test makes is the only one.
		pause(t, c)
		mu.Lock()
		port = silent
		mu.Unlock()
		must(t, c.AutoReplies().Set(ctx(), string(h.account.ID), model.AutoReplySetting{Message: "Away"}))
		if err := givenUp(t, accepted, func(waiting context.Context) error { return c.AutoReplies().Flush(waiting, h.account) }); err == nil {
			t.Fatal("a silent server took the change")
		}
		if got := repliesOf(t, c, h.account.ID); got.Enabled {
			t.Fatalf("the server's state hid the owner's change: %+v", got)
		}
	}) {
		return
	}

	if !t.Run("a server that refuses the setting has it rolled back and not retried; an account found with none looks again after a day", func(t *testing.T) {
		h, srv, c := repliesOn(t, sieveserver.Options{Sieve: vacationSieve, RefuseCheck: true})
		setAndFlush(t, c, h.account, model.AutoReplySetting{Enabled: true, Message: "Away"})
		got := repliesOf(t, c, h.account.ID)
		if got.Enabled || got.Refused == "" || srv.Active(imapserver.User) != "" {
			t.Fatalf("after the refusal %+v", got)
		}
		if _, queued, _ := h.store.AutoReplyChange(ctx(), string(h.account.ID)); queued {
			t.Fatal("the refused change is retried")
		}
		jh, jsrv, jc := jmapReplies(t, jmapserver.Options{Vacation: true})
		jsrv.RefuseVacation()
		setAndFlush(t, jc, jh.account, model.AutoReplySetting{Enabled: true, Message: "Away"})
		if got := repliesOf(t, jc, jh.account.ID); got.Enabled || got.Refused == "" {
			t.Fatalf("after the VacationResponse's refusal %+v", got)
		}
		nh, _, nc := repliesOn(t, sieveserver.Options{Sieve: vacationSieve})
		id := string(nh.account.ID)
		must(t, nh.store.SetAutoReplyPath(ctx(), id, model.AutoReplyPathNone))
		must(t, nh.store.SettleAutoReplies(ctx(), id, model.AutoReplies{ReadAt: fixedNow}, nil))
		if p := repliesOf(t, nc, nh.account.ID).Path; p != model.AutoReplyPathNone {
			t.Fatalf("read just now: path %q", p)
		}
		stale := model.AutoReplies{}
		stale.ReadAt = fixedNow.Add(-25 * time.Hour)
		must(t, nh.store.SettleAutoReplies(ctx(), id, stale, nil))
		_ = repliesOf(t, nc, nh.account.ID)
		must(t, nc.AutoReplies().Flush(ctx(), nh.account))
		if p := repliesOf(t, nc, nh.account.ID).Path; p != model.AutoReplyPathManageSieve {
			t.Fatalf("a day on: path %q", p)
		}
	}) {
		return
	}

	if !t.Run("over JMAP a reply set in webmail is told and takes ours out, and its HTML survives a switch off and on", func(t *testing.T) {
		h, srv, c := jmapReplies(t, jmapserver.Options{Sieve: true, Vacation: true})
		setAndFlush(t, c, h.account, model.AutoReplySetting{Enabled: true, Message: "Ours"})
		srv.SetVacation(map[string]any{"isEnabled": true, "textBody": "Set in webmail"})
		must(t, c.AutoReplies().Flush(ctx(), h.account))
		for _, s := range srv.SieveScripts(imapserver.User) {
			if _, ok := sieve.ReadVacation(s.Content); ok {
				t.Fatalf("ours stayed beside the webmail's: %q", s.Content)
			}
		}
		got := repliesOf(t, c, h.account.ID)
		if got.Path != model.AutoReplyPathJMAPSieve || !got.SetElsewhere || !got.ReplacedByOther || !got.Enabled {
			t.Fatalf("held %+v", got)
		}
		items, err := c.AutoReplies().Attention(ctx(), h.account.ID)
		must(t, err)
		if len(items) != 1 || items[0].ID != AttentionAutoRepliesElsewhere {
			t.Fatalf("attention %+v", items)
		}
		vh, vsrv, vc := jmapReplies(t, jmapserver.Options{Vacation: true})
		vsrv.SetVacation(map[string]any{"isEnabled": true, "textBody": "Away\r\nBack soon", "htmlBody": "<p>Away</p>"})
		must(t, vc.AutoReplies().Flush(ctx(), vh.account))
		off := repliesOf(t, vc, vh.account.ID).AutoReplySetting
		off.Enabled = false
		setAndFlush(t, vc, vh.account, off)
		if held := vsrv.Vacation(imapserver.User); held["htmlBody"] != "<p>Away</p>" {
			t.Fatalf("held %v", held)
		}
	}) {
		return
	}

	t.Run("over Graph the reply keeps HTML it did not edit, has an audience only for a work account, is refused or needs a sign-in", func(t *testing.T) {
		g := newGraphMail(t)
		pause(t, g.c)
		g.graph.SetAutomaticReplies(map[string]any{"status": "alwaysEnabled", "internalReplyMessage": "<p><b>Away</b></p>"})
		must(t, g.c.AutoReplies().Flush(ctx(), g.account))
		got := repliesOf(t, g.c, g.account.ID)
		if !got.Enabled || got.Message != "Away" {
			t.Fatalf("read %+v", got)
		}
		off := got.AutoReplySetting
		off.Enabled = false
		setAndFlush(t, g.c, g.account, off)
		on := off
		on.Enabled = true
		setAndFlush(t, g.c, g.account, on)
		if held := g.graph.AutomaticReplies(); held["internalReplyMessage"] != "<p><b>Away</b></p>" || held["status"] != "alwaysEnabled" {
			t.Fatalf("held %v", held)
		}
		on.Message = "Back on <Monday>\nSee you"
		setAndFlush(t, g.c, g.account, on)
		if held := g.graph.AutomaticReplies(); held["internalReplyMessage"] != "Back on &lt;Monday&gt;<br>See you" {
			t.Fatalf("held %v", held["internalReplyMessage"])
		}
		work := newGraphMail(t)
		pause(t, work.c)
		work.account.Tenant = "contoso-tenant"
		must(t, work.store.SaveAccount(ctx(), work.account))
		must(t, work.c.AutoReplies().Flush(ctx(), work.account))
		if got := repliesOf(t, work.c, work.account.ID); !got.CanAudience {
			t.Fatalf("a work account has no audience: %+v", got)
		}
		setAndFlush(t, work.c, work.account, model.AutoReplySetting{Enabled: true, Message: "In", Audience: model.AutoReplyAudienceOrganization})
		if held := work.graph.AutomaticReplies(); held["externalAudience"] != "none" {
			t.Fatalf("held %v", held)
		}
		setAndFlush(t, work.c, work.account, model.AutoReplySetting{Enabled: true, Message: "In", Audience: model.AutoReplyAudienceAll, ExternalMessage: "Out"})
		if held := work.graph.AutomaticReplies(); held["externalAudience"] != "all" || held["externalReplyMessage"] != "Out" {
			t.Fatalf("held %v", held)
		}
		work.graph.SetAutomaticReplies(map[string]any{"externalAudience": "contactsOnly"})
		must(t, work.c.AutoReplies().Flush(ctx(), work.account))
		kept := repliesOf(t, work.c, work.account.ID)
		kept.Enabled = false
		setAndFlush(t, work.c, work.account, kept.AutoReplySetting)
		if held := work.graph.AutomaticReplies(); held["externalAudience"] != "contactsOnly" {
			t.Fatalf("contacts only was not kept: %v", held)
		}
		personal := newGraphMail(t)
		pause(t, personal.c)
		personal.account.Tenant = graphConsumerTenant
		must(t, personal.store.SaveAccount(ctx(), personal.account))
		must(t, personal.c.AutoReplies().Flush(ctx(), personal.account))
		if got := repliesOf(t, personal.c, personal.account.ID); got.CanAudience {
			t.Fatalf("a personal account has an audience: %+v", got)
		}
		if err := personal.c.AutoReplies().Set(ctx(), string(personal.account.ID), model.AutoReplySetting{Enabled: true,
			Audience: model.AutoReplyAudienceOrganization}); err == nil {
			t.Fatal("a personal account took an audience")
		}
		refusing := newGraphMail(t)
		pause(t, refusing.c)
		must(t, refusing.c.AutoReplies().Flush(ctx(), refusing.account))
		refusing.graph.RefuseAutoReplies()
		setAndFlush(t, refusing.c, refusing.account, model.AutoReplySetting{Enabled: true, Message: "Away"})
		if got := repliesOf(t, refusing.c, refusing.account.ID); got.Enabled || got.Refused == "" {
			t.Fatalf("after the refusal %+v", got)
		}
		w := newGraphMail(t)
		pause(t, w.c)
		w.graph.DenyMailboxSettings()
		must(t, w.c.AutoReplies().Flush(ctx(), w.account))
		if got := repliesOf(t, w.c, w.account.ID); got.Path != model.AutoReplyPathGraph || !got.NeedsSignIn {
			t.Fatalf("held %+v", got)
		}
	})
}
