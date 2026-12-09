// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

const (
	englishDefault = "Sent from Outwright for iOS"
	swedishDefault = "Skickat från Outwright för iOS"
)

// swedishRule is a device whose default is the Swedish one; both languages' are defaults.
var swedishRule = SignatureRule{
	IsDefault:   func(s string) bool { return s == englishDefault || s == swedishDefault },
	DefaultHere: func() string { return swedishDefault },
}

// signed is a device with one password account, signed as given, its part under rule.
type signed struct {
	*device
	account model.Account
	rule    SignatureRule
}

func newSigned(t testing.TB, signature, password string, rule SignatureRule) signed {
	t.Helper()
	a := passwordAccount("pat@example.org")
	a.Signature = signature
	return signed{device: oneAccount(t, a, password), account: a, rule: rule}
}

func (s signed) part() *AccountsPart {
	return NewAccountsPart(AccountsConfig{Store: s.store, Secrets: s.secrets, Providers: providers(false, ""),
		Signatures: s.rule})
}

func (s signed) signature(t testing.TB) string { return accountsOf(t, s.store)[0].Signature }

// pair is the same account (another id, as on another device) signed there and here.
func pair(t testing.TB, there, here string) ([]byte, signed) {
	t.Helper()
	return exportPart(t, newSigned(t, there, "hunter2", swedishRule).part()), newSigned(t, here, "hunter2", swedishRule)
}

func emptyDevicePart(t testing.TB, d *device, rule SignatureRule) *AccountsPart {
	return NewAccountsPart(AccountsConfig{Store: d.store, Secrets: d.secrets, Providers: providers(false, ""), Signatures: rule})
}

func TestANewAccountWithTheDefaultSignatureGetsThisDevicesDefault(t *testing.T) {
	content := exportPart(t, newSigned(t, englishDefault, "hunter2", swedishRule).part())
	empty := newDevice(t)

	_ = importAll(emptyDevicePart(t, empty, swedishRule), content)

	if got := accountsOf(t, empty.store)[0].Signature; got != swedishDefault {
		t.Errorf("signature %q", got)
	}
}

func TestANewAccountWithAHandwrittenSignatureKeepsIt(t *testing.T) {
	content := exportPart(t, newSigned(t, "Pat, Example Org", "hunter2", swedishRule).part())
	empty := newDevice(t)

	_ = importAll(emptyDevicePart(t, empty, swedishRule), content)

	if got := accountsOf(t, empty.store)[0].Signature; got != "Pat, Example Org" {
		t.Errorf("signature %q", got)
	}
}

func TestHandwrittenOnBothThatDifferIsASignatureDifference(t *testing.T) {
	content, here := pair(t, "Pat at work", "Pat on the phone")

	ds := here.part().Differences(context.Background(), content)
	if len(ds) != 1 || ds[0].Kind != DifferenceSignature || ds[0].ID != "signature:pat@example.org" {
		t.Fatalf("differences %+v", ds)
	}
	if ds[0].Here != "Pat on the phone" || ds[0].There != "Pat at work" {
		t.Errorf("summaries %q %q", ds[0].Here, ds[0].There)
	}

	_ = importAll(here.part(), content)
	if got := here.signature(t); got != "Pat on the phone" {
		t.Errorf("kept: %q", got)
	}

	r := importAll(here.part(), content, "signature:pat@example.org")
	if got := here.signature(t); got != "Pat at work" {
		t.Errorf("taken: %q", got)
	}
	if !reflect.DeepEqual(r.Replaced, []Item{accountItem("pat@example.org")}) {
		t.Errorf("report %+v", r)
	}
	want := here.account
	want.Signature = "Pat at work"
	if got := accountsOf(t, here.store); !reflect.DeepEqual(got, []model.Account{want}) {
		t.Errorf("accounts %+v", got)
	}
	if v := secretOf(t, here.secrets, accounts.PasswordKey(here.account.ID)); v != "hunter2" {
		t.Errorf("password %q", v)
	}
}

func TestHandwrittenThereAndTheDefaultHereComesAlongWithoutAsking(t *testing.T) {
	content, here := pair(t, "Pat at work", swedishDefault)

	if ds := here.part().Differences(context.Background(), content); len(ds) != 0 {
		t.Errorf("differences %+v", ds)
	}
	r := importAll(here.part(), content)

	if got := here.signature(t); got != "Pat at work" {
		t.Errorf("signature %q", got)
	}
	if !reflect.DeepEqual(r.Replaced, []Item{accountItem("pat@example.org")}) {
		t.Errorf("report %+v", r)
	}
}

