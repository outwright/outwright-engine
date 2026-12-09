// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/relay"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/store"
)

// handedRegistry is what the phone's handover hands over for the rig's account: the relay device,
// one JMAP registration with its keys, under the account id as the Swift engine wrote it (upper
// case), and an address issued and dropped for another account.
func handedRegistry(g *rig, other model.Account) Handed {
	keys, err := relay.GenerateKeys()
	g.must(err)
	return Handed{
		Device: &HandedDevice{ID: "device-1", Secret: "device-secret", Token: []byte{0xAB, 0xCD}},
		Registrations: []HandedRegistration{{
			Account: strings.ToUpper(string(g.account.ID)), Subscription: "sub-1",
			PushURL: g.relay.srv.URL + "/v1/push/sub-1", Method: KindJMAP, Handle: "jmap-1", Keys: keys.Raw(),
		}},
		Issued: []HandedIssued{{
			Account: string(other.ID), Subscription: "sub-2", PushURL: g.relay.srv.URL + "/v1/push/sub-2",
			Method: "worker", Handle: "channel-2", Address: g.relay.srv.URL + "/v1/channels/channel-2",
		}},
		Dropped: []string{string(other.ID)},
	}
}

// The handover's registry comes into the engine as it was: the device with its secret and token,
// each registration under the engine's account with its method secret and renewals started, each
// issued address and each dropped flag; push is on for the account without anything asked of the
// relay or the mail server.
func TestAHandedRegistryKeepsEveryRegistration(t *testing.T) {
	g, _ := jmapRig(t)
	other := g.another()
	h := handedRegistry(g, other)
	before := g.relay.requestCount()
	imported, err := g.service.ImportRegistry(ctx, h, []model.Account{g.account, other})
	g.must(err)
	if imported.Registrations != 1 || imported.Issued != 1 || imported.Skipped != 0 {
		t.Fatalf("imported %+v", imported)
	}
	if g.relay.requestCount() != before {
		t.Fatal("the relay was asked")
	}
	if !g.service.IsEnabled(ctx, g.account.ID) {
		t.Fatal("push not on")
	}
	r := g.registration(g.account.ID)
	if r.Account.ID != g.account.ID || r.Subscription != "sub-1" || r.Handle != "jmap-1" || r.Method != KindJMAP {
		t.Fatalf("registration %+v", r)
	}
	secret, ok, err := g.service.Secret(ctx, "sub-1")
	if err != nil || !ok || !bytes.Equal(secret, h.Registrations[0].Keys) {
		t.Fatalf("secret %x %v %v", secret, ok, err)
	}
	device, tokenKept, ok, err := g.service.device(ctx)
	if err != nil || !ok || device.ID != "device-1" || device.Secret != "device-secret" || !bytes.Equal(tokenKept, []byte{0xAB, 0xCD}) {
		t.Fatalf("device %+v %x %v %v", device, tokenKept, ok, err)
	}
	if claimed, err := g.store.ClaimPushRenewal(ctx, "sub-1", g.clock.Now(), RenewEvery); err != nil || !claimed {
		t.Fatalf("renewals not started: %v %v", claimed, err)
	}
	if on, err := g.store.HasMark(ctx, g.account.ID, store.MarkPushes); err != nil || !on {
		t.Fatalf("no push mark: %v", err)
	}
	if a := g.service.Address(ctx, other.ID); a == nil || a.String() != h.Issued[0].Address {
		t.Fatalf("issued %v", a)
	}
	if !g.service.AddressDropped(ctx, other.ID) {
		t.Fatal("dropped flag lost")
	}
}

// An interrupted handover hands the same registry again: nothing is doubled.
func TestAHandedRegistryTwiceIsKeptOnce(t *testing.T) {
	g, _ := jmapRig(t)
	other := g.another()
	h := handedRegistry(g, other)
	for range 2 {
		if _, err := g.service.ImportRegistry(ctx, h, []model.Account{g.account, other}); err != nil {
			t.Fatal(err)
		}
	}
	if regs := g.registrations(); len(regs) != 1 {
		t.Fatalf("registrations %+v", regs)
	}
}

