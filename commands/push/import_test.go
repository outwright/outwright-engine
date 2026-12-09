// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/protocol"
	pushsvc "github.com/outwright/outwright-engine/services/push"
)

func handedJSON(t *testing.T, account string) []byte {
	t.Helper()
	data, err := json.Marshal(pushsvc.Handed{
		Device: &pushsvc.HandedDevice{ID: "device-1", Secret: "s", Token: []byte{1}},
		Registrations: []pushsvc.HandedRegistration{{Account: account, Subscription: "sub-1",
			PushURL: "https://push.example.org/v1/push/sub-1", Method: "jmap", Handle: "h1", Keys: []byte{1, 2}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The handed registry, given whole, reaches the service as it was, with every account the
// engine holds; the answer is what was kept.
func TestImportRegistryHandsTheRegistryOver(t *testing.T) {
	f := newFixture(t, true)
	f.svc.imported = pushsvc.Imported{Registrations: 1}
	data := handedJSON(t, string(f.account.ID))
	res, err := f.run("push.import_registry", map[string]string{"data": base64.StdEncoding.EncodeToString(data)}, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[pushsvc.Imported](t, res); got.Registrations != 1 {
		t.Fatalf("answered %+v", got)
	}
	if len(f.svc.handed) != 1 || len(f.svc.handed[0].Registrations) != 1 ||
		f.svc.handed[0].Registrations[0].Handle != "h1" || f.svc.handed[0].Device == nil {
		t.Fatalf("handed %+v", f.svc.handed)
	}
	if len(f.svc.held) != 1 || f.svc.held[0].ID != f.account.ID {
		t.Fatalf("held %+v", f.svc.held)
	}
}

// An upload (transfer.upload) is taken as the job starts, then handed over.
func TestImportRegistryTakesAnUpload(t *testing.T) {
	f := newFixture(t, true)
	ts := transfer.New()
	f.reg = commands.NewRegistry()
	for _, s := range append(Commands(Deps{Push: f.svc, Accounts: accounts{f.account}, Transfers: ts}), transfer.Commands(ts)...) {
		f.reg.Add(s)
	}
	data := handedJSON(t, string(f.account.ID))
	started, err := f.run("transfer.upload", map[string]string{"size": strconv.Itoa(len(data)), "data": base64.StdEncoding.EncodeToString(data)}, true)
	if err != nil {
		t.Fatal(err)
	}
	token := payload[transfer.UploadAnswer](t, started).Upload
	spec, resolved, err := f.reg.Resolve("push.import_registry", map[string]string{"upload": token})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := spec.Prepare(ctx, commands.Request{Params: resolved, Owner: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := spec.Run(ctx, commands.Request{Params: resolved, Owner: true, Prepared: prepared}, nil); err != nil {
		t.Fatal(err)
	}
	if len(f.svc.handed) != 1 || len(f.svc.handed[0].Registrations) != 1 {
		t.Fatalf("handed %+v", f.svc.handed)
	}
}

// Only the owner's own connection hands a registry over; a registry that is not one, or a build
// without push, keeps nothing.
func TestImportRegistryRefusals(t *testing.T) {
	data := base64.StdEncoding.EncodeToString(handedJSON(t, "a"))
	f := newFixture(t, true)
	if _, err := f.run("push.import_registry", map[string]string{"data": data}, false); code(err) != protocol.CodeRefused {
		t.Fatalf("on another connection: %v", err)
	}
	for _, bad := range []string{"not base64!", base64.StdEncoding.EncodeToString([]byte("not json"))} {
		if _, err := f.run("push.import_registry", map[string]string{"data": bad}, true); code(err) != protocol.CodeResolveFailed {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	if len(f.svc.handed) != 0 {
		t.Fatalf("handed %+v", f.svc.handed)
	}
	if _, err := newFixture(t, false).run("push.import_registry", map[string]string{"data": data}, true); code(err) != pushsvc.CodeNotOffered {
		t.Fatalf("without push: %v", err)
	}
}

// Off the owner's own connection the upload is not even taken: it stays for the client that sent
// it, and nothing is read from it.
func TestImportRegistryOffTheOwnersConnectionTakesNoUpload(t *testing.T) {
	f := newFixture(t, true)
	ts := transfer.New()
	f.reg = commands.NewRegistry()
	for _, s := range append(Commands(Deps{Push: f.svc, Accounts: accounts{f.account}, Transfers: ts}), transfer.Commands(ts)...) {
		f.reg.Add(s)
	}
	data := handedJSON(t, string(f.account.ID))
	started, err := f.run("transfer.upload", map[string]string{"size": strconv.Itoa(len(data)), "data": base64.StdEncoding.EncodeToString(data)}, true)
	if err != nil {
		t.Fatal(err)
	}
	token := payload[transfer.UploadAnswer](t, started).Upload
	spec, resolved, err := f.reg.Resolve("push.import_registry", map[string]string{"upload": token})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := spec.Prepare(ctx, commands.Request{Params: resolved}); code(err) != protocol.CodeRefused {
		t.Fatalf("prepared off the owner's connection: %v", err)
	}
	if got, err := ts.Take(token); err != nil || string(got) != string(data) {
		t.Fatalf("the upload went: %v", err)
	}
}
