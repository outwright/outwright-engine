// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/outwright/outwright-engine/model"
)

func withAddresses(t testing.TB, s accountsSender, list ...model.SenderAddress) accountsSender {
	t.Helper()
	s.password.Addresses = list
	mustSave(t, s.store, s.password)
	return s
}

func addressesHere(t testing.TB, d *device, email string) []model.SenderAddress {
	t.Helper()
	for _, a := range accountsOf(t, d.store) {
		if a.Email == email {
			return a.Addresses
		}
	}
	t.Fatalf("no account %s", email)
	return nil
}

func TestSenderAddressesMoveWithTheAccount(t *testing.T) {
	list := []model.SenderAddress{{Email: "info@example.org", Name: "Info", Signature: "-- Info", OwnSignature: true}}
	s := withAddresses(t, newAccountsSender(t), list...)
	here := newDevice(t)
	importAll(receiver(here.store, here.secrets, receiverOptions{}), s.content(t, "client-a"))
	if got := addressesHere(t, here, "pat@example.org"); !reflect.DeepEqual(got, list) {
		t.Fatalf("got %+v", got)
	}
}

func TestAnAccountHereTakesTheFilesOtherAddresses(t *testing.T) {
	s := withAddresses(t, newAccountsSender(t), model.SenderAddress{Email: "info@example.org"}, model.SenderAddress{Email: "sales@example.org"})
	here := newDevice(t)
	mine := passwordAccount("pat@example.org")
	mine.Addresses = []model.SenderAddress{{Email: "INFO@example.org", Name: "Mine"}}
	mustSave(t, here.store, mine)
	r := importAll(receiver(here.store, here.secrets, receiverOptions{}), s.content(t, "client-a"))
	want := []model.SenderAddress{{Email: "INFO@example.org", Name: "Mine"}, {Email: "sales@example.org"}}
	if got := addressesHere(t, here, "pat@example.org"); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if !reflect.DeepEqual(r.Replaced, []Item{accountItem("pat@example.org")}) {
		t.Fatalf("report %+v", r)
	}
}

func TestBrokenAddressesDropAloneFromTheAccount(t *testing.T) {
	s := withAddresses(t, newAccountsSender(t), model.SenderAddress{Email: "info@example.org"})
	content := bytes.Replace(s.content(t, "client-a"), []byte(`"info@example.org"`), []byte(`"info\r\n@example.org"`), 1)
	here := newDevice(t)
	r := importAll(receiver(here.store, here.secrets, receiverOptions{}), content)
	if len(r.Added) != 2 {
		t.Fatalf("report %+v", r)
	}
	if got := addressesHere(t, here, "pat@example.org"); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}
