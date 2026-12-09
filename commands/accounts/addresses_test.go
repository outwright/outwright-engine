// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	accountscmd "github.com/outwright/outwright-engine/commands/accounts"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	accountservice "github.com/outwright/outwright-engine/services/accounts"
)

func (f *changeFixture) senders(id string) []accountscmd.SenderAddress {
	f.t.Helper()
	res, err := f.run("accounts.addresses", map[string]string{"id": id}, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return payload[accountscmd.AddressesAnswer](f.t, res).Addresses
}

func TestAddressesCommands(t *testing.T) {
	f := newChangeFixture(t)
	id := string(f.add(imapserver.Password).ID)
	if got := f.senders(id); len(got) != 0 {
		t.Fatalf("a new account has %+v", got)
	}
	if _, err := f.run("accounts.addresses.add", map[string]string{"id": id, "address": "info@example.org", "name": "Info"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.run("accounts.addresses.update", map[string]string{"id": id, "address": "info@example.org", "name": "Info",
		"signature": "-- Info", "own_signature": "yes"}, nil); err != nil {
		t.Fatal(err)
	}
	want := accountscmd.SenderAddress{Address: "info@example.org", Name: "Info", Signature: "-- Info", OwnSignature: true}
	if got := f.senders(id); len(got) != 1 || got[0] != want {
		t.Fatalf("got %+v", got)
	}
	if _, err := f.run("accounts.addresses.update", map[string]string{"id": id, "address": "nobody@example.org", "name": "X"}, nil); failCode(err) != protocol.CodeNotFound {
		t.Fatalf("an unknown address: %v", err)
	}
	if _, err := f.run("accounts.addresses.remove", map[string]string{"id": id, "address": "INFO@example.org"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.senders(id); len(got) != 0 {
		t.Fatalf("kept %+v", got)
	}
}

func TestAddressRefusedCarriesTheServersAnswer(t *testing.T) {
	f := newChangeFixture(t)
	id := string(f.add(imapserver.Password).ID)
	f.smtp.RefuseSender("info@example.org", 553)
	_, err := f.run("accounts.addresses.add", map[string]string{"id": id, "address": "info@example.org"}, nil)
	var fail *commands.Failure
	if !errors.As(err, &fail) || fail.Code != protocol.CodeRefused {
		t.Fatalf("got %v", err)
	}
	var refusal accountscmd.SenderRefusal
	if err := json.Unmarshal(fail.Payload, &refusal); err != nil || refusal.Code != 553 || refusal.Text == "" {
		t.Fatalf("payload %s: %v", fail.Payload, err)
	}
	if _, err := f.run("accounts.addresses.add", map[string]string{"id": id, "address": "not an address"}, nil); failCode(err) != protocol.CodeInvalidInput {
		t.Fatalf("a broken address: %v", err)
	}
	if got := f.senders(id); len(got) != 0 {
		t.Fatalf("kept %+v", got)
	}
}

// listing is an address source answering found.
type listing struct {
	found         []model.SenderAddress
	authoritative bool
}

func (l listing) Addresses(context.Context, model.Account) ([]model.SenderAddress, bool, error) {
	return l.found, l.authoritative, nil
}

func TestSuggestListsTheServersAddresses(t *testing.T) {
	f := newChangeFixture(t)
	id := string(f.add(imapserver.Password).ID)
	f.env.Accounts.Sources = []accountservice.AddressSource{listing{found: []model.SenderAddress{{Email: "info@example.org", Name: "Info"}}, authoritative: true}}
	res, err := f.run("accounts.addresses.suggest", map[string]string{"id": id}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := payload[accountscmd.SuggestAnswer](t, res)
	if !got.FromServer || len(got.Addresses) != 1 || got.Addresses[0].Address != "info@example.org" || got.Addresses[0].Name != "Info" {
		t.Fatalf("got %+v", got)
	}
}

func TestAddFromAnAuthoritativeListIsNotChecked(t *testing.T) {
	f := newChangeFixture(t)
	id := string(f.add(imapserver.Password).ID)
	f.smtp.RefuseSender("info@example.org", 553)
	f.smtp.RefuseSender("other@example.org", 553)
	f.env.Accounts.Sources = []accountservice.AddressSource{listing{found: []model.SenderAddress{{Email: "info@example.org"}}, authoritative: true}}
	if _, err := f.run("accounts.addresses.add", map[string]string{"id": id, "address": "info@example.org", "from_server": "yes"}, nil); err != nil {
		t.Fatal(err)
	}
	// An address the list does not have is checked, from_server or not.
	if _, err := f.run("accounts.addresses.add", map[string]string{"id": id, "address": "other@example.org", "from_server": "yes"}, nil); failCode(err) != protocol.CodeRefused {
		t.Fatalf("got %v", err)
	}
	if got := f.senders(id); len(got) != 1 || got[0].Address != "info@example.org" {
		t.Fatalf("got %+v", got)
	}
}

func TestAddFromANonAuthoritativeListIsChecked(t *testing.T) {
	f := newChangeFixture(t)
	id := string(f.add(imapserver.Password).ID)
	f.smtp.RefuseSender("info@example.org", 553)
	f.env.Accounts.Sources = []accountservice.AddressSource{listing{found: []model.SenderAddress{{Email: "info@example.org"}}}}
	if _, err := f.run("accounts.addresses.add", map[string]string{"id": id, "address": "info@example.org", "from_server": "yes"}, nil); failCode(err) != protocol.CodeRefused {
		t.Fatalf("got %v", err)
	}
}

// accounts.list names each account's extra addresses, as the From menu offers them.
func TestListNamesTheExtraAddresses(t *testing.T) {
	f := newChangeFixture(t)
	id := string(f.add(imapserver.Password).ID)
	if _, err := f.run("accounts.addresses.add", map[string]string{"id": id, "address": "info@example.org", "name": "Info"}, nil); err != nil {
		t.Fatal(err)
	}
	got := f.list()
	if len(got) != 1 || len(got[0].Senders) != 1 || got[0].Senders[0] != (accountscmd.Sender{Address: "info@example.org", Name: "Info"}) {
		t.Fatalf("listed %+v", got)
	}
}
