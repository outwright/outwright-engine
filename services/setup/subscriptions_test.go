// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/services/calendar"
)

const holidaysKey = "6f1d3c0e8b2a4d7e9a512c4b7e0f1a33"

func subscriptionsPart(d *device) *SubscriptionsPart {
	return NewSubscriptionsPart(SubscriptionsConfig{Store: d.store, Secrets: d.secrets})
}

// holidaysContent is the part's JSON from a device with one subscribed calendar.
func holidaysContent(t testing.TB) []byte {
	t.Helper()
	d := newDevice(t)
	addSubscription(t, d, holidaysKey, "Holidays", 0x2E9E6B, holidaysAddress)
	return exportPart(t, subscriptionsPart(d))
}

// A calendar here without its address (the secret store did not come back with a backup) gets
// the address filled in; its name and colour stay as the device has them.
func TestACalendarHereWithoutItsAddressGetsItFilledIn(t *testing.T) {
	content := holidaysContent(t)
	here := newDevice(t)
	addSubscription(t, here, holidaysKey, "Renamed here", 0x112233, "")

	r := importAll(subscriptionsPart(here), content)

	if !reflect.DeepEqual(r.Restored, []Item{calendarItem("Holidays")}) || len(r.Added) != 0 || len(r.Skipped) != 0 {
		t.Errorf("report %+v", r)
	}
	if v := secretOf(t, here.secrets, calendar.SubscriptionKey(holidaysKey)); v != holidaysAddress {
		t.Errorf("address %q", v)
	}
	held := subscriptionsOf(t, here)
	if len(held) != 1 || held[0].Calendar.Name != "Renamed here" || held[0].Calendar.Color != 0x112233 {
		t.Errorf("held %+v", held)
	}
}

func TestACalendarHereWithItsAddressIsLeftAsItIs(t *testing.T) {
	content := holidaysContent(t)
	here := newDevice(t)
	addSubscription(t, here, holidaysKey, "Holidays", 0x2E9E6B, "https://cal.example.org/other.ics")

	r := importAll(subscriptionsPart(here), content)

	if len(r.Restored) != 0 || len(r.Skipped) != 1 || r.Skipped[0].Reason != AlreadyHere {
		t.Errorf("report %+v", r)
	}
	if v := secretOf(t, here.secrets, calendar.SubscriptionKey(holidaysKey)); v != "https://cal.example.org/other.ics" {
		t.Errorf("address %q", v)
	}
}

// The file's key is a UUID, as the phone writes and reads it; the daemon's keys are 32 hex
// digits. Either way round, it is the same calendar.
func TestASubscriptionsKeyIsAUUIDInTheFile(t *testing.T) {
	content := holidaysContent(t)
	var doc struct {
		Calendars []struct {
			Key string `json:"key"`
		} `json:"calendars"`
	}
	if err := json.Unmarshal(content, &doc); err != nil || len(doc.Calendars) != 1 {
		t.Fatalf("%s %v", content, err)
	}
	if doc.Calendars[0].Key != "6F1D3C0E-8B2A-4D7E-9A51-2C4B7E0F1A33" {
		t.Errorf("key %q", doc.Calendars[0].Key)
	}

	phone := []byte(`{"calendars":[{"key":"6f1d3c0e-8b2a-4d7e-9a51-2c4b7e0f1a33","name":"Holidays","color":3368601,
		"address":"webcal://cal.example.org/s3cret/holidays.ics"}]}`)
	here := newDevice(t)
	addSubscription(t, here, holidaysKey, "Holidays", 0x2E9E6B, "")
	if r := importAll(subscriptionsPart(here), phone); !reflect.DeepEqual(r.Restored, []Item{calendarItem("Holidays")}) {
		t.Errorf("report %+v", r)
	}
	if v := secretOf(t, here.secrets, calendar.SubscriptionKey(holidaysKey)); v != holidaysAddress {
		t.Errorf("address %q", v)
	}

	fresh := newDevice(t)
	if r := importAll(subscriptionsPart(fresh), phone); !reflect.DeepEqual(r.Added, []Item{calendarItem("Holidays")}) {
		t.Errorf("report %+v", r)
	}
	held := subscriptionsOf(t, fresh)
	if len(held) != 1 || held[0].Key != holidaysKey || held[0].Host != "cal.example.org" || held[0].Calendar.Color != 3368601 {
		t.Errorf("held %+v", held)
	}
}

func TestASubscriptionOutOfShapeIsSkipped(t *testing.T) {
	long := strings.Repeat("a", 20_000)
	for _, address := range []string{"http://cal.example.org/x.ics", "not an address", "https:///nohost.ics",
		"https://cal.example.org/" + long} {
		content, _ := json.Marshal(map[string]any{"calendars": []map[string]any{{"key": "6f1d3c0e-8b2a-4d7e-9a51-2c4b7e0f1a33",
			"name": "Bad", "color": 1, "address": address}}})
		here := newDevice(t)
		r := importAll(subscriptionsPart(here), content)
		if !reflect.DeepEqual(r.Skipped, []Skip{{Item: calendarItem("Bad"), Reason: Failed}}) {
			t.Errorf("%.40s: report %+v", address, r)
		}
		if n := len(subscriptionsOf(t, here)); n != 0 {
			t.Errorf("%d kept", n)
		}
	}
}

// A calendar with the same address under another key is already here.
func TestACalendarWithTheSameAddressIsAlreadyHere(t *testing.T) {
	content := holidaysContent(t)
	here := newDevice(t)
	addSubscription(t, here, "00000000000040008000000000000001", "Mine", 0x112233, holidaysAddress)

	r := importAll(subscriptionsPart(here), content)

	if !reflect.DeepEqual(r.Skipped, []Skip{{Item: calendarItem("Holidays"), Reason: AlreadyHere}}) || len(r.Added) != 0 {
		t.Errorf("report %+v", r)
	}
	if n := len(subscriptionsOf(t, here)); n != 1 {
		t.Errorf("%d calendars", n)
	}
}

// subscriptionsPartSeeds are FuzzSubscriptionsPart's seeds, run as unit cases by
// TestSubscriptionsPartSeeds.
func subscriptionsPartSeeds(f testing.TB, add func(content []byte)) {
	add(holidaysContent(f))
	add([]byte(`{"calendars":[{"key":"x","name":"","color":-1,"address":""}]}`))
}

func TestSubscriptionsPartSeeds(t *testing.T) {
	subscriptionsPartSeeds(t, func(content []byte) { checkSubscriptionsPart(t, content) })
}

func checkSubscriptionsPart(t *testing.T, content []byte) {
	here := newDevice(t)
	part := subscriptionsPart(here)
	_, _ = part.Summary(content)
	_ = importAll(part, content)
	for _, s := range subscriptionsOf(t, here) {
		if v, _, _ := here.secrets.Get(calendar.SubscriptionKey(s.Key)); v.IsZero() {
			t.Errorf("a calendar kept without its address: %+v", s)
		}
	}
}
