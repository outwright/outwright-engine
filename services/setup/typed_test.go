// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/calendar"
)

// Without a passphrase typed, a new one is made and answered once, for the owner to write down;
// the file opens with it, typed in any case and with spaces.
func TestAFileMadeWithoutAPassphraseOpensWithTheOneMade(t *testing.T) {
	file, generated, items, err := sender(t).exchange().ExportTyped(context.Background(), "")
	if err != nil || generated == "" || len(items) == 0 {
		t.Fatalf("%q %v %v", generated, items, err)
	}
	here := newDevice(t)
	typed := strings.ToUpper(strings.ReplaceAll(generated, "-", " "))
	if _, err := here.exchange().ImportTyped(context.Background(), file, typed, &scripted{}); err != nil {
		t.Fatal(err)
	}
	if n := len(accountsOf(t, here.store)); n != 1 {
		t.Errorf("%d accounts", n)
	}
}

// A passphrase typed is the file's, and none is made.
func TestAFileMadeWithAPassphraseTypedMakesNone(t *testing.T) {
	typed := passphrase(t).Display()
	file, generated, _, err := sender(t).exchange().ExportTyped(context.Background(), typed)
	if err != nil || generated != "" {
		t.Fatalf("%q %v", generated, err)
	}
	if _, err := newDevice(t).exchange().ImportTyped(context.Background(), file, typed, &scripted{}); err != nil {
		t.Fatal(err)
	}
}

// A passphrase of the owner's own seals a file and opens it, and none is made.
func TestAFileMadeWithTheOwnersOwnPassphraseOpensWithIt(t *testing.T) {
	const own = "my dog Bruno chases cars"
	file, generated, _, err := sender(t).exchange().ExportTyped(context.Background(), own)
	if err != nil || generated != "" {
		t.Fatalf("%q %v", generated, err)
	}
	here := newDevice(t)
	if _, err := here.exchange().ImportTyped(context.Background(), file, " "+own+" ", &scripted{}); err != nil {
		t.Fatal(err)
	}
	if n := len(accountsOf(t, here.store)); n != 1 {
		t.Errorf("%d accounts", n)
	}
}

// A passphrase too easy to guess makes no file; nothing at all is no passphrase, for a file made
// or opened. A weak one still opens a file, which may have been made elsewhere.
func TestAWeakPassphraseMakesNoFileAndNothingIsNoPassphrase(t *testing.T) {
	if _, _, _, err := sender(t).exchange().ExportTyped(context.Background(), "hunter2"); !errors.Is(err, ErrWeakPassphrase) {
		t.Errorf("export: %v", err)
	}
	if _, err := newDevice(t).exchange().ImportTyped(context.Background(), []byte("x"), "  ", &scripted{}); !errors.Is(err, ErrNotAPassphrase) {
		t.Errorf("import: %v", err)
	}
	if _, err := newDevice(t).exchange().ImportTyped(context.Background(), []byte("x"), "hunter2", &scripted{}); errors.Is(err, ErrWeakPassphrase) || errors.Is(err, ErrNotAPassphrase) {
		t.Errorf("a weak passphrase is refused on opening: %v", err)
	}
}

// The wrong passphrase asks nothing and adds nothing.
func TestTheWrongPassphraseAsksAndAddsNothing(t *testing.T) {
	file, _, _, err := sender(t).exchange().ExportTyped(context.Background(), passphrase(t).Display())
	if err != nil {
		t.Fatal(err)
	}
	here := newDevice(t)
	asker := &scripted{}
	_, err = here.exchange().ImportTyped(context.Background(), file, passphrase(t).Display(), asker)
	if !errors.Is(err, ErrWrongPassphrase) || len(asker.asked) != 0 || len(accountsOf(t, here.store)) != 0 {
		t.Errorf("%v, asked %d", err, len(asker.asked))
	}
}