// A registration of an account the engine does not hold, or one out of shape, is passed over and
// counted; nothing of it is kept, its secret neither.
func TestAHandedRegistrationWithoutItsAccountIsSkipped(t *testing.T) {
	g, _ := jmapRig(t)
	h := handedRegistry(g, g.account)
	h.Issued, h.Dropped = nil, nil
	h.Registrations = append(h.Registrations,
		HandedRegistration{Account: "11111111-2222-3333-4444-555555555555", Subscription: "sub-9",
			PushURL: g.relay.srv.URL + "/v1/push/sub-9", Method: KindJMAP, Handle: "jmap-9", Keys: []byte{1}},
		HandedRegistration{Account: string(g.account.ID), Subscription: "sub-8", PushURL: "not a url", Method: KindJMAP,
			Handle: "jmap-8"})
	imported, err := g.service.ImportRegistry(ctx, h, []model.Account{g.account})
	g.must(err)
	if imported.Registrations != 1 || imported.Skipped != 2 {
		t.Fatalf("imported %+v", imported)
	}
	if _, ok, _ := g.service.Secret(ctx, "sub-9"); ok {
		t.Fatal("a skipped registration's secret was kept")
	}
}

// A device the engine registered itself is kept: the handed one never replaces it.
func TestAHandedDeviceNeverReplacesTheEnginesOwn(t *testing.T) {
	g, _ := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	own, _, _, _ := g.service.device(ctx)
	h := handedRegistry(g, g.account)
	h.Registrations, h.Issued, h.Dropped = nil, nil, nil
	if _, err := g.service.ImportRegistry(ctx, h, []model.Account{g.account}); err != nil {
		t.Fatal(err)
	}
	if kept, _, _, _ := g.service.device(ctx); kept.ID != own.ID {
		t.Fatalf("device %q, want %q", kept.ID, own.ID)
	}
}

// An account the engine already has push on for keeps its own registration: the handed one is
// passed over, so the account never has two (one renewed and pushing beside the other, and one
// left behind by a switch off).
func TestAHandedRegistryDoublesNoAccountsPush(t *testing.T) {
	g, server := jmapRig(t)
	g.service.SetDeviceToken(ctx, token)
	g.must(g.service.Enable(ctx, g.account))
	own := g.registration(g.account.ID)
	imported, err := g.service.ImportRegistry(ctx, handedRegistry(g, g.another()), []model.Account{g.account})
	g.must(err)
	if got := g.registration(g.account.ID); got.Subscription != own.Subscription {
		t.Fatalf("the account's push is %+v, was %+v", got, own)
	}
	if imported.Registrations != 0 || imported.Skipped == 0 {
		t.Fatalf("imported %+v", imported)
	}
	if _, ok, _ := g.service.Secret(ctx, "sub-1"); ok {
		t.Fatal("the handed registration's secret was kept")
	}
	g.must(g.service.Disable(ctx, g.account.ID))
	if len(g.registrations()) != 0 || len(server.subscriptions()) != 0 {
		t.Fatalf("after a switch off: %+v", g.registrations())
	}
}

// importRegistrySeeds are FuzzImportRegistry's seeds, run as unit cases by TestImportRegistrySeeds.
func importRegistrySeeds(_ testing.TB, add func(raw []byte)) {
	add([]byte(`{"device":{"id":"d","secret":"s","token":"qw=="},"registrations":[{"account":"x","subscription":"s","push_url":"https://r.example.org/p","method":"jmap","handle":"h","keys":"AQ=="}]}`))
	add([]byte(`{"issued":[{"account":"x","subscription":"s","push_url":"::","method":"worker","handle":"","address":"http://[::1"}],"dropped":["x",""]}`))
	add([]byte(`{"registrations":[{"account":"","push_url":""}],"device":{}}`))
}

func TestImportRegistrySeeds(t *testing.T) {
	importRegistrySeeds(t, func(raw []byte) { checkImportRegistry(t, raw) })
}

func checkImportRegistry(t *testing.T, raw []byte) {
	var h Handed
	if json.Unmarshal(raw, &h) != nil {
		return
	}
	g, _ := jmapRig(t)
	for i := range h.Registrations {
		if h.Registrations[i].Account == "x" {
			h.Registrations[i].Account = string(g.account.ID)
		}
	}
	if _, err := g.service.ImportRegistry(ctx, h, []model.Account{g.account}); err != nil {
		t.Fatalf("%q: %v", raw, err)
	}
}