func TestTheDefaultThereChangesNothingHere(t *testing.T) {
	for _, mine := range []string{"Pat on the phone", ""} {
		content, here := pair(t, englishDefault, mine)

		if ds := here.part().Differences(context.Background(), content); len(ds) != 0 {
			t.Errorf("%q: differences %+v", mine, ds)
		}
		_ = importAll(here.part(), content)
		if got := here.signature(t); got != mine {
			t.Errorf("%q became %q", mine, got)
		}
	}
}

func TestAnEmptySignatureIsHandwritten(t *testing.T) {
	content, here := pair(t, "Pat", "")

	ds := here.part().Differences(context.Background(), content)
	if len(ds) != 1 || ds[0].Kind != DifferenceSignature {
		t.Errorf("differences %+v", ds)
	}
}

func TestTheDefaultInAnotherLanguageIsNoDifference(t *testing.T) {
	content, here := pair(t, englishDefault, swedishDefault)

	if ds := here.part().Differences(context.Background(), content); len(ds) != 0 {
		t.Errorf("differences %+v", ds)
	}
	r := importAll(here.part(), content)
	if got := here.signature(t); got != swedishDefault || len(r.Replaced) != 0 {
		t.Errorf("signature %q, report %+v", got, r)
	}
}

func TestAPasswordDifferencesIDAndState(t *testing.T) {
	content := exportPart(t, newSigned(t, "Pat", "hunter2", swedishRule).part())
	here := newSigned(t, "Pat", "chosen here", swedishRule)
	other := exportPart(t, newSigned(t, "Pat", "hunter3", swedishRule).part())
	ctx := context.Background()

	first := here.part().Differences(ctx, content)
	again := here.part().Differences(ctx, content)
	changed := here.part().Differences(ctx, other)
	if len(first) != 1 || len(again) != 1 || len(changed) != 1 {
		t.Fatalf("differences %+v %+v %+v", first, again, changed)
	}
	if first[0].ID != "password:pat@example.org" || first[0].Kind != DifferenceAccountSecret {
		t.Errorf("difference %+v", first[0])
	}
	if first[0].State != again[0].State || first[0].State == changed[0].State {
		t.Error("the state does not follow the two sides")
	}
	if strings.Contains(first[0].State, "hunter2") || strings.Contains(first[0].State, "chosen here") {
		t.Error("a secret in the state")
	}
	// A password is never summarised.
	if first[0].Here != "" || first[0].There != "" {
		t.Errorf("summaries %q %q", first[0].Here, first[0].There)
	}
}

// Each account is reported once: a refused secret is a failure even when its signature came along.
func TestAFailedSecretWithATakenSignatureIsReportedOnceAsFailed(t *testing.T) {
	content := exportPart(t, newSigned(t, "Pat at work", "hunter2", swedishRule).part())
	a := passwordAccount("pat@example.org")
	a.Signature = swedishDefault
	here := newDevice(t)
	mustSave(t, here.store, a)
	mustSet(t, here.secrets, accounts.PasswordKey(a.ID), "chosen here")
	secrets := refusingSecrets{Secrets: here.secrets, refused: accounts.PasswordKey(a.ID)}
	part := NewAccountsPart(AccountsConfig{Store: here.store, Secrets: secrets, Providers: providers(false, ""),
		Signatures: swedishRule})

	r := importAll(part, content, "password:pat@example.org")

	if !reflect.DeepEqual(r.Skipped, []Skip{{Item: accountItem("pat@example.org"), Reason: Failed}}) || len(r.Replaced) != 0 {
		t.Errorf("report %+v", r)
	}
}

// A secret filled in and a signature taken: one line, replaced.
func TestAFilledSecretWithATakenSignatureIsReportedOnce(t *testing.T) {
	sender := newSigned(t, "Pat at work", "hunter2", swedishRule)
	content := exportPart(t, sender.part())
	here := newDevice(t)
	a := sender.account
	a.Signature = englishDefault
	mustSave(t, here.store, a)

	r := importAll(emptyDevicePart(t, here, swedishRule), content)

	if !reflect.DeepEqual(r.Replaced, []Item{accountItem("pat@example.org")}) || len(r.Restored) != 0 || len(r.Skipped) != 0 {
		t.Errorf("report %+v", r)
	}
}

