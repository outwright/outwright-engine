// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	pushsvc "github.com/outwright/outwright-engine/services/push"
)

// push.received hands the service the payload and the budget, and answers the account, why and
// the notices, as mail.new_notices shapes them.
func TestReceivedAnswersTheNotices(t *testing.T) {
	f := newFixture(t, true)
	plain := model.MessageRow{ID: 7, Account: f.account.ID, From: model.Address{Name: "Bo", Email: "bo@example.org"},
		Subject: "Hej", InboxClass: model.InboxFocused}
	sealed := model.MessageRow{ID: 8, Account: f.account.ID, From: model.Address{Email: "eva@example.org"}, Subject: "secret",
		IsProtected: true, InboxClass: model.InboxOther}
	f.svc.received = pushsvc.Received{Account: f.account.ID, Known: true, Why: pushsvc.WhyFound, Mail: []model.MessageRow{plain, sealed}}
	raw := []byte(`{"aps":{"mutable-content":1},"s":"sub-1"}`)
	r, err := f.run("push.received", map[string]string{"payload": base64.StdEncoding.EncodeToString(raw), "budget_ms": "1500"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.svc.pushed) != 1 || string(f.svc.pushed[0]) != string(raw) || f.svc.budgets[0] != 1500*time.Millisecond {
		t.Fatalf("given %q %v", f.svc.pushed, f.svc.budgets)
	}
	got := payload[ReceivedAnswer](t, r)
	if got.Account != string(f.account.ID) || !got.Known || got.Why != "found" || len(got.Notices) != 2 {
		t.Fatalf("answer %+v", got)
	}
	if n := got.Notices[0]; n.Message != plain.ID.Wire() || n.Subject != "Hej" || n.From.Email != "bo@example.org" || !n.Focused {
		t.Fatalf("notice %+v", n)
	}
	if n := got.Notices[1]; n.Subject != "" || !n.Protected || n.Focused {
		t.Fatalf("a protected notice %+v", n)
	}
}

// An unknown subscription is an answer, never a failure: the extension shows the push as it came.
func TestReceivedUnknownIsAnAnswer(t *testing.T) {
	f := newFixture(t, true)
	f.svc.received = pushsvc.Received{Why: pushsvc.WhyUnknownSubscription}
	r, err := f.run("push.received", map[string]string{"payload": base64.StdEncoding.EncodeToString([]byte(`{"s":"gone"}`))}, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[ReceivedAnswer](t, r); got.Known || got.Account != "" || got.Why != "unknownSubscription" || got.Notices == nil {
		t.Fatalf("answer %+v", got)
	}
	// A payload that does not decode, or is too long to be ours, is no subscription's either.
	for _, bad := range []string{"not base64!", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 10_000)))} {
		r, err := f.run("push.received", map[string]string{"payload": bad}, true)
		if got := payload[ReceivedAnswer](t, r); err != nil || got.Known || got.Why != "unknownSubscription" {
			t.Fatalf("%.20q: %+v %v", bad, got, err)
		}
	}
	if len(f.svc.pushed) != 1 {
		t.Fatalf("the service was given %d payloads", len(f.svc.pushed))
	}
}

// The budget is the extension's: the standard one when not given, never more than a minute, and
// one of no time at all is refused.
func TestReceivedBudget(t *testing.T) {
	f := newFixture(t, true)
	p := base64.StdEncoding.EncodeToString([]byte(`{"s":"sub-1"}`))
	for _, params := range []map[string]string{{"payload": p}, {"payload": p, "budget_ms": "600000"}} {
		if _, err := f.run("push.received", params, true); err != nil {
			t.Fatal(err)
		}
	}
	if f.svc.budgets[0] != 20*time.Second || f.svc.budgets[1] != time.Minute {
		t.Fatalf("budgets %v", f.svc.budgets)
	}
	for _, bad := range []string{"-5", "0"} {
		if _, err := f.run("push.received", map[string]string{"payload": p, "budget_ms": bad}, true); code(err) != protocol.CodeResolveFailed {
			t.Errorf("%q: %v", bad, err)
		}
	}
}
