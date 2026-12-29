// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/jmap"
	"github.com/outwright/outwright-engine/adapters/sieve"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/jmapserver"
	"github.com/outwright/outwright-engine/fakes/sieveserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

const blockedC = "c@example.org"

// jmapSieveOn is the harness's account on a fake JMAP server with Sieve, ManageSieve nowhere.
func jmapSieveOn(t *testing.T) (*harness, *jmapserver.Server, *Coordinator) {
	t.Helper()
	h := newHarness(t)
	srv := jmapserver.New(t, jmapserver.Options{Sieve: true})
	srv.AcceptPassword(imapserver.User, imapserver.Password)
	h.accounts.JMAPHost = func(model.Account) string { return srv.URL() }
	h.account.MailVia = model.MailViaJMAP
	must(t, h.store.SaveAccount(ctx(), h.account))
	port := closedPort(t)
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.SievePort = func(model.Account) uint16 { return port } })
	return h, srv, c
}

// TestBlockedSendersReachTheServer is how a blocked sender is kept: the way to keep it is looked
// for in order (a JMAP Sieve script, ManageSieve, a Graph rule, else here), written to the owner's
// own script or Outwright's, merged with what the server holds, and taken off the server again
// when the server cannot keep it.
func TestBlockedSendersReachTheServer(t *testing.T) {
	t.Parallel()
	h, srv, c, r := sieveCoordinator(t, sieveserver.Options{})
	b := c.Blocks()
	account := h.account.ID

	if !t.Run("a block is written to Outwright's own script, answered at once, and taken away with the last unblock", func(t *testing.T) {
		must(t, b.Block(ctx(), string(account), "A@Example.org"))
		if got := blockedOf(t, h.store, account); !slices.Equal(got, []string{blockedA}) {
			t.Fatalf("blocked here %q", got)
		}
		wait.Until(t, "the block to reach the server", func() bool {
			return slices.Equal(serverBlocked(srv, imapserver.User), []string{blockedA})
		})
		list, err := b.List(ctx())
		must(t, err)
		if len(list) != 1 || list[0].Address != blockedA || list[0].Account != string(account) {
			t.Fatalf("list %+v", list)
		}
		if srv.Active(imapserver.User) != "outwright" || pathOf(t, h.store, account) != model.BlockPathManageSieve {
			t.Fatalf("active %q, path %q", srv.Active(imapserver.User), pathOf(t, h.store, account))
		}
		unblock(t, h.store, account, blockedA)
		must(t, b.Flush(ctx(), h.account))
		if _, ok := srv.Script(imapserver.User, "outwright"); ok || srv.Active(imapserver.User) != "" {
			t.Fatalf("Outwright's script is left, active %q", srv.Active(imapserver.User))
		}
	}) {
		return
	}

	if !t.Run("the owner's active script is kept and written into, merged with a list the server holds, and re-read when it changed meanwhile", func(t *testing.T) {
		srv.SetScript(imapserver.User, "main", sieve.Apply(ownerScript, []string{blockedB}, sieve.Target{Junk: "Junk"}), true)
		block(t, h.store, account, blockedA, fixedNow)
		must(t, b.Flush(ctx(), h.account))
		content, _ := srv.Script(imapserver.User, "main")
		if srv.Active(imapserver.User) != "main" || !strings.Contains(content, "vacation :days 1") {
			t.Fatalf("active %q, main %q", srv.Active(imapserver.User), content)
		}
		if _, ok := srv.Script(imapserver.User, "outwright"); ok {
			t.Fatal("a script of Outwright's beside the owner's")
		}
		if got := serverBlocked(srv, imapserver.User); !slices.Equal(got, []string{blockedA, blockedB}) {
			t.Fatalf("blocked on the server %q", got)
		}
		if got := blockedOf(t, h.store, account); !slices.Equal(got, []string{blockedA, blockedB}) {
			t.Fatalf("blocked here %q", got)
		}
		// A change another client makes between the read and the write is read again and merged.
		edited := strings.Replace(content, `"Away"`, `"Back on Monday"`, 1)
		srv.ChangeAfterNextGet(imapserver.User, "main", edited)
		block(t, h.store, account, blockedC, fixedNow)
		must(t, b.Flush(ctx(), h.account))
		content, _ = srv.Script(imapserver.User, "main")
		merged := sieve.Blocked(content)
		slices.Sort(merged)
		if !strings.Contains(content, `"Back on Monday"`) || !slices.Equal(merged, []string{blockedA, blockedB, blockedC}) {
			t.Fatalf("main %q", content)
		}
	}) {
		return
	}

	if !t.Run("a filter editor that drops Outwright's region does not unblock: the list here is written back, and a changed list is told once", func(t *testing.T) {
		srv.SetScript(imapserver.User, "main", ownerScript, true)
		told := len(r.blockedTold())
		must(t, b.Flush(ctx(), h.account))
		if got := blockedOf(t, h.store, account); !slices.Equal(got, []string{blockedA, blockedB, blockedC}) {
			t.Fatalf("blocked here %q", got)
		}
		if got := serverBlocked(srv, imapserver.User); !slices.Equal(got, []string{blockedA, blockedB, blockedC}) {
			t.Fatalf("blocked on the server %q", got)
		}
		// Another device's block on the server comes in and is told; a flush that changes nothing is not.
		srv.SetScript(imapserver.User, "main", sieve.Apply(ownerScript, []string{blockedA, blockedB, blockedC, "d@example.org"}, sieve.Target{Junk: "Junk"}), true)
		must(t, b.Flush(ctx(), h.account))
		after := len(r.blockedTold())
		must(t, b.Flush(ctx(), h.account))
		if after <= told || len(r.blockedTold()) != after {
			t.Fatalf("told %d, then %d, then %d", told, after, len(r.blockedTold()))
		}
	}) {
		return
	}

	if !t.Run("the path is looked for in order and a server that refuses falls back to the engine's, taking the block off first", func(t *testing.T) {
		// A refusing server (the check says no): the block stays here, the server unchanged.
		rh, rsrv, rb := sieveOn(t, sieveserver.Options{RefuseCheck: true})
		block(t, rh.store, rh.account.ID, blockedA, fixedNow)
		must(t, rb.Flush(ctx(), rh.account))
		if p := pathOf(t, rh.store, rh.account.ID); p != model.BlockPathEngine {
			t.Fatalf("a refusing server: path %q", p)
		}
		if _, ok := rsrv.Script(imapserver.User, "outwright"); ok || rsrv.Active(imapserver.User) != "" ||
			!slices.Equal(blockedOf(t, rh.store, rh.account.ID), []string{blockedA}) {
			t.Fatal("the server changed, or the block is not kept here")
		}
		// A server that takes one block and refuses another: the first is taken off, the owner's
		// script back as it was.
		fh, fsrv, fb := sieveOn(t, sieveserver.Options{RefuseContaining: blockedA})
		fsrv.SetScript(imapserver.User, "main", ownerScript, true)
		block(t, fh.store, fh.account.ID, blockedB, fixedNow)
		must(t, fb.Flush(ctx(), fh.account))
		if got := serverBlocked(fsrv, imapserver.User); !slices.Equal(got, []string{blockedB}) {
			t.Fatalf("blocked on the server %q", got)
		}
		block(t, fh.store, fh.account.ID, blockedA, fixedNow)
		must(t, fb.Flush(ctx(), fh.account))
		if main, _ := fsrv.Script(imapserver.User, "main"); main != ownerScript || pathOf(t, fh.store, fh.account.ID) != model.BlockPathEngine ||
			!slices.Equal(blockedOf(t, fh.store, fh.account.ID), []string{blockedA, blockedB}) {
			t.Fatalf("main %q, path %q", main, pathOf(t, fh.store, fh.account.ID))
		}
		oh, osrv, ob := sieveOn(t, sieveserver.Options{RefuseContaining: blockedA})
		block(t, oh.store, oh.account.ID, blockedB, fixedNow)
		must(t, ob.Flush(ctx(), oh.account))
		block(t, oh.store, oh.account.ID, blockedA, fixedNow)
		must(t, ob.Flush(ctx(), oh.account))
		if _, ok := osrv.Script(imapserver.User, "outwright"); ok || osrv.Active(imapserver.User) != "" || pathOf(t, oh.store, oh.account.ID) != model.BlockPathEngine {
			t.Fatal("Outwright's script is left")
		}
		// No ManageSieve to be had: STARTTLS missing is the engine's, as is nothing listening.
		nh, _, nb := sieveOn(t, sieveserver.Options{NoStartTLS: true})
		must(t, nb.Flush(ctx(), nh.account))
		if p := pathOf(t, nh.store, nh.account.ID); p != model.BlockPathEngine {
			t.Fatalf("no STARTTLS: path %q", p)
		}
		lh := newHarness(t)
		port := closedPort(t)
		lc, _ := lh.coordinator(func(cfg *CoordinatorConfig) { cfg.SievePort = func(model.Account) uint16 { return port } })
		must(t, lc.Blocks().Flush(ctx(), lh.account))
		if p := pathOf(t, lh.store, lh.account.ID); p != model.BlockPathEngine {
			t.Fatalf("nothing listening: path %q", p)
		}
	}) {
		return
	}

	if !t.Run("a server that never answers decides nothing until three looks in a row, and an answer just before the deadline is no silence", func(t *testing.T) {
		sh := newHarness(t)
		sh.imap.AddFolder("Junk", `\Junk`)
		sh.synced()
		silent, accepted := silentListener(t)
		port := silent
		sc, _ := sh.coordinator(func(cfg *CoordinatorConfig) { cfg.SievePort = func(model.Account) uint16 { return port } })
		sb := sc.Blocks()
		timer := probeTimed(sb)
		block(t, sh.store, sh.account.ID, blockedA, fixedNow)
		for i := range maxProbeTimeouts - 1 {
			if err := timer.timedOut(t, accepted, func() error { return sb.Flush(ctx(), sh.account) }); err == nil {
				t.Fatalf("look %d decided", i+1)
			}
			if p := pathOf(t, sh.store, sh.account.ID); p != model.BlockPathUndecided {
				t.Fatalf("look %d: path %q", i+1, p)
			}
		}
		if changes, err := sh.store.BlockChanges(ctx(), string(sh.account.ID)); err != nil || len(changes) != 1 || changes[0].Address != blockedA || changes[0].Remove {
			t.Fatalf("changes %+v, %v", changes, err)
		}
		if err := timer.timedOut(t, accepted, func() error { return sb.Flush(ctx(), sh.account) }); err != nil {
			t.Fatalf("the last look: %v", err)
		}
		if p := pathOf(t, sh.store, sh.account.ID); p != model.BlockPathEngine {
			t.Fatalf("path %q", p)
		}
		if changes, _ := sh.store.BlockChanges(ctx(), string(sh.account.ID)); len(changes) != 0 || !slices.Equal(blockedOf(t, sh.store, sh.account.ID), []string{blockedA}) {
			t.Fatalf("changes %+v", changes)
		}
		// Saving the account's settings looks again: with ManageSieve there now, the next flush
		// writes every sender to it.
		live := sieveserver.Start(t, sieveserver.Options{Users: map[string]string{imapserver.User: imapserver.Password}})
		sh.accounts.TLS.RootCAs = live.RootCAs()
		port = live.Port()
		password := model.NewSecret(imapserver.Password)
		if _, err := sh.accounts.Change(ctx(), sh.account.ID, accounts.Edit{Password: &password}); err != nil {
			t.Fatal(err)
		}
		if p := pathOf(t, sh.store, sh.account.ID); p != model.BlockPathUndecided {
			t.Fatalf("path after the change %q", p)
		}
		must(t, sb.Flush(ctx(), sh.account))
		if p := pathOf(t, sh.store, sh.account.ID); p != model.BlockPathManageSieve || !slices.Equal(serverBlocked(live, imapserver.User), []string{blockedA}) {
			t.Fatalf("path %q, blocked on the server %q", p, serverBlocked(live, imapserver.User))
		}
		// A server that answered just before the deadline passed is no server that never answers.
		ah := newHarness(t)
		answering := sieveserver.Start(t, sieveserver.Options{Users: map[string]string{imapserver.User: imapserver.Password}})
		ah.accounts.TLS.RootCAs = answering.RootCAs()
		ac, _ := ah.coordinator(func(cfg *CoordinatorConfig) { cfg.SievePort = func(model.Account) uint16 { return answering.Port() } })
		ab := ac.Blocks()
		atimer := probeTimed(ab)
		// The deadline passes once the server's greeting is in, before the look goes on.
		ab.connected = func(look context.Context) {
			atimer.next(t) <- time.Time{}
			wait.Until(t, "the look's deadline to pass", func() bool { return look.Err() != nil })
		}
		block(t, ah.store, ah.account.ID, blockedA, fixedNow)
		for range maxProbeTimeouts {
			_ = ab.Flush(ctx(), ah.account)
		}
		if p := pathOf(t, ah.store, ah.account.ID); p == model.BlockPathEngine {
			t.Fatalf("a server that answered made the account the engine's: path %q", p)
		}
	}) {
		return
	}

	if !t.Run("over JMAP the block is Outwright's own Sieve script, made, changed, taken away, the Junk folder named in UTF-8", func(t *testing.T) {
		jh, jsrv, jc := jmapSieveOn(t)
		j := &jmapMail{harness: jh, srv: jsrv}
		junk := jsrv.MailboxID("Junk")
		if _, err := j.other().SetMailboxes(ctx(), nil, map[string]jmap.MailboxProps{junk: {Name: "Skräppost"}}, nil); err != nil {
			t.Fatal(err)
		}
		must(t, j.own().SyncFolders(ctx()))
		block(t, jh.store, jh.account.ID, blockedA, fixedNow)
		must(t, jc.Blocks().Flush(ctx(), jh.account))
		scripts := jsrv.SieveScripts(jmapserver.User)
		if len(scripts) != 1 || scripts[0].Name != "outwright" || !scripts[0].Active ||
			!slices.Equal(sieve.Blocked(scripts[0].Content), []string{blockedA}) || !strings.Contains(scripts[0].Content, ":specialuse") ||
			!strings.Contains(scripts[0].Content, `"Skräppost"; stop;`) {
			t.Fatalf("scripts %+v", scripts)
		}
		unblock(t, jh.store, jh.account.ID, blockedA)
		must(t, jc.Blocks().Flush(ctx(), jh.account))
		if got := jsrv.SieveScripts(jmapserver.User); len(got) != 0 {
			t.Fatalf("left %+v", got)
		}
		// ManageSieve names it in UTF-8 too, never in IMAP's modified UTF-7.
		uh := newHarness(t)
		uh.imap.AddFolder("Skr&AOQ-ppost", `\Junk`)
		uh.synced()
		usrv := sieveserver.Start(t, sieveserver.Options{Users: map[string]string{imapserver.User: imapserver.Password}})
		uh.accounts.TLS.RootCAs = usrv.RootCAs()
		uc, _ := uh.coordinator(func(cfg *CoordinatorConfig) { cfg.SievePort = func(model.Account) uint16 { return usrv.Port() } })
		block(t, uh.store, uh.account.ID, blockedA, fixedNow)
		must(t, uc.Blocks().Flush(ctx(), uh.account))
		if content, _ := usrv.Script(imapserver.User, usrv.Active(imapserver.User)); !strings.Contains(content, `"Skräppost"; stop;`) {
			t.Fatalf("script %q", content)
		}
	}) {
		return
	}

	t.Run("over Graph the block is one rule moving to Junk, written once the folders are held, and taken away; without consent it is the engine's until signing in again", func(t *testing.T) {
		g := newGraphMail(t)
		gb := g.c.Blocks()
		block(t, g.store, g.account.ID, blockedA, fixedNow)
		block(t, g.store, g.account.ID, blockedB, fixedNow)
		if err := gb.Flush(ctx(), g.account); err == nil {
			t.Fatal("a flush without the Junk folder succeeded")
		}
		if rules := g.graph.MessageRules(); len(rules) != 0 {
			t.Fatalf("rules %+v", rules)
		}
		if changes, err := g.store.BlockChanges(ctx(), string(g.account.ID)); err != nil || len(changes) != 2 {
			t.Fatalf("changes %+v, %v", changes, err)
		}
		g.sync(g.syncer(), model.FolderInbox)
		before := g.graph.RuleReads()
		must(t, gb.Flush(ctx(), g.account))
		if n := g.graph.RuleReads() - before; n != 1 {
			t.Errorf("the rules were listed %d times", n)
		}
		rules := g.graph.MessageRules()
		if len(rules) != 1 {
			t.Fatalf("rules %+v", rules)
		}
		rule := rules[0]
		from := slices.Clone(rule.FromAddresses)
		slices.Sort(from)
		if rule.DisplayName != "Outwright blocked senders" || rule.Sequence != 1 || !rule.StopProcessingRules ||
			rule.MoveToFolder != g.folders["junkemail"] || !slices.Equal(from, []string{blockedA, blockedB}) {
			t.Fatalf("rule %+v", rule)
		}
		unblock(t, g.store, g.account.ID, blockedA)
		unblock(t, g.store, g.account.ID, blockedB)
		must(t, gb.Flush(ctx(), g.account))
		if rules := g.graph.MessageRules(); len(rules) != 0 {
			t.Fatalf("rules left %+v", rules)
		}
		// A rule Graph will not take after it took one falls back to the engine's, rule taken off.
		block(t, g.store, g.account.ID, blockedB, fixedNow)
		must(t, gb.Flush(ctx(), g.account))
		if len(g.graph.MessageRules()) != 1 {
			t.Fatalf("rules %+v", g.graph.MessageRules())
		}
		g.graph.DenyRuleWrites()
		block(t, g.store, g.account.ID, blockedA, fixedNow)
		must(t, gb.Flush(ctx(), g.account))
		if p := pathOf(t, g.store, g.account.ID); p != model.BlockPathEngine || len(g.graph.MessageRules()) != 0 {
			t.Fatalf("path %q, rules %+v", p, g.graph.MessageRules())
		}
		// Without consent the first look decides the engine's; signing in again looks anew.
		w := newGraphMail(t)
		w.sync(w.syncer(), model.FolderInbox)
		w.graph.DenyRules()
		block(t, w.store, w.account.ID, blockedA, fixedNow)
		must(t, w.c.Blocks().Flush(ctx(), w.account))
		if p := pathOf(t, w.store, w.account.ID); p != model.BlockPathEngine {
			t.Fatalf("without consent: path %q", p)
		}
		w.graph.AllowRules()
		must(t, w.store.ResetBlockPath(ctx(), string(w.account.ID)))
		must(t, w.c.Blocks().Flush(ctx(), w.account))
		if rules := w.graph.MessageRules(); len(rules) != 1 || !slices.Equal(rules[0].FromAddresses, []string{blockedA}) {
			t.Fatalf("rules %+v", rules)
		}
	})
}

// TestABlockedSendersMailIsSorted is where a blocked sender's new mail goes: to Junk, once, before
// the sync tells it came and so before anything announces it, told new by when it arrived on the
// server and never by the Date its sender wrote, and left alone where the server's own rule does
// the sorting.
func TestABlockedSendersMailIsSorted(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.imap.AddFolder("Junk", `\Junk`)
	h.imap.AddFolder("Archive", `\Archive`)
	events := &claimingEvents{recorder: &recorder{}, st: h.store, t: t}
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) { cfg.Events = events })
	b := c.Blocks()
	must(t, c.AccountsChanged(ctx()))
	s, _ := c.Syncer(h.account.ID)
	c.RefreshAll(ctx())
	account := string(h.account.ID)
	inbox := h.folder(model.FolderInbox).ID
	must(t, h.store.SetBlockPath(ctx(), account, model.BlockPathEngine, false))
	block(t, h.store, h.account.ID, blockedA, daysAgo(2))
	must(t, h.store.MarkNewest(ctx(), h.account.ID, store.MarkNotices, daysAgo(1.5)))
	moved := func() []model.MessageID { return moves(t, h.store, h.account.ID) }

	if !t.Run("a blocked sender's new mail is moved to Junk before the sync tells it came, and nothing announces it", func(t *testing.T) {
		h.imap.Deliver(msg{subject: "pills", from: blockedA, id: "m1@example.org"}.bytes(), "INBOX")
		h.imap.Deliver(msg{subject: "hello", from: blockedB, id: "m2@example.org"}.bytes(), "INBOX")
		c.RefreshShown(ctx(), AllInboxes())
		got := moved()
		if len(got) != 1 {
			t.Fatalf("moves %v", got)
		}
		if slices.Contains(events.added(inbox), got[0]) {
			t.Fatalf("the Inbox is told %v came", got[0])
		}
		var announced []string
		for _, r := range events.claimed {
			announced = append(announced, r.Subject)
		}
		if !slices.Equal(announced, []string{"hello"}) {
			t.Fatalf("announced %q", announced)
		}
	}) {
		return
	}

	if !t.Run("a message is moved once, older mail and other folders are left, and a move that failed is made when it comes again", func(t *testing.T) {
		var row model.MessageRow
		for _, r := range h.rows(model.FolderInbox) {
			if r.Subject == "hello" {
				row = r
			}
		}
		arrival := Arrival{ID: row.ID, From: "A@Example.org", MessageID: "<m1@example.org>", Received: fixedNow.Add(time.Second)}
		first := len(moved())
		must(t, b.SortNew(ctx(), account, model.FolderInbox, []Arrival{arrival}))
		must(t, b.SortNew(ctx(), account, model.FolderInbox, []Arrival{arrival}))
		if got := len(moved()); got != first+1 {
			t.Fatalf("moves %d, was %d", got, first)
		}
		older := Arrival{ID: row.ID, From: blockedA, MessageID: "<m3@example.org>", Received: daysAgo(3)}
		other := Arrival{ID: row.ID, From: blockedA, MessageID: "<m4@example.org>", Received: fixedNow.Add(time.Second)}
		must(t, b.SortNew(ctx(), account, model.FolderInbox, []Arrival{older}))
		must(t, b.SortNew(ctx(), account, model.FolderArchive, []Arrival{other}))
		if got := len(moved()); got != first+1 {
			t.Fatalf("older mail or another folder's was moved: %d", got)
		}
		gone := Arrival{ID: row.ID + 10_000, From: blockedA, MessageID: "<m5@example.org>", Received: fixedNow.Add(time.Second)}
		if err := b.SortNew(ctx(), account, model.FolderInbox, []Arrival{gone}); err == nil {
			t.Fatal("moving a message not held succeeded")
		}
		gone.ID = row.ID
		must(t, b.SortNew(ctx(), account, model.FolderInbox, []Arrival{gone}))
		if got := len(moved()); got != first+2 {
			t.Fatalf("a move that failed was not made when it came again: %d", got)
		}
	}) {
		return
	}

	if !t.Run("mail is told new by its arrival on the server, never by the Date its sender wrote", func(t *testing.T) {
		junk := h.folder(model.FolderJunk).ID
		// inJunk is what a sync and a run of the queue left in Junk.
		inJunk := func() []string {
			must(t, s.RunActions(ctx()))
			must(t, s.SyncFolder(ctx(), junk))
			return subjects(h.rowsIn(junk))
		}
		// Written before the block, delivered after it: moved.
		h.imap.DeliverAt(msg{subject: "backdated", from: blockedA, id: "m6@example.org", date: daysAgo(3)}.bytes(), "INBOX", daysAgo(1))
		must(t, s.SyncFolder(ctx(), inbox))
		if got := inJunk(); !slices.Contains(got, "backdated") {
			t.Fatalf("a backdated message was not moved: %v", got)
		}
		// An old message with a forged future Date: not. Another client moving an old message
		// back: MOVE keeps its INTERNALDATE, so it is no new mail.
		h.imap.DeliverAt(msg{subject: "forged", from: blockedA, id: "m7@example.org", date: fixedNow.Add(time.Hour)}.bytes(), "INBOX", daysAgo(3))
		uid := h.imap.DeliverAt(msg{subject: "old", from: blockedA, id: "m8@example.org", date: daysAgo(3)}.bytes(), "Archive", daysAgo(3))
		if h.imap.CopyMessage("Archive", "INBOX", uid) == 0 {
			t.Fatal("not copied")
		}
		must(t, s.SyncFolder(ctx(), inbox))
		got := inJunk()
		if slices.Contains(got, "forged") || slices.Contains(got, "old") ||
			!slices.Contains(subjects(h.rows(model.FolderInbox)), "forged") || !slices.Contains(subjects(h.rows(model.FolderInbox)), "old") {
			t.Fatalf("Junk %v, the Inbox %v", got, subjects(h.rows(model.FolderInbox)))
		}
	}) {
		return
	}

	if !t.Run("mail that arrives in the second of the block is moved, whatever the clock's resolution", func(t *testing.T) {
		junk := h.folder(model.FolderJunk).ID
		at := daysAgo(0.25)
		block(t, h.store, h.account.ID, blockedB, at)
		h.imap.DeliverAt(msg{subject: "same second", from: blockedB, id: "m9@example.org"}.bytes(), "INBOX", at)
		must(t, s.SyncFolder(ctx(), inbox))
		must(t, s.RunActions(ctx()))
		must(t, s.SyncFolder(ctx(), junk))
		if got := subjects(h.rowsIn(junk)); !slices.Contains(got, "same second") {
			t.Fatalf("a message from the second of the block was not moved: %v", got)
		}
	}) {
		return
	}

	if !t.Run("where a server path holds the block the server sorts, until the block has not reached it", func(t *testing.T) {
		sh, _, sb := junkInbox(t)
		down := closedPort(t)
		sc, _ := sh.coordinator(func(cfg *CoordinatorConfig) { cfg.SievePort = func(model.Account) uint16 { return down } })
		blocks := sc.Blocks()
		sacc := string(sh.account.ID)
		row := sh.rows(model.FolderInbox)[0]
		_ = sb
		must(t, sh.store.SetBlockPath(ctx(), sacc, model.BlockPathManageSieve, false))
		block(t, sh.store, sh.account.ID, blockedA, fixedNow)
		if err := blocks.Flush(ctx(), sh.account); err == nil {
			t.Fatal("a flush to a server that is down succeeded")
		}
		arrival := Arrival{ID: row.ID, From: blockedA, MessageID: "<m1@example.org>", Received: fixedNow.Add(time.Second)}
		must(t, blocks.SortNew(ctx(), sacc, model.FolderInbox, []Arrival{arrival}))
		if got := moves(t, sh.store, sh.account.ID); !slices.Equal(got, []model.MessageID{row.ID}) {
			t.Fatalf("moves %v", got)
		}
		changes, err := sh.store.BlockChanges(ctx(), sacc)
		must(t, err)
		must(t, sh.store.SettleBlocks(ctx(), sacc, []string{blockedA}, changes, fixedNow))
		later := Arrival{ID: row.ID, From: blockedA, MessageID: "<m2@example.org>", Received: fixedNow.Add(time.Minute)}
		must(t, blocks.SortNew(ctx(), sacc, model.FolderInbox, []Arrival{later}))
		if got := moves(t, sh.store, sh.account.ID); len(got) != 1 {
			t.Fatalf("moves after the server took the block %v", got)
		}
	}) {
		return
	}

	t.Run("over JMAP and Graph a blocked sender's new mail is moved on the sync by its arrival", func(t *testing.T) {
		j := newJMAPMail(t)
		jc, _ := j.coordinator()
		must(t, jc.AccountsChanged(ctx()))
		js, _ := jc.Syncer(j.account.ID)
		must(t, js.SyncFolders(ctx()))
		must(t, j.store.SetBlockPath(ctx(), string(j.account.ID), model.BlockPathEngine, false))
		block(t, j.store, j.account.ID, blockedA, daysAgo(2))
		j.srv.DeliverAt("Inbox", msg{subject: "pills", from: blockedA, id: "m1@example.org", date: daysAgo(3)}.bytes(), daysAgo(1))
		must(t, js.SyncFolder(ctx(), j.folder(model.FolderInbox).ID))
		if got := moves(t, j.store, j.account.ID); len(got) != 1 {
			t.Fatalf("JMAP moves %v", got)
		}
		g := newGraphMail(t)
		gs := g.syncer()
		must(t, gs.SyncFolders(ctx()))
		must(t, g.store.SetBlockPath(ctx(), string(g.account.ID), model.BlockPathEngine, false))
		block(t, g.store, g.account.ID, "ann@example.org", daysAgo(2))
		m := g.message("Pills", daysAgo(3))
		m.Received = daysAgo(1)
		g.graph.PutMail(g.folders["inbox"], m)
		must(t, gs.SyncFolder(ctx(), g.folder(model.FolderInbox).ID))
		if got := moves(t, g.store, g.account.ID); len(got) != 1 {
			t.Fatalf("Graph moves %v", got)
		}
	})
}
