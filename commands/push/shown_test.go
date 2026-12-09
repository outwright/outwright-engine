// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"encoding/base64"
	"testing"

	pushsvc "github.com/outwright/outwright-engine/services/push"
)

// push.shown hands the service the payload, why the push came to what it did and what the
// notification showed, for the journal.
func TestShownIsGivenToTheService(t *testing.T) {
	f := newFixture(t, true)
	raw := []byte(`{"aps":{"mutable-content":1},"s":"sub-1"}`)
	params := map[string]string{"payload": base64.StdEncoding.EncodeToString(raw), "why": "found", "shown": "details"}
	if _, err := f.run("push.shown", params, true); err != nil {
		t.Fatal(err)
	}
	if len(f.svc.shown) != 1 || string(f.svc.shown[0].payload) != string(raw) || f.svc.shown[0].why != pushsvc.WhyFound ||
		f.svc.shown[0].shown != pushsvc.ShownDetails {
		t.Fatalf("given %+v", f.svc.shown)
	}
}

// A why or a shown that is none of the journal's is refused before the service sees it, and a
// payload that does not decode notes nothing.
func TestShownRefusesWhatIsNoneOfOurs(t *testing.T) {
	f := newFixture(t, true)
	p := base64.StdEncoding.EncodeToString([]byte(`{"s":"sub-1"}`))
	for _, params := range []map[string]string{
		{"payload": p, "why": "Hello World", "shown": "plain"},
		{"payload": p, "why": "found", "shown": "anna@example.org"},
	} {
		if _, _, err := f.reg.Resolve("push.shown", params); err == nil {
			t.Errorf("%v resolved", params)
		}
	}
	if _, err := f.run("push.shown", map[string]string{"payload": "not base64!", "why": "found", "shown": "plain"}, true); err != nil {
		t.Fatal(err)
	}
	if len(f.svc.shown) != 0 {
		t.Fatalf("noted %+v", f.svc.shown)
	}
}
