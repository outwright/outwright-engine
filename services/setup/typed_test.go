// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/calendar"
	"github.com/outwright/outwright-engine/store"
)

// A setup made by hand with a typed passphrase, one brought in the background from another
// device, one synced and merged: what each opens with, adds once and leaves to the owner.
func TestSetupTypedHandoverAndSync(t *testing.T) {
	ctx := context.Background()

	if !t.Run("a file opens with the passphrase typed, none or a weak one makes no file, a wrong one asks and adds nothing", func(t *testing.T) {
		if file, _, err := sender(t).exchange().ExportTyped(ctx, ""); !errors.Is(err, ErrNotAPassphrase) || file != nil {
			t.Fatalf("without a passphrase: %d octets, %v", len(file), err)
		}
		typed := passphrase(t).Display()
		file, items, err := sender(t).exchange().ExportTyped(ctx, typed)
		if err != nil || len(items) == 0 {
			t.Fatalf("%v %v", items, err)
		}
		here := newDevice(t)
		if _, err := here.exchange().ImportTyped(ctx, file, " "+typed+" ", &scripted{}); err != nil || len(accountsOf(t, here.store)) != 1 {
			t.Fatalf("the passphrase typed: %v", err)
		}
		const own = "my dog Bruno chases cars on sundays"
		file, _, err = sender(t).exchange().ExportTyped(ctx, own)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := newDevice(t).exchange().ImportTyped(ctx, file, " "+own+" ", &scripted{}); err != nil {
			t.Errorf("the owner's own passphrase: %v", err)
		}
		if _, _, err := sender(t).exchange().ExportTyped(ctx, "hunter2"); !errors.Is(err, ErrWeakPassphrase) {
			t.Errorf("export: %v", err)
		}
		if _, err := newDevice(t).exchange().ImportTyped(ctx, []byte("x"), "  ", &scripted{}); !errors.Is(err, ErrNotAPassphrase) {
			t.Errorf("import: %v", err)
		}
		if _, err := newDevice(t).exchange().ImportTyped(ctx, []byte("x"), "hunter2", &scripted{}); errors.Is(err, ErrWeakPassphrase) || errors.Is(err, ErrNotAPassphrase) {
			t.Errorf("a weak passphrase is refused on opening: %v", err)
		}
		made, _, err := sender(t).exchange().ExportTyped(ctx, passphrase(t).Display())
		if err != nil {
			t.Fatal(err)
		}
		wrong := newDevice(t)
		asker := &scripted{}
		if _, err := wrong.exchange().ImportTyped(ctx, made, passphrase(t).Display(), asker); !errors.Is(err, ErrWrongPassphrase) || len(asker.asked) != 0 || len(accountsOf(t, wrong.store)) != 0 {
			t.Errorf("%v, asked %d", err, len(asker.asked))
		}
	}) {
		return
	}

	if !t.Run("a handover brought twice adds each once and keeps what the owner changed; one the Swift app wrote is read", func(t *testing.T) {
		typed := passphrase(t).Display()
		file, _, err := sender(t).exchange().ExportTyped(ctx, typed)
		if err != nil {
			t.Fatal(err)
		}
		here := newDevice(t)
		for range 2 {
			if _, err := here.exchange().ImportHandover(ctx, file, typed); err != nil {
				t.Fatal(err)
			}
		}
		if all := accountsOf(t, here.store); len(all) != 1 || all[0].Email != "pat@example.org" || len(subscriptionsOf(t, here)) != 1 {
			t.Fatalf("accounts %v", emails(all))
		}
		a := accountsOf(t, here.store)[0]
		a.Signature = "Changed since"
		mustSave(t, here.store, a)
		mustSet(t, here.secrets, accounts.PasswordKey(a.ID), "changed-password")
		report, err := here.exchange().ImportHandover(ctx, file, typed)
		if err != nil || accountsOf(t, here.store)[0].Signature != "Changed since" || secretOf(t, here.secrets, accounts.PasswordKey(a.ID)) != "changed-password" || len(report.Replaced) != 0 {
			t.Errorf("what the owner changed was replaced: %+v %v", report, err)
		}

		swift, err := os.ReadFile("testdata/swift-handover.outwright-setup")
		if err != nil {
			t.Fatal(err)
		}
		pass, err := os.ReadFile("testdata/swift-handover.passphrase")
		if err != nil {
			t.Fatal(err)
		}
		fresh := newDevice(t)
		report, err = fresh.exchange().ImportHandover(ctx, swift, string(pass))
		if err != nil || len(report.Skipped) != 0 || len(report.SignInAgain) != 0 {
			t.Fatalf("report %+v %v", report, err)
		}
		all := accountsOf(t, fresh.store)
		if len(all) != 1 || all[0].Email != "pat@example.org" || all[0].Signature != "Pat\nexample.org" || !strings.EqualFold(string(all[0].ID), "6f1c2e4a-8b3d-4c5e-9f20-1a2b3c4d5e6f") ||
			secretOf(t, fresh.secrets, accounts.PasswordKey(all[0].ID)) != "hunter2" {
			t.Fatalf("accounts %+v", all)
		}
		if on, _ := fresh.notifications.Notifies(ctx, all[0].ID); !on {
			t.Errorf("notifications %v", fresh.notifications.on)
		}
		subs := subscriptionsOf(t, fresh)
		if len(subs) != 1 || subs[0].Calendar.Name != "Holidays" || secretOf(t, fresh.secrets, calendar.SubscriptionKey(subs[0].Key)) != "https://cal.example.org/s3cret/holidays.ics" {
			t.Fatalf("subscriptions %+v", subs)
		}

		generated := passphrase(t).Display()
		bg, _, err := sender(t).exchange().ExportTyped(ctx, generated)
		if err != nil {
			t.Fatal(err)
		}
		bgHere := newDevice(t)
		var mu sync.Mutex
		var writes, first int
		bgHere.store.WatchGate(func(e store.GateEvent) {
			if e.Leave {
				return
			}
			mu.Lock()
			writes++
			if e.First {
				first++
			}
			mu.Unlock()
		})
		defer bgHere.store.WatchGate(nil)
		if _, err := bgHere.exchange().ImportTyped(model.OwnerFirst(ctx), bg, generated, &scripted{}); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if writes == 0 || first != 0 {
			t.Errorf("%d of the import's %d writes were the owner's", first, writes)
		}
	}) {
		return
	}

	if !t.Run("a sync leaves off the accounts and calendars named, remembers no answer and tells the parts it is a sync; an export tells the parts it is for a file", func(t *testing.T) {
		b := exportBundle(t, twoAccounts(t).exchange())
		here := newDevice(t)
		here.exchange().Sync(ctx, b, []string{"B@example.org"}, nil)
		if got := emails(accountsOf(t, here.store)); !slices.Equal(got, []string{"a@example.org"}) {
			t.Errorf("accounts %v", got)
		}
		if m := LoadMemory(here.secrets); len(m.LeftOff) != 0 || len(m.Kept) != 0 {
			t.Errorf("remembered %+v", m)
		}
		var seen []Choices
		part := choicePart{seen: &seen}
		pb := exportBundle(t, newDevice(t).exchange(part))
		newDevice(t).exchange(part).Sync(ctx, pb, nil, nil)
		if len(seen) != 1 || !seen[0].Sync {
			t.Errorf("choices %+v", seen)
		}
		d := newDevice(t)
		addSubscription(t, d, holidaysKey, "Holidays", 0x2E9E6B, holidaysAddress)
		calendars := newDevice(t)
		calendars.exchange().Sync(ctx, exportBundle(t, d.exchange()), []string{"6F1D3C0E8B2A4D7E9A512C4B7E0F1A33"}, nil)
		if len(subscriptionsOf(t, calendars)) != 0 {
			t.Error("a calendar left off was added")
		}
		var filed []Choices
		e := newDevice(t).exchange(carrierPart{choicePart{seen: &filed}})
		if _, _, err := e.Export(ctx, passphrase(t)); err != nil {
			t.Fatal(err)
		}
		exportBundle(t, e)
		if len(filed) != 2 || !filed[0].Handover || filed[1].Handover {
			t.Errorf("for a file: %+v, want the file's export only", filed)
		}
	}) {
		return
	}

	if !t.Run("a merge keeps the remote account the local lacks and drops what is not kept, carries an unknown part and keeps the local over a hostile remote", func(t *testing.T) {
		local, remote := merging(t)
		merged, err := local.exchange().MergeBundle(ctx, remote, func(part, item string) bool { return part == AccountsPartName && item == "b@example.org" })
		if err != nil {
			t.Fatal(err)
		}
		if got := accountsIn(t, merged); len(got) != 2 || got["a@example.org"] != "Here" || got["b@example.org"] != "Owner" {
			t.Errorf("merged accounts %v", got)
		}
		merged, err = local.exchange().MergeBundle(ctx, remote, func(part, item string) bool { return part == "subscriptions" && item == holidaysKey })
		if err != nil || len(accountsIn(t, merged)) != 1 || !slices.Equal(calendarsIn(t, merged), []string{"Holidays"}) {
			t.Errorf("merged accounts %v, calendars %v, %v", accountsIn(t, merged), calendarsIn(t, merged), err)
		}
		future := exportBundle(t, newDevice(t).exchange(futurePart{}))
		merged, err = newDevice(t).exchange().MergeBundle(ctx, future, func(string, string) bool { return true })
		if held, ok := merged.Parts["future"]; err != nil || !ok || !bytes.Equal(held.Content, future.Parts["future"].Content) || held.Version != 1 || held.Title != "Future things" {
			t.Errorf("the unknown part %+v %v", held, err)
		}
		local2, hostile := merging(t)
		hostile.Parts[AccountsPartName] = remotePart(`{"accounts":7}`)
		merged, err = local2.exchange().MergeBundle(ctx, hostile, func(string, string) bool { return true })
		if got := accountsIn(t, merged); err != nil || len(got) != 1 || got["a@example.org"] != "Here" {
			t.Errorf("merged accounts %v %v", got, err)
		}
		d := newDevice(t)
		mergeSeeds(t, func(l, r []byte) {
			checkMerge(t, d.accountsPart(), "accounts", l, r)
			checkMerge(t, subscriptionsPart(d), "calendars", l, r)
		})
	}) {
		return
	}

	if !t.Run("a merged report keeps every list", func(t *testing.T) {
		var one, other Report
		for _, r := range []*Report{&one, &other} {
			v := reflect.ValueOf(r).Elem()
			for i := range v.NumField() {
				f := v.Field(i)
				f.Set(reflect.Append(f, reflect.Zero(f.Type().Elem())))
			}
		}
		one.Merge(other)
		v := reflect.ValueOf(one)
		for i := range v.NumField() {
			if n := v.Field(i).Len(); n != 2 {
				t.Errorf("%s has %d lines, want 2", v.Type().Field(i).Name, n)
			}
		}
	}) {
		return
	}
}
