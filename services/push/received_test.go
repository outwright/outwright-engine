// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/mail"
	"github.com/outwright/outwright-engine/store"
)

// A push that arrives is answered with the mail to tell of, within what the extension may spend,
// and a push that never came is noticed from the mail itself.
func TestPushReceived(t *testing.T) {
	g, refresh, server, payload := pushedRig(t)
	inbox := refresh.inbox[g.account.ID]
	uid := uint32(0)
	next := func(subject string) model.MessageRow { uid++; return g.mailAt(uid, subject) }
	// settle takes what is waiting and lets the renewals a push left behind end, so the next step
	// starts with nothing to tell and no work still reading the clock.
	settle := func() {
		refresh.set(func(f *fakeRefresh) { f.answer, f.err, f.hang = mail.AccountRefresh{}, nil, nil })
		g.service.Received(ctx, payload, wait.Limit)
		g.service.background.Wait()
	}

	if !t.Run("a push is answered with the new mail, once, and a payload that names nothing known is answered with nothing", func(t *testing.T) {
		refresh.deliver(next("new one"))
		got := g.service.Received(ctx, payload, wait.Limit)
		if !got.Known || got.Account != g.account.ID || got.Why != WhyFound || strings.Join(subjects(got.Mail), ",") != "new one" {
			t.Fatalf("received %+v", got)
		}
		if calls := refresh.called(); len(calls) != 1 || calls[0] != g.account.ID {
			t.Fatalf("refreshed %v", calls)
		}
		if again := g.service.Received(ctx, payload, wait.Limit); !again.Known || again.Why != WhyNothingNew || len(again.Mail) != 0 {
			t.Fatalf("a second push %+v", again)
		}
		refresh.deliver(next("waiting"))
		calls := len(refresh.called())
		for _, p := range [][]byte{apnsPayload("sub-unknown"), nil, []byte("not json"), []byte(`{"s":""}`), []byte(`{"s":42}`), apnsPayload(strings.Repeat("x", 200)), []byte(`[]`)} {
			if got := g.service.Received(ctx, p, wait.Limit); got.Known || got.Why != WhyUnknownSubscription || got.Account != "" || len(got.Mail) != 0 {
				t.Fatalf("%q: %+v", p, got)
			}
		}
		if len(refresh.called()) != calls {
			t.Fatal("refreshed for a push that is none of ours")
		}
		settle()
	}) {
		return
	}

	if !t.Run("the answer ends with its context where the refresh hangs, and the next push has the mail", func(t *testing.T) {
		hang := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-hang:
			default:
				close(hang)
			}
		})
		refresh.set(func(f *fakeRefresh) { f.hang = hang })
		refresh.deliver(next("slow"))
		bounded, cancel := context.WithCancel(ctx)
		defer cancel()
		calls := len(refresh.called())
		answered := make(chan Received, 1)
		go func() { answered <- g.service.Received(bounded, payload, wait.Limit) }()
		wait.Until(t, "the refresh under way", func() bool { return len(refresh.called()) > calls })
		cancel()
		if got := wait.Recv(t, "the answer at the bound", answered); !got.Known || got.Why != WhyOutOfTime || len(got.Mail) != 0 {
			t.Fatalf("received %+v", got)
		}
		close(hang)
		refresh.set(func(f *fakeRefresh) { f.hang = nil })
		if got := g.service.Received(ctx, payload, wait.Limit); got.Why != WhyFound || strings.Join(subjects(got.Mail), ",") != "slow" {
			t.Fatalf("the next push %+v", got)
		}
		refresh.set(func(f *fakeRefresh) { f.answer = mail.AccountRefresh{Incomplete: true} })
		refresh.deliver(next("cut"))
		if got := g.service.Received(ctx, payload, wait.Limit); got.Why != WhyOutOfTime || len(got.Mail) != 0 {
			t.Fatalf("cut short before the Inbox %+v", got)
		}
		settle()
	}) {
		return
	}

	if !t.Run("a failed refresh says why, an engine already syncing claims what is there", func(t *testing.T) {
		codes := map[string]Why{"imap.authentication_failed": WhySignInFailed, "graph.unauthorized": WhySignInFailed, "imap.net.timeout": WhySignInFailed,
			"no_password": WhySignInFailed, "needs_sign_in": WhySignInFailed,
			"no_password_yet": WhySignInFailed, "never_signed_in": WhySignInFailed, "secrets": WhySignInFailed, "imap.no": WhyServerFailed, "store": WhyServerFailed}
		for code, want := range codes {
			refresh.set(func(f *fakeRefresh) { f.answer = mail.AccountRefresh{Failed: true, Code: code} })
			refresh.deliver(next(code))
			if got := g.service.Received(ctx, payload, wait.Limit); got.Why != want || len(got.Mail) != 0 || !got.Known {
				t.Fatalf("%s: %+v", code, got)
			}
		}
		refresh.set(func(f *fakeRefresh) { f.answer = mail.AccountRefresh{} })
		if got := g.service.Received(ctx, payload, wait.Limit); got.Why != WhyFound || len(got.Mail) != len(codes) {
			t.Fatalf("after the failures %+v", got)
		}
		refresh.set(func(f *fakeRefresh) { f.err = mail.ErrRunning })
		refresh.deliver(next("synced"))
		if got := g.service.Received(ctx, payload, wait.Limit); got.Why != WhyFound || len(got.Mail) != 1 {
			t.Fatalf("a running engine: %+v", got)
		}
		settle()
	}) {
		return
	}

	if !t.Run("an alerting folder is claimed with the Inbox, and only the folders brought in step when the refresh is cut", func(t *testing.T) {
		rules := g.rulesFolder()
		refresh.deliver(next("in the Inbox"))
		_, err := g.store.UpsertMessages(ctx, rules, []model.MessageRow{g.mailAt(500, "filed by a rule")})
		g.must(err)
		got := g.service.Received(ctx, payload, wait.Limit)
		if got.Why != WhyFound || strings.Join(subjects(got.Mail), ",") != "in the Inbox,filed by a rule" {
			t.Fatalf("received %+v", got)
		}
		for _, cut := range []mail.AccountRefresh{{Incomplete: true}, {Failed: true, Code: "imap.no"}} {
			refresh.deliver(next("inbox " + cut.Code))
			_, err := g.store.UpsertMessages(ctx, rules, []model.MessageRow{g.mailAt(uint32(600+len(cut.Code)), "rule "+cut.Code)})
			g.must(err)
			cut.Synced = []model.FolderID{inbox}
			refresh.set(func(f *fakeRefresh) { f.answer = cut })
			if got := g.service.Received(ctx, payload, wait.Limit); got.Why != WhyFound || strings.Join(subjects(got.Mail), ",") != "inbox "+cut.Code {
				t.Fatalf("a refresh %+v: %+v", cut, got)
			}
			refresh.set(func(f *fakeRefresh) { f.answer = mail.AccountRefresh{} })
			if got := g.service.Received(ctx, payload, wait.Limit); strings.Join(subjects(got.Mail), ",") != "rule "+cut.Code {
				t.Fatalf("the next push: %+v", got)
			}
		}
		settle()
	}) {
		return
	}

	if !t.Run("a push renews the subscription when due, without the answer waiting for it", func(t *testing.T) {
		reg := g.registration(g.account.ID)
		g.clock.advance(RenewEvery + time.Hour)
		g.service.Received(ctx, payload, wait.Limit)
		want := g.clock.Now().Add(Lifetime)
		wait.Until(t, "expires", func() bool { return server.subscriptions()[reg.Handle].expires.Equal(want) })
		g.service.background.Wait()

		// A renewal that read the clock before that one claimed, and gets to claim after it, leaves the newer expiry.
		g.clock.readsLate(time.Second)
		g.service.RenewIfDue(ctx, SubscriptionOf(payload))
		if got := server.subscriptions()[reg.Handle].expires; !got.Equal(want) {
			t.Fatalf("the newer expiry stays: expires %v, want %v", got, want)
		}

		g.clock.advance(RenewEvery + time.Hour)
		hold := holdRenewals(server)
		refresh.deliver(next("while renewing"))
		var got Received
		wait.Returns(t, "the answer while the renewal is held", func() { got = g.service.Received(ctx, payload, wait.Limit) })
		if got.Why != WhyFound || len(got.Mail) != 1 {
			t.Fatalf("received %+v", got)
		}
		close(hold)
		server.mu.Lock()
		server.renewHold = nil
		server.mu.Unlock()
		g.service.cfg.Behind.Wait()
	}) {
		return
	}

	if !t.Run("mail that no push announced repairs the account, at most hourly, and never what the owner switched off", func(t *testing.T) {
		missed := func() {
			g.clock.advance(time.Minute)
			_, err := g.store.UpsertMessages(ctx, inbox, []model.MessageRow{next("no push came")})
			g.must(err)
			g.relay.forgetDevices()
			g.clock.advance(10 * time.Minute)
		}
		missed()
		g.clock.advance(-9 * time.Minute)
		before := g.relay.requestCount()
		if g.service.evidence(ctx, g.account.ID, inbox) || g.relay.requestCount() != before {
			t.Fatal("fresh mail is evidence")
		}
		g.clock.advance(9 * time.Minute)
		if g.relaunched().evidence(ctx, g.account.ID, inbox) {
			t.Fatal("checked without a token")
		}
		old := g.registration(g.account.ID).Subscription
		g.service.MailAdded(g.account.ID, inbox, 1)
		wait.Until(t, "push made again", func() bool {
			regs := g.registrations()
			return len(regs) == 1 && regs[0].Subscription != old && g.relay.subscriptions()[regs[0].Subscription]
		})
		g.service.cfg.Behind.Wait()
		expectActive(t, g, server, []model.AccountID{g.account.ID})
		if rows, err := g.store.ClaimNew(ctx, g.account.ID, store.MarkPushes, g.clock.Now()); err != nil || len(rows) == 0 {
			t.Fatalf("a check did not leave the mark alone: %v %v", rows, err)
		}

		g.relay.forgetDevices()
		g.clock.advance(10 * time.Minute)
		if g.service.evidence(ctx, g.account.ID, inbox) {
			t.Fatal("checked again within the hour")
		}
		g.clock.advance(EvidenceEvery)
		if g.service.evidence(ctx, g.account.ID, inbox) {
			t.Fatal("the same mail was checked again")
		}
		_, err := g.store.UpsertMessages(ctx, inbox, []model.MessageRow{next("nor this one")})
		g.must(err)
		g.clock.advance(10 * time.Minute)
		if !g.service.evidence(ctx, g.account.ID, inbox) {
			t.Fatal("new mail was not checked after the hour")
		}

		g.must(g.store.ReplaceFolders(ctx, g.account.ID, []model.Folder{
			{Account: g.account.ID, Path: "INBOX", Name: "Inbox", Kind: model.FolderInbox, UIDValidity: 1},
			{Account: g.account.ID, Path: "Lists", Name: "Lists", UIDValidity: 1}}))
		folders, err := g.store.Folders(ctx, g.account.ID)
		g.must(err)
		g.clock.advance(EvidenceEvery + 10*time.Minute)
		for _, f := range folders {
			if f.Kind != model.FolderInbox && g.service.evidence(ctx, g.account.ID, f.ID) {
				t.Fatal("checked for another folder")
			}
		}

		regs, err := g.service.registrationsOf(ctx, g.account.ID)
		if err != nil || len(regs) == 0 {
			t.Fatalf("no registration: %v", err)
		}
		stale := regs[0]
		_ = g.service.Disable(ctx, g.account.ID)
		g.must(g.store.SetNotifies(ctx, g.account.ID, false))
		g.service.acquire(ctx)
		g.service.repairFromEvidence(ctx, stale)
		g.service.release()
		expectActive(t, g, server, nil)
	}) {
		return
	}

	if !t.Run("a check of working push takes no lock, and closing ends a check at once", func(t *testing.T) {
		c, crefresh, _, _ := pushedRig(t)
		cinbox := crefresh.inbox[c.account.ID]
		c.clock.advance(time.Minute)
		_, err := c.store.UpsertMessages(ctx, cinbox, []model.MessageRow{c.mailAt(900, "no push came")})
		c.must(err)
		c.clock.advance(10 * time.Minute)
		c.service.acquire(ctx)
		wait.Returns(t, "a check of working push", func() { c.service.evidence(ctx, c.account.ID, cinbox) })
		c.service.release()

		d, drefresh, dserver, _ := pushedRig(t)
		dinbox := drefresh.inbox[d.account.ID]
		d.clock.advance(time.Minute)
		_, err = d.store.UpsertMessages(ctx, dinbox, []model.MessageRow{d.mailAt(901, "no push came")})
		d.must(err)
		d.clock.advance(10 * time.Minute)
		holdRenewals(dserver)
		before := dserver.renewals()
		d.service.MailAdded(d.account.ID, dinbox, 1)
		wait.Until(t, "the check renewing", func() bool { return dserver.renewals() > before })
		wait.Returns(t, "close", d.service.Close)
	}) {
		return
	}

	if !t.Run("a closed service starts no refresh and no renewal, and waits for a refresh left behind", func(t *testing.T) {
		c, crefresh, _, cpayload := pushedRig(t)
		hang := make(chan struct{})
		crefresh.set(func(f *fakeRefresh) { f.hang = hang })
		leftBehind, cancel := context.WithCancel(ctx)
		answered := make(chan Received, 1)
		go func() { answered <- c.service.Received(leftBehind, cpayload, wait.Limit) }()
		wait.Until(t, "the refresh under way", func() bool { return len(crefresh.called()) > 0 })
		cancel()
		if got := wait.Recv(t, "the answer", answered); got.Why != WhyOutOfTime {
			t.Fatalf("received %+v", got)
		}
		closed := make(chan struct{})
		go func() { c.service.Close(); close(closed) }()
		go func() {
			defer close(hang)
			wait.Until(t, "Close to begin closing", func() bool {
				c.service.mu.Lock()
				defer c.service.mu.Unlock()
				return c.service.closing
			})
		}()
		wait.Recv(t, "Close's end", closed)
		if crefresh.returned() != 1 {
			t.Fatal("Close returned while the refresh still ran")
		}
		calls := len(crefresh.called())
		if got := c.service.Received(ctx, cpayload, wait.Limit); got.Why != WhyOutOfTime || len(got.Mail) != 0 || len(crefresh.called()) != calls {
			t.Fatalf("after the close %+v", got)
		}

		e, _, eserver, epayload := pushedRig(t)
		reg := e.registration(e.account.ID)
		before := eserver.subscriptions()[reg.Handle].expires
		e.clock.advance(time.Hour)
		e.service.Close()
		e.service.Received(ctx, epayload, wait.Limit)
		e.service.Close()
		if after := eserver.subscriptions()[reg.Handle].expires; !after.Equal(before) {
			t.Fatalf("renewed after the close: expires %v, was %v", after, before)
		}
	}) {
		return
	}
}
