// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/diagnostics"
	"github.com/outwright/outwright-engine/store"
)

// What push keeps and says beyond the main flow: a registry handed over from the app's own,
// the notes of what a notice showed, the folders told to a method that can cover them, and the
// failures push logs once.
func TestPushHandoverNotesFoldersAndLogs(t *testing.T) {
	if !t.Run("a handed registry keeps every registration and the issued address, twice is once, and never takes the engine's own device or doubles an account's push", func(t *testing.T) {
		g, _ := jmapRig(t)
		other := g.another()
		h := handedRegistry(g, other)
		before := g.relay.requestCount()
		imported, err := g.service.ImportRegistry(ctx, h, []model.Account{g.account, other})
		g.must(err)
		if imported.Registrations != 1 || imported.Issued != 1 || imported.Skipped != 0 || g.relay.requestCount() != before || !g.service.IsEnabled(ctx, g.account.ID) {
			t.Fatalf("imported %+v", imported)
		}
		r := g.registration(g.account.ID)
		if r.Account.ID != g.account.ID || r.Subscription != "sub-1" || r.Handle != "jmap-1" || r.Method != KindJMAP {
			t.Fatalf("registration %+v", r)
		}
		if secret, ok, err := g.service.Secret(ctx, "sub-1"); err != nil || !ok || !bytes.Equal(secret, h.Registrations[0].Keys) {
			t.Fatalf("secret %v %v", ok, err)
		}
		device, tokenKept, ok, err := g.service.device(ctx)
		if err != nil || !ok || device.ID != "device-1" || !bytes.Equal(tokenKept, []byte{0xAB, 0xCD}) {
			t.Fatalf("device %+v %v %v", device, ok, err)
		}
		if claimed, err := g.store.ClaimPushRenewal(ctx, "sub-1", g.clock.Now(), RenewEvery); err != nil || !claimed {
			t.Fatalf("renewals not started: %v %v", claimed, err)
		}
		if claimed, err := g.store.ClaimPushRenewal(ctx, "sub-1", g.clock.Now().Add(-2*time.Minute), RenewEvery); err != nil || claimed {
			t.Fatalf("a renewal that read the clock two minutes before another's claim overwrote it: %v %v", claimed, err)
		}
		if on, err := g.store.HasMark(ctx, g.account.ID, store.MarkPushes); err != nil || !on {
			t.Fatalf("no push mark: %v", err)
		}
		if a := g.service.Address(ctx, other.ID); a == nil || a.String() != h.Issued[0].Address || !g.service.AddressDropped(ctx, other.ID) {
			t.Fatalf("issued %v", a)
		}
		if _, err := g.service.ImportRegistry(ctx, h, []model.Account{g.account, other}); err != nil || len(g.registrations()) != 1 {
			t.Fatalf("twice: %v, %+v", err, g.registrations())
		}

		s, _ := jmapRig(t)
		bad := handedRegistry(s, s.account)
		bad.Issued, bad.Dropped = nil, nil
		bad.Registrations = append(bad.Registrations,
			HandedRegistration{Account: "11111111-2222-3333-4444-555555555555", Subscription: "sub-9", PushURL: s.relay.srv.URL + "/v1/push/sub-9", Method: KindJMAP, Handle: "jmap-9", Keys: []byte{1}},
			HandedRegistration{Account: string(s.account.ID), Subscription: "sub-8", PushURL: "not a url", Method: KindJMAP, Handle: "jmap-8"})
		if imported, err := s.service.ImportRegistry(ctx, bad, []model.Account{s.account}); err != nil || imported.Registrations != 1 || imported.Skipped != 2 {
			t.Fatalf("a registration without its account or with no address: %+v %v", imported, err)
		}
		if _, ok, _ := s.service.Secret(ctx, "sub-9"); ok {
			t.Fatal("a skipped registration's secret was kept")
		}

		o, oserver := jmapRig(t)
		o.service.SetDeviceToken(ctx, token)
		o.service.cfg.Behind.Wait()
		o.must(o.service.Enable(ctx, o.account))
		own, _, _, _ := o.service.device(ctx)
		ownReg := o.registration(o.account.ID)
		handed := handedRegistry(o, o.another())
		imported, err = o.service.ImportRegistry(ctx, handed, []model.Account{o.account})
		o.must(err)
		if kept, _, _, _ := o.service.device(ctx); kept.ID != own.ID {
			t.Fatalf("device %q, want %q", kept.ID, own.ID)
		}
		if got := o.registration(o.account.ID); got.Subscription != ownReg.Subscription || imported.Registrations != 0 || imported.Skipped == 0 {
			t.Fatalf("the account's push doubled: %+v, imported %+v", got, imported)
		}
		if _, ok, _ := o.service.Secret(ctx, "sub-1"); ok {
			t.Fatal("the handed registration's secret was kept")
		}
		o.must(o.service.Disable(ctx, o.account.ID))
		if len(o.registrations()) != 0 || len(oserver.subscriptions()) != 0 {
			t.Fatalf("after a switch off: %+v", o.registrations())
		}
		importRegistrySeeds(t, func(raw []byte) { checkImportRegistry(t, raw) })
		receivedPayloadRig(t, func([]byte) {})
	}) {
		return
	}

	if !t.Run("a notice is noted by the push's account, or by the subscription's fingerprint when none has it", func(t *testing.T) {
		if got := Fingerprint("sub-1"); got != "0a80627d" {
			t.Fatalf("fingerprint %q", got)
		}
		j := journalOn(t)
		log := NoticeLog{Journal: j}
		account := model.NewAccountID()
		log.Note(account, "sub-1", WhyFound, ShownDetails)
		log.Note(account, "sub-1", WhyNothingNew, "")
		log.Note("", "sub-1", WhyUnknownSubscription, ShownPlain)
		log.Note(account, "sub-1", Why("Hello World"), Shown("anna@example.org"))
		NoticeLog{}.Note(account, "sub-1", WhyFound, ShownPlain)
		entries, err := j.Entries(ctx, 0, 10)
		if err != nil || len(entries) != 4 {
			t.Fatalf("entries %+v %v", entries, err)
		}
		if e := entries[3]; e.Area != diagnostics.AreaPush || e.Account != account || e.Code != "found.details" || e.Class != model.FailureNone {
			t.Fatalf("first %+v", e)
		}
		if entries[2].Code != "nothing_new" || entries[1].Account != "0a80627d" || entries[1].Code != "unknown_subscription.plain" || entries[0].Code != "unknown" {
			t.Fatalf("entries %+v", entries)
		}
		for why, code := range map[Why]string{WhyFound: "found", WhyNothingNew: "nothing_new", WhyAllRead: "all_read", WhyAlreadyAnnounced: "already_announced",
			WhyRestarted: "restarted", WhyUnknownSubscription: "unknown_subscription", WhySignInFailed: "sign_in_failed", WhyServerFailed: "server_failed", WhyOutOfTime: "out_of_time"} {
			if got := why.code(); got != code {
				t.Errorf("%s: %q, want %q", why, got, code)
			}
		}

		g, _, _, payload := pushedRig(t)
		sj := journalOn(t)
		g.journal = sj
		g.service = g.relaunched()
		g.service.Shown(ctx, payload, WhyFound, ShownDetails)
		g.service.Shown(ctx, apnsPayload("gone"), WhyUnknownSubscription, ShownPlain)
		g.service.Shown(ctx, []byte(`{"aps":{}}`), WhyNothingNew, ShownPlain)
		shown, err := sj.Entries(ctx, 0, 10)
		if err != nil || len(shown) != 2 || shown[1].Account != g.account.ID || shown[1].Code != "found.details" || shown[0].Account != model.AccountID(Fingerprint("gone")) {
			t.Fatalf("shown %+v %v", shown, err)
		}
	}) {
		return
	}

	if !t.Run("a method that covers folders is told the alerting ones at enable, when they change, at a renewal and in the background", func(t *testing.T) {
		g, server := folderRig(t, true)
		g.service.SetDeviceToken(ctx, token)
		g.service.cfg.Behind.Wait()
		g.must(g.service.Enable(ctx, g.account))
		told, n := server.last()
		if n != 1 || !slices.Equal(told, []string{"Rules/Kvitton"}) {
			t.Fatalf("told %v (%d times)", told, n)
		}
		r := g.registration(g.account.ID)
		if baseHandle(r.Handle) == r.Handle || !r.CoversFolders || !g.service.CoversFolders(ctx, g.account.ID) {
			t.Fatalf("the registration after: %+v", r)
		}
		g.alerts("Rules/Ärenden", true)
		g.must(g.service.AlertsChanged(ctx, g.account.ID))
		if told, _ := server.last(); !slices.Equal(told, []string{"Rules/Kvitton", "Rules/Ärenden"}) {
			t.Fatalf("told %v", told)
		}
		g.alerts("Rules/Kvitton", false)
		g.alerts("Rules/Ärenden", false)
		g.must(g.service.AlertsChanged(ctx, g.account.ID))
		if told, _ := server.last(); len(told) != 0 {
			t.Fatalf("told %v after every alert went off", told)
		}
		_, n = server.last()
		g.service.RenewAll(ctx)
		if _, after := server.last(); after != n+1 {
			t.Fatalf("a renewal told %d times", after-n)
		}
		g.alerts("Rules/Ärenden", true)
		g.service.TellAlerts(g.account.ID)
		wait.Until(t, "the folders told in the background", func() bool { told, _ := server.last(); return len(told) == 1 })
		g.clock.advance(RenewEvery + 1)
		_, n = server.last()
		g.service.RenewIfDue(ctx, g.registration(g.account.ID).Subscription)
		if _, after := server.last(); after != n+1 {
			t.Fatalf("a renewal a push brought told %d times", after-n)
		}

		not, _ := folderRig(t, false)
		not.service.SetDeviceToken(ctx, token)
		not.service.cfg.Behind.Wait()
		if not.service.CoversFolders(ctx, not.account.ID) {
			t.Error("an account without push covers the folders")
		}
		not.must(not.service.Enable(ctx, not.account))
		if not.service.CoversFolders(ctx, not.account.ID) {
			t.Error("a server that cannot cover them does")
		}
		j, _ := jmapRig(t)
		j.service.SetDeviceToken(ctx, token)
		j.service.cfg.Behind.Wait()
		j.must(j.service.Enable(ctx, j.account))
		if !j.service.CoversFolders(ctx, j.account.ID) {
			t.Error("JMAP push does not cover the folders")
		}
	}) {
		return
	}

	if !t.Run("a failure push cannot mend is logged once with its cause", func(t *testing.T) {
		g, failures, sub := enabledLogged(t, &standIn{kind: "only", offering: true})
		g.dropTable(t, "push_renewal")
		g.service.RenewIfDue(ctx, sub)
		if n := failures.Count(); n != 1 {
			t.Errorf("%d failures logged for one claim the store refused", n)
		}
		r, rfail, _ := enabledLogged(t, &standIn{kind: "only", offering: true})
		r.dropTable(t, "push_retry")
		r.service.MailboxChanged(ctx, r.account)
		r.service.cfg.Behind.Wait()
		if n := rfail.Count(); n != 1 {
			t.Errorf("%d failures logged for a mailbox change that could not forget the retry", n)
		}
		_ = r.service.Disable(ctx, r.account.ID)
		if n := rfail.Count(); n < 2 {
			t.Errorf("%d failures logged after a switch-off that could not forget the retry too", n)
		}

		s, sfail, ssub := enabledLogged(t, &standIn{kind: "only", offering: true})
		_ = s.store.Close()
		if got := s.service.Received(ctx, []byte(`{"s":"`+ssub+`"}`), wait.Limit); got.Why != WhyServerFailed || sfail.Count() == 0 {
			t.Errorf("a registration the store could not read: why %q, %d logged", got.Why, sfail.Count())
		}
		if _, err := s.service.registrations(ctx); err == nil {
			t.Error("registrations: no error from a closed store")
		}
		if _, err := s.service.registrationsOf(ctx, s.account.ID); err == nil {
			t.Error("registrationsOf: no error from a closed store")
		}

		d, dfail, _ := enabledLogged(t, &standIn{kind: "only", offering: true})
		d.secrets.Err = errTest("the secret store is locked")
		d.service.SetDeviceToken(ctx, []byte{1, 2})
		d.service.cfg.Behind.Wait()
		if n := dfail.Count(); n != 1 {
			t.Errorf("%d failures logged for one device that would not read", n)
		}

		u, ufail := loggedRig(t, &standIn{kind: "only", offering: true})
		u.must(u.store.SavePushRegistration(ctx, store.PushRegistration{Subscription: "s1", PushURL: "not a url", Account: u.account, Method: "only", Handle: "h"}))
		if regs, err := u.service.registrations(ctx); err != nil || len(regs) != 0 || ufail.Count() != 1 {
			t.Fatalf("%d registrations, %v, %d logged", len(regs), err, ufail.Count())
		}
		_, _ = u.service.registrations(ctx)
		_, _ = u.service.registrationsOf(ctx, u.account.ID)
		if ufail.Count() != 1 {
			t.Errorf("%d failures logged for one unreadable row read three times", ufail.Count())
		}

		m := &standIn{kind: "only", offering: true}
		f, ffail := loggedRig(t, m)
		f.service.SetDeviceToken(ctx, token)
		f.service.cfg.Behind.Wait()
		f.must(f.service.Enable(ctx, f.account))
		m.mu.Lock()
		m.renewal, m.renewCause = Unknown, errRenewCause
		m.mu.Unlock()
		f.service.RenewAll(ctx)
		if n := ffail.Matching(errRenewCause); n != 1 {
			t.Errorf("%d failures logged with their cause for one failed renewal", n)
		}
		f.relay.refuseNext(1, 500, `{"error":"internal"}`)
		before := ffail.Count()
		f.service.SetDeviceToken(ctx, []byte{1, 2})
		f.service.cfg.Behind.Wait()
		if ffail.Count() != before+1 {
			t.Errorf("%d failures logged for one refused token", ffail.Count()-before)
		}
	}) {
		return
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }
