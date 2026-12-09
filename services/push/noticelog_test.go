// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"path/filepath"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/diagnostics"
	"github.com/outwright/outwright-engine/store"
)

func journalOn(t *testing.T) *diagnostics.Journal {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "outwright.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return diagnostics.New(diagnostics.Config{Store: db})
}

func TestTheFingerprintIsTheRelays(t *testing.T) {
	// The relay logs the first 8 hex digits of the subscription id's SHA-256 (relay
	// internal/api/push.go); the same value lets a push be followed across both logs.
	if got := Fingerprint("sub-1"); got != "0a80627d" {
		t.Fatalf("got %q", got)
	}
}

// A push's note is in the journal by its account, why and what was shown; never the mail.
func TestANoticeIsNotedInTheJournal(t *testing.T) {
	j := journalOn(t)
	log := NoticeLog{Journal: j}
	account := model.NewAccountID()
	log.Note(account, "sub-1", WhyFound, ShownDetails)
	log.Note(account, "sub-1", WhyNothingNew, "")
	entries, err := j.Entries(ctx, 0, 10)
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries %+v %v", entries, err)
	}
	if e := entries[1]; e.Area != diagnostics.AreaPush || e.Account != account || e.Code != "found.details" || e.Retryable {
		t.Fatalf("first %+v", e)
	}
	if e := entries[0]; e.Code != "nothing_new" {
		t.Fatalf("second %+v", e)
	}
}

// A push of a subscription no account has is noted by the subscription's fingerprint.
func TestAnUnknownSubscriptionIsNotedByItsFingerprint(t *testing.T) {
	j := journalOn(t)
	NoticeLog{Journal: j}.Note("", "sub-1", WhyUnknownSubscription, ShownPlain)
	entries, _ := j.Entries(ctx, 0, 10)
	if len(entries) != 1 || entries[0].Account != "0a80627d" || entries[0].Code != "unknown_subscription.plain" {
		t.Fatalf("entries %+v", entries)
	}
}

// A why or a shown that is none of ours is noted as unknown, never as its text; a log without a
// journal notes nothing and never fails.
func TestOddNotesAreNotedAsUnknown(t *testing.T) {
	j := journalOn(t)
	account := model.NewAccountID()
	NoticeLog{Journal: j}.Note(account, "sub-1", Why("Hello World"), Shown("anna@example.org"))
	entries, _ := j.Entries(ctx, 0, 10)
	if len(entries) != 1 || entries[0].Code != "unknown" {
		t.Fatalf("entries %+v", entries)
	}
	NoticeLog{}.Note(account, "sub-1", WhyFound, ShownPlain)
}

// Every why reads back from its wire value, as the extension's answer carries it.
func TestWhyValuesAreTheSwiftEngines(t *testing.T) {
	for why, code := range map[Why]string{WhyFound: "found", WhyNothingNew: "nothing_new", WhyAllRead: "all_read",
		WhyAlreadyAnnounced: "already_announced", WhyRestarted: "restarted", WhyUnknownSubscription: "unknown_subscription",
		WhySignInFailed: "sign_in_failed", WhyServerFailed: "server_failed", WhyOutOfTime: "out_of_time"} {
		if got := why.code(); got != code {
			t.Errorf("%s: %q, want %q", why, got, code)
		}
	}
}

// What the extension showed for a push is noted by the push's account, by the subscription's
// fingerprint when no account has it, and not at all for a payload that names no subscription.
func TestShownIsNotedByThePushesAccount(t *testing.T) {
	g, _, _, payload := pushedRig(t)
	j := journalOn(t)
	g.journal = j
	g.service = g.relaunched()
	g.service.Shown(ctx, payload, WhyFound, ShownDetails)
	g.service.Shown(ctx, apnsPayload("gone"), WhyUnknownSubscription, ShownPlain)
	g.service.Shown(ctx, []byte(`{"aps":{}}`), WhyNothingNew, ShownPlain)
	entries, err := j.Entries(ctx, 0, 10)
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries %+v %v", entries, err)
	}
	if e := entries[1]; e.Area != diagnostics.AreaPush || e.Account != g.account.ID || e.Code != "found.details" {
		t.Fatalf("the account's %+v", e)
	}
	if e := entries[0]; e.Account != model.AccountID(Fingerprint("gone")) || e.Code != "unknown_subscription.plain" {
		t.Fatalf("no account's %+v", e)
	}
}
