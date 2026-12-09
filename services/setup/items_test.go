// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"errors"
	"reflect"
	"testing"

	adapter "github.com/outwright/outwright-engine/adapters/setup"
	"github.com/outwright/outwright-engine/platform/fake"
)

func TestAccountsAndCalendarsAreListedWithoutTheSecretStore(t *testing.T) {
	d := newDevice(t)
	mustSave(t, d.store, passwordAccount("pat@example.org"))
	addSubscription(t, d, holidaysKey, "Holidays", 0x2E9E6B, "")
	locked := &fake.Secrets{Err: errors.New("locked")}
	ctx := context.Background()

	accountsPart := NewAccountsPart(AccountsConfig{Store: d.store, Secrets: locked, Providers: providers(false, "")})
	if got := accountsPart.Items(ctx); !reflect.DeepEqual(got, []Item{accountItem("pat@example.org")}) {
		t.Errorf("accounts %+v", got)
	}
	calendars := NewSubscriptionsPart(SubscriptionsConfig{Store: d.store, Secrets: locked})
	if got := calendars.Items(ctx); !reflect.DeepEqual(got, []Item{calendarItem("Holidays")}) {
		t.Errorf("calendars %+v", got)
	}
	// What needs the secret store is unavailable, never made without it.
	if _, err := accountsPart.Export(ctx); !errors.Is(err, adapter.ErrUnavailable) {
		t.Errorf("export %v", err)
	}
	if _, err := calendars.Export(ctx); !errors.Is(err, adapter.ErrUnavailable) {
		t.Errorf("export %v", err)
	}
}

func TestTheExchangeListsWhatTheFileWouldCarry(t *testing.T) {
	e := sender(t).exchange()
	pass, err := adapter.GeneratePassphrase()
	if err != nil {
		t.Fatal(err)
	}
	_, carried, err := e.Export(context.Background(), pass)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.Items(context.Background()); !reflect.DeepEqual(got, carried) || len(carried) != 2 {
		t.Errorf("items %+v, carried %+v", got, carried)
	}
}