// The daemon's own default signature is its own: it never goes to another device, and the phone's
// default never replaces it here.
func TestTheDaemonsDefaultSignatureNeverMoves(t *testing.T) {
	const macDefault = "Sent from my Mac, with Outwright"
	daemon := NewSignatureRule(func() string { return macDefault })
	ctx := context.Background()

	// Taken elsewhere, it is the phone's default, which every receiver keeps as its own.
	mac := newSigned(t, macDefault, "hunter2", daemon)
	content := exportPart(t, mac.part())
	if strings.Contains(string(content), macDefault) {
		t.Errorf("the daemon's default went into the file: %s", content)
	}
	phone := newSigned(t, "Pat on the phone", "hunter2", swedishRule)
	if ds := phone.part().Differences(ctx, content); len(ds) != 0 {
		t.Errorf("the phone is asked: %+v", ds)
	}
	_ = importAll(phone.part(), content)
	if got := phone.signature(t); got != "Pat on the phone" {
		t.Errorf("the phone's signature became %q", got)
	}

	// Brought here, a phone's default in any language leaves the daemon's as it is, and an
	// account added gets the daemon's.
	for _, theirs := range []string{englishDefault, swedishDefault, " " + englishDefault + "\n"} {
		fromPhone := exportPart(t, newSigned(t, theirs, "hunter2", swedishRule).part())
		here := newSigned(t, macDefault, "hunter2", daemon)
		if ds := here.part().Differences(ctx, fromPhone); len(ds) != 0 {
			t.Errorf("%q: asked %+v", theirs, ds)
		}
		_ = importAll(here.part(), fromPhone)
		if got := here.signature(t); got != macDefault {
			t.Errorf("%q: the daemon's default became %q", theirs, got)
		}
		empty := newDevice(t)
		_ = importAll(emptyDevicePart(t, empty, daemon), fromPhone)
		if got := accountsOf(t, empty.store)[0].Signature; got != macDefault {
			t.Errorf("%q: an account added got %q", theirs, got)
		}
	}
}

// The phone's default round-trips as a default through a daemon whose own default is empty: the
// account added here is marked as carrying the default, its export is the phone's default, and the
// phone keeps its own default. A signature the owner writes here clears the mark.
func TestThePhonesDefaultComesBackAsTheDefault(t *testing.T) {
	ctx := context.Background()
	daemon := NewSignatureRule(func() string { return "" })
	here := newDevice(t)
	part := emptyDevicePart(t, here, daemon)
	if r := importAll(part, phoneStartTLS(t)); len(r.Added) != 1 {
		t.Fatalf("report %+v", r)
	}
	a := accountsOf(t, here.store)[0]
	if a.Signature != "" || !a.SignatureIsDefault {
		t.Fatalf("added %q, default %v", a.Signature, a.SignatureIsDefault)
	}
	back := exportPart(t, part)
	if !strings.Contains(string(back), `"signature":"`+PhoneDefaultSignature+`"`) {
		t.Errorf("exported %s", back)
	}

	// The phone, with the account and its own default, keeps it and is asked nothing.
	phone := newDevice(t)
	mine := passwordAccount("sam@example.org")
	mine.Signature = swedishDefault
	mustSave(t, phone.store, mine)
	phonePart := emptyDevicePart(t, phone, swedishRule)
	for _, d := range phonePart.Differences(ctx, back) {
		if d.Kind == DifferenceSignature {
			t.Errorf("the phone is asked %+v", d)
		}
	}
	importAll(phonePart, back)
	if got := accountsOf(t, phone.store)[0].Signature; got != swedishDefault {
		t.Errorf("the phone's default became %q", got)
	}

	// An owner's signature from another device replaces the default here and clears the mark.
	other := newDevice(t)
	theirs := passwordAccount("sam@example.org")
	theirs.Signature = "Sam, written by hand"
	mustSave(t, other.store, theirs)
	importAll(part, exportPart(t, emptyDevicePart(t, other, swedishRule)))
	if got := accountsOf(t, here.store)[0]; got.Signature != "Sam, written by hand" || got.SignatureIsDefault {
		t.Errorf("here %q, default %v", got.Signature, got.SignatureIsDefault)
	}
}

// The daemon's wordings, in both languages, are defaults (DefaultSignatureTests' twin), so a
// default never moves between devices.
func TestTheSetupRuleCountsTheMacWordings(t *testing.T) {
	rule := NewSignatureRule(func() string { return "" })
	for _, s := range []string{
		"Sent from Outwright for agents on macOS", "Skickat från Outwright för agenter på macOS",
		"Sent from Outwright for macOS", "Skickat från Outwright för macOS",
		englishDefault, swedishDefault,
	} {
		if !rule.IsDefault(s) {
			t.Errorf("%q is not a default", s)
		}
	}
	if rule.IsDefault("Sent from my desk") {
		t.Error("an owner's signature is a default")
	}
}