// A handover cut short is brought again from the same file on the next launch: every account and
// subscribed calendar is here once, its secret too.
func TestAHandoverBroughtTwiceAddsEachOnce(t *testing.T) {
	typed := passphrase(t).Display()
	file, _, _, err := sender(t).exchange().ExportTyped(context.Background(), typed)
	if err != nil {
		t.Fatal(err)
	}
	here := newDevice(t)
	for range 2 {
		if _, err := here.exchange().ImportHandover(context.Background(), file, typed); err != nil {
			t.Fatal(err)
		}
	}
	all := accountsOf(t, here.store)
	if len(all) != 1 || all[0].Email != "pat@example.org" {
		t.Fatalf("accounts %v", emails(all))
	}
	if subs := subscriptionsOf(t, here); len(subs) != 1 {
		t.Fatalf("subscriptions %+v", subs)
	}
}

// A handover tried again never takes back what the owner changed here since the first try: an
// account's signature and password stay as they are now, and only what is missing is filled in.
func TestAHandoverTriedAgainKeepsWhatTheOwnerChanged(t *testing.T) {
	typed := passphrase(t).Display()
	file, _, _, err := sender(t).exchange().ExportTyped(context.Background(), typed)
	if err != nil {
		t.Fatal(err)
	}
	here := newDevice(t)
	if _, err := here.exchange().ImportHandover(context.Background(), file, typed); err != nil {
		t.Fatal(err)
	}
	a := accountsOf(t, here.store)[0]
	a.Signature = "Changed since"
	mustSave(t, here.store, a)
	mustSet(t, here.secrets, accounts.PasswordKey(a.ID), "changed-password")
	report, err := here.exchange().ImportHandover(context.Background(), file, typed)
	if err != nil {
		t.Fatal(err)
	}
	if got := accountsOf(t, here.store)[0].Signature; got != "Changed since" {
		t.Errorf("signature %q", got)
	}
	if got := secretOf(t, here.secrets, accounts.PasswordKey(a.ID)); got != "changed-password" {
		t.Errorf("password %q", got)
	}
	if len(report.Replaced) != 0 {
		t.Errorf("replaced %v", report.Replaced)
	}
}

// A handover file as the phone's Swift handover seals it today (testdata, written by
// Tests/OutwrightHandoverTests/HandoverFixtureWriter.swift) is brought in whole: the account by
// its id with its password, signature and Notifications switch, and the subscribed calendar with
// its address.
func TestASwiftWrittenHandoverFileIsBroughtIn(t *testing.T) {
	file, err := os.ReadFile("testdata/swift-handover.outwright-setup")
	if err != nil {
		t.Fatal(err)
	}
	typed, err := os.ReadFile("testdata/swift-handover.passphrase")
	if err != nil {
		t.Fatal(err)
	}
	here := newDevice(t)
	report, err := here.exchange().ImportHandover(context.Background(), file, string(typed))
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Skipped) != 0 || len(report.SignInAgain) != 0 {
		t.Errorf("report %+v", report)
	}
	all := accountsOf(t, here.store)
	if len(all) != 1 || all[0].Email != "pat@example.org" || all[0].Signature != "Pat\nexample.org" ||
		!strings.EqualFold(string(all[0].ID), "6f1c2e4a-8b3d-4c5e-9f20-1a2b3c4d5e6f") {
		t.Fatalf("accounts %+v", all)
	}
	if got := secretOf(t, here.secrets, accounts.PasswordKey(all[0].ID)); got != "hunter2" {
		t.Errorf("password %q", got)
	}
	if func() bool { on, _ := here.notifications.Notifies(context.Background(), all[0].ID); return !on }() {
		t.Errorf("notifications %v", here.notifications.on)
	}
	subs := subscriptionsOf(t, here)
	if len(subs) != 1 || subs[0].Calendar.Name != "Holidays" {
		t.Fatalf("subscriptions %+v", subs)
	}
	if got := secretOf(t, here.secrets, calendar.SubscriptionKey(subs[0].Key)); got != "https://cal.example.org/s3cret/holidays.ics" {
		t.Errorf("address %q", got)
	}
}
