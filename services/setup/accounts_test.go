// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package setup

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/adapters/imap"
	"github.com/outwright/outwright-engine/adapters/smtp"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/services/accounts"
)

// accountsSender is the sending device: a password account and an OAuth account with its
// refresh token.
type accountsSender struct {
	*device
	password, oauth model.Account
}

func newAccountsSender(t testing.TB) accountsSender {
	t.Helper()
	s := accountsSender{device: newDevice(t), password: passwordAccount("pat@example.org"),
		oauth: setupAccount("olle@example.org", model.AuthOAuth, cloud)}
	mustSave(t, s.store, s.password)
	mustSave(t, s.store, s.oauth)
	mustSet(t, s.secrets, accounts.PasswordKey(s.password.ID), "hunter2")
	mustSet(t, s.secrets, accounts.RefreshKey(s.oauth.ID), "refresh-1")
	return s
}

func (s accountsSender) content(t testing.TB, clientID string) []byte {
	t.Helper()
	part := NewAccountsPart(AccountsConfig{Store: s.store, Secrets: s.secrets, Providers: providers(true, clientID),
		Notifications: s.notifications})
	content, err := part.Export(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return content
}

type receiverOptions struct {
	clientID      string
	withoutCloud  bool
	lastError     error
	notifications Notifications
}

func receiver(s AccountStore, secrets platform.Secrets, o receiverOptions) *AccountsPart {
	if o.clientID == "" {
		o.clientID = "client-a"
	}
	return NewAccountsPart(AccountsConfig{Store: s, Secrets: secrets, Providers: providers(!o.withoutCloud, o.clientID),
		LastError: func(model.AccountID) error { return o.lastError }, Notifications: o.notifications})
}

func importAll(p Part, content []byte, replacing ...string) Report {
	return p.Import(context.Background(), content, p.Version(), Choices{Replacing: setOf(replacing...)})
}

func TestAccountsMoveWithTheirSecrets(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	part := receiver(here.store, here.secrets, receiverOptions{})

	items, err := part.Summary(content)
	if err != nil {
		t.Fatal(err)
	}
	labels := []string{items[0].Label, items[1].Label}
	sort.Strings(labels)
	if !reflect.DeepEqual(labels, []string{"olle@example.org", "pat@example.org"}) {
		t.Errorf("summary %v", labels)
	}
	r := importAll(part, content)
	if len(r.Added) != 2 || len(r.Skipped) != 0 || len(r.SignInAgain) != 0 {
		t.Errorf("report %+v", r)
	}
	got := accountsOf(t, here.store)
	want := accountsOf(t, s.store)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("accounts\n got %+v\nwant %+v", got, want)
	}
	if v := secretOf(t, here.secrets, accounts.PasswordKey(s.password.ID)); v != "hunter2" {
		t.Errorf("password %q", v)
	}
	if v := secretOf(t, here.secrets, accounts.RefreshKey(s.oauth.ID)); v != "refresh-1" {
		t.Errorf("refresh token %q", v)
	}
}

func TestNotificationSwitchesMoveWithAddedAccountsOnly(t *testing.T) {
	s := newAccountsSender(t)
	ctx := context.Background()
	_ = s.notifications.SetNotifies(ctx, s.password.ID, true)
	_ = s.notifications.SetNotifies(ctx, s.oauth.ID, true)
	content := s.content(t, "client-a")

	here := newDevice(t)
	_ = importAll(receiver(here.store, here.secrets, receiverOptions{notifications: here.notifications}), content)
	for _, id := range []model.AccountID{s.password.ID, s.oauth.ID} {
		if on, _ := here.notifications.Notifies(ctx, id); !on {
			t.Errorf("%s: switch off", id)
		}
	}

	// An account the device already has keeps its own switch.
	other := newDevice(t)
	own := passwordAccount("pat@example.org")
	mustSave(t, other.store, own)
	_ = importAll(receiver(other.store, other.secrets, receiverOptions{notifications: other.notifications}), content)
	if on, _ := other.notifications.Notifies(ctx, own.ID); on {
		t.Error("the account here took the file's switch")
	}
	if on, _ := other.notifications.Notifies(ctx, s.password.ID); on {
		t.Error("the file's account was switched on under its id")
	}
}

func TestASwitchThatCannotBeSetIsReported(t *testing.T) {
	s := newAccountsSender(t)
	_ = s.notifications.SetNotifies(context.Background(), s.password.ID, true)
	content := s.content(t, "client-a")
	here := newDevice(t)
	here.notifications.err = errors.New("cannot")

	r := importAll(receiver(here.store, here.secrets, receiverOptions{notifications: here.notifications}), content)

	if len(r.Added) != 2 || !reflect.DeepEqual(r.NotificationsOff, []Item{accountItem("pat@example.org")}) {
		t.Errorf("report %+v", r)
	}
	if n := len(accountsOf(t, here.store)); n != 2 {
		t.Errorf("%d accounts", n)
	}
}

func TestAccountsWithoutASwitchStayOff(t *testing.T) {
	s := newAccountsSender(t)
	here := newDevice(t)
	_ = importAll(receiver(here.store, here.secrets, receiverOptions{notifications: here.notifications}), s.content(t, "client-a"))
	for id, on := range here.notifications.on {
		if on {
			t.Errorf("%s switched on", id)
		}
	}
}

func TestAnExistingAddressIsSkipped(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	mustSave(t, here.store, passwordAccount("PAT@example.org"))

	r := importAll(receiver(here.store, here.secrets, receiverOptions{}), content)

	if !reflect.DeepEqual(r.Skipped, []Skip{{Item: accountItem("pat@example.org"), Reason: AlreadyHere}}) ||
		!reflect.DeepEqual(r.Added, []Item{accountItem("olle@example.org")}) {
		t.Errorf("report %+v", r)
	}
	if v := secretOf(t, here.secrets, accounts.PasswordKey(s.password.ID)); v != "" {
		t.Error("a password was kept for the skipped account")
	}
	if n := len(accountsOf(t, here.store)); n != 2 {
		t.Errorf("%d accounts", n)
	}
}

func TestAProviderMissingIsSkipped(t *testing.T) {
	content := newAccountsSender(t).content(t, "client-a")
	here := newDevice(t)

	r := importAll(receiver(here.store, here.secrets, receiverOptions{withoutCloud: true}), content)

	if !reflect.DeepEqual(r.Skipped, []Skip{{Item: accountItem("olle@example.org"), Reason: NotInThisBuild}}) {
		t.Errorf("skipped %+v", r.Skipped)
	}
	if got := emails(accountsOf(t, here.store)); !reflect.DeepEqual(got, []string{"pat@example.org"}) {
		t.Errorf("accounts %v", got)
	}
}

func TestAnotherClientIDAsksToSignInAgain(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)

	r := importAll(receiver(here.store, here.secrets, receiverOptions{clientID: "client-b"}), content)

	olle := accountItem("olle@example.org")
	if !slices.Contains(r.Added, olle) || !reflect.DeepEqual(r.SignInAgain, []Item{olle}) {
		t.Errorf("report %+v", r)
	}
	if v := secretOf(t, here.secrets, accounts.RefreshKey(s.oauth.ID)); v != "" {
		t.Error("a token for another client was kept")
	}
	if n := len(accountsOf(t, here.store)); n != 2 {
		t.Errorf("%d accounts", n)
	}
}

func TestAFailedAccountRollsBack(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	secrets := refusingSecrets{Secrets: here.secrets, refused: accounts.PasswordKey(s.password.ID)}

	r := importAll(receiver(here.store, secrets, receiverOptions{}), content)

	if !reflect.DeepEqual(r.Skipped, []Skip{{Item: accountItem("pat@example.org"), Reason: Failed}}) ||
		!reflect.DeepEqual(r.Added, []Item{accountItem("olle@example.org")}) {
		t.Errorf("report %+v", r)
	}
	if got := emails(accountsOf(t, here.store)); !reflect.DeepEqual(got, []string{"olle@example.org"}) {
		t.Errorf("accounts %v", got)
	}
}

func TestRestoredAccountsGoAfterTheDevicesOwn(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	own := passwordAccount("own@example.org")
	own.SortOrder = 5
	mustSave(t, here.store, own)

	_ = importAll(receiver(here.store, here.secrets, receiverOptions{}), content)

	want := append([]string{"own@example.org"}, emails(accountsOf(t, s.store))...)
	if got := emails(accountsOf(t, here.store)); !reflect.DeepEqual(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}
}

func TestAnAccountThatCannotBeRemovedIsReportedAsHere(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	kept := keepingStore{here.store}
	secrets := refusingSecrets{Secrets: here.secrets, refused: accounts.PasswordKey(s.password.ID)}

	r := importAll(receiver(kept, secrets, receiverOptions{}), content)

	pat := accountItem("pat@example.org")
	if len(r.Skipped) != 0 || !slices.Contains(r.Added, pat) || !reflect.DeepEqual(r.SignInAgain, []Item{pat}) {
		t.Errorf("report %+v", r)
	}
	if !slices.Contains(emails(accountsOf(t, here.store)), "pat@example.org") {
		t.Error("the account is gone")
	}
}

func TestANewerAccountsPartIsNotInThisBuild(t *testing.T) {
	content := newAccountsSender(t).content(t, "client-a")
	here := newDevice(t)
	part := receiver(here.store, here.secrets, receiverOptions{})

	r := part.Import(context.Background(), content, part.Version()+1, Choices{})

	if len(r.Added) != 0 || len(r.Skipped) != 1 || r.Skipped[0].Reason != NotInThisBuild {
		t.Errorf("report %+v", r)
	}
	if n := len(accountsOf(t, here.store)); n != 0 {
		t.Errorf("%d accounts", n)
	}
}

// The part's content comes from an opened file: arbitrary bytes and arbitrary JSON are read
// without a panic, and nothing half-read is kept.
func TestArbitraryContentIsReadWithoutAPanic(t *testing.T) {
	valid := newAccountsSender(t).content(t, "client-a")
	here := newDevice(t)
	parts := []Part{receiver(here.store, here.secrets, receiverOptions{}),
		NewSubscriptionsPart(SubscriptionsConfig{Store: here.store, Secrets: here.secrets})}
	random := rand.New(rand.NewPCG(1, 2))
	for round := range 300 {
		var bytes []byte
		if round%2 == 0 {
			bytes = make([]byte, random.IntN(513))
			for i := range bytes {
				bytes[i] = byte(random.IntN(256))
			}
		} else {
			bytes = slices.Clone(valid)
			for range 1 + random.IntN(8) {
				bytes[random.IntN(len(bytes))] = byte(random.IntN(256))
			}
		}
		for _, p := range parts {
			_, _ = p.Summary(bytes)
			_ = p.Differences(context.Background(), bytes)
			_ = importAll(p, bytes)
		}
	}
	for _, a := range accountsOf(t, here.store) {
		if a.Email == "" {
			t.Error("an account without an address")
		}
	}
}

// A device restored from a backup has its accounts but not their secrets (the keychain stays
// with the old phone): the file fills them in and changes nothing else.
func TestAnAccountHereWithoutItsSecretGetsItFilledIn(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	chosen := s.password
	chosen.DisplayName = "Chosen here"
	mustSave(t, here.store, chosen)
	mustSave(t, here.store, s.oauth)

	r := importAll(receiver(here.store, here.secrets, receiverOptions{}), content)

	restored := []string{r.Restored[0].Label, r.Restored[len(r.Restored)-1].Label}
	sort.Strings(restored)
	if len(r.Restored) != 2 || !reflect.DeepEqual(restored, []string{"olle@example.org", "pat@example.org"}) ||
		len(r.Added) != 0 || len(r.Skipped) != 0 {
		t.Errorf("report %+v", r)
	}
	if v := secretOf(t, here.secrets, accounts.PasswordKey(s.password.ID)); v != "hunter2" {
		t.Errorf("password %q", v)
	}
	if v := secretOf(t, here.secrets, accounts.RefreshKey(s.oauth.ID)); v != "refresh-1" {
		t.Errorf("token %q", v)
	}
	for _, a := range accountsOf(t, here.store) {
		if a.ID == s.password.ID && a.DisplayName != "Chosen here" {
			t.Errorf("name %q", a.DisplayName)
		}
	}
}

func TestAnAccountHereWithItsSecretIsLeftAsItIs(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	mustSave(t, here.store, s.password)
	mustSet(t, here.secrets, accounts.PasswordKey(s.password.ID), "chosen here")

	r := importAll(receiver(here.store, here.secrets, receiverOptions{}), content)

	if len(r.Restored) != 0 || !reflect.DeepEqual(r.Skipped, []Skip{{Item: accountItem("pat@example.org"), Reason: AlreadyHere}}) {
		t.Errorf("report %+v", r)
	}
	if v := secretOf(t, here.secrets, accounts.PasswordKey(s.password.ID)); v != "chosen here" {
		t.Errorf("password %q", v)
	}
}

// A token issued to another client id is never filled in: the owner signs in again as before.
func TestATokenForAnotherClientIsNotFilledIn(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	mustSave(t, here.store, s.oauth)

	r := importAll(receiver(here.store, here.secrets, receiverOptions{clientID: "client-b"}), content)

	if len(r.Restored) != 0 || !containsSkip(r, Skip{Item: accountItem("olle@example.org"), Reason: AlreadyHere}) {
		t.Errorf("report %+v", r)
	}
	if v := secretOf(t, here.secrets, accounts.RefreshKey(s.oauth.ID)); v != "" {
		t.Error("filled in")
	}
}

// The same address under another id is another account: nothing of it is filled in.
func TestTheSameAddressUnderAnotherIDIsNotFilledIn(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	own := passwordAccount("pat@example.org")
	mustSave(t, here.store, own)

	r := importAll(receiver(here.store, here.secrets, receiverOptions{}), content)

	if len(r.Restored) != 0 || secretOf(t, here.secrets, accounts.PasswordKey(own.ID)) != "" {
		t.Errorf("filled in: %+v", r)
	}
}

func TestAChangedPasswordIsADifference(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	mustSave(t, here.store, s.password)
	mustSave(t, here.store, s.oauth)
	mustSet(t, here.secrets, accounts.PasswordKey(s.password.ID), "chosen here")
	mustSet(t, here.secrets, accounts.RefreshKey(s.oauth.ID), "refresh-1")

	ds := receiver(here.store, here.secrets, receiverOptions{}).Differences(context.Background(), content)

	if len(ds) != 1 || ds[0].Kind != DifferenceAccountSecret || ds[0].Label != "pat@example.org" ||
		ds[0].ID != "password:pat@example.org" {
		t.Fatalf("differences %+v", ds)
	}
	for _, text := range []string{fmt.Sprint(ds), fmt.Sprintf("%+v", ds), fmt.Sprintf("%#v", ds)} {
		if strings.Contains(text, "hunter2") || strings.Contains(text, "chosen here") {
			t.Errorf("a secret in %s", text)
		}
	}
}

func TestTheSamePasswordIsNoDifference(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	mustSave(t, here.store, s.password)
	mustSet(t, here.secrets, accounts.PasswordKey(s.password.ID), "hunter2")

	if ds := receiver(here.store, here.secrets, receiverOptions{}).Differences(context.Background(), content); len(ds) != 0 {
		t.Errorf("differences %+v", ds)
	}
}

// A secret the device lacks is filled in without asking.
func TestAMissingPasswordIsFilledInNotADifference(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	mustSave(t, here.store, s.password)
	part := receiver(here.store, here.secrets, receiverOptions{})

	if ds := part.Differences(context.Background(), content); len(ds) != 0 {
		t.Errorf("differences %+v", ds)
	}
	r := importAll(part, content)
	if !slices.Contains(r.Restored, accountItem("pat@example.org")) ||
		secretOf(t, here.secrets, accounts.PasswordKey(s.password.ID)) != "hunter2" {
		t.Errorf("not filled in: %+v", r)
	}
}

func TestAnAccountWhoseProviderIsMissingHasNoDifference(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	mustSave(t, here.store, s.oauth)
	mustSet(t, here.secrets, accounts.RefreshKey(s.oauth.ID), "refresh-here")
	part := receiver(here.store, here.secrets, receiverOptions{withoutCloud: true})

	if ds := part.Differences(context.Background(), content); len(ds) != 0 {
		t.Errorf("differences %+v", ds)
	}
	_ = importAll(part, content, "password:olle@example.org")
	if v := secretOf(t, here.secrets, accounts.RefreshKey(s.oauth.ID)); v != "refresh-here" {
		t.Errorf("token %q", v)
	}
}

// A token issued to another client id is no choice: the device's stays.
func TestATokenForAnotherClientIsNoDifference(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	mustSave(t, here.store, s.oauth)
	mustSet(t, here.secrets, accounts.RefreshKey(s.oauth.ID), "refresh-here")
	part := receiver(here.store, here.secrets, receiverOptions{clientID: "client-b"})

	if ds := part.Differences(context.Background(), content); len(ds) != 0 {
		t.Errorf("differences %+v", ds)
	}
	_ = importAll(part, content, "password:olle@example.org")
	if v := secretOf(t, here.secrets, accounts.RefreshKey(s.oauth.ID)); v != "refresh-here" {
		t.Errorf("token %q", v)
	}
}

// The same address added by hand on this device, under an id of its own: the owner may still
// take the file's password for it.
func TestTheSameAddressUnderAnotherIDCanTakeTheFilesPassword(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	own := passwordAccount("Pat@Example.org")
	mustSave(t, here.store, own)
	mustSet(t, here.secrets, accounts.PasswordKey(own.ID), "chosen here")
	part := receiver(here.store, here.secrets, receiverOptions{})

	// Its user name was typed in another case here, which is the server details' own question.
	if got := ids(part.Differences(context.Background(), content)); !reflect.DeepEqual(got,
		[]string{"password:pat@example.org", "servers:pat@example.org"}) {
		t.Errorf("differences %v", got)
	}
	r := importAll(part, content, "password:pat@example.org")

	if !reflect.DeepEqual(r.Replaced, []Item{accountItem("pat@example.org")}) {
		t.Errorf("report %+v", r)
	}
	if v := secretOf(t, here.secrets, accounts.PasswordKey(own.ID)); v != "hunter2" {
		t.Errorf("password %q", v)
	}
	var pats []model.AccountID
	for _, a := range accountsOf(t, here.store) {
		if strings.EqualFold(a.Email, "pat@example.org") {
			pats = append(pats, a.ID)
		}
	}
	if !reflect.DeepEqual(pats, []model.AccountID{own.ID}) {
		t.Errorf("accounts %v", pats)
	}
}

// The secret store refuses the file's password: nothing is replaced and the device's stays.
func TestARefusedReplacementKeepsTheDevicesSecret(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	mustSave(t, here.store, s.password)
	mustSave(t, here.store, s.oauth)
	mustSet(t, here.secrets, accounts.PasswordKey(s.password.ID), "chosen here")
	mustSet(t, here.secrets, accounts.RefreshKey(s.oauth.ID), "refresh-1")
	secrets := refusingSecrets{Secrets: here.secrets, refused: accounts.PasswordKey(s.password.ID)}

	r := importAll(receiver(here.store, secrets, receiverOptions{}), content, "password:pat@example.org")

	if len(r.Replaced) != 0 || !containsSkip(r, Skip{Item: accountItem("pat@example.org"), Reason: Failed}) ||
		r.ChangedAnything() {
		t.Errorf("report %+v", r)
	}
	if v := secretOf(t, here.secrets, accounts.PasswordKey(s.password.ID)); v != "chosen here" {
		t.Errorf("password %q", v)
	}
}

// The device's sign-in is refused: the owner may take the file's token instead.
func TestReplacingARefusedSignInTakesTheFilesRefreshToken(t *testing.T) {
	for _, refusal := range []error{accounts.ErrNeedsSignIn, imap.ErrAuthenticationFailed,
		&smtp.Error{Kind: smtp.KindAuthenticationFailed}, graph.ErrUnauthorized} {
		t.Run(refusal.Error(), func(t *testing.T) {
			s := newAccountsSender(t)
			content := s.content(t, "client-a")
			here := newDevice(t)
			mustSave(t, here.store, s.oauth)
			mustSet(t, here.secrets, accounts.RefreshKey(s.oauth.ID), "refresh-here")
			part := receiver(here.store, here.secrets, receiverOptions{lastError: fmt.Errorf("sync: %w", refusal)})

			ds := part.Differences(context.Background(), content)
			if !reflect.DeepEqual(ids(ds), []string{"password:olle@example.org"}) {
				t.Fatalf("differences %v", ids(ds))
			}
			// A token rotates, so an answer about it is never remembered.
			if ds[0].State != "" {
				t.Error("a token's difference has a state")
			}
			r := importAll(part, content, "password:olle@example.org")
			if !reflect.DeepEqual(r.Replaced, []Item{accountItem("olle@example.org")}) {
				t.Errorf("report %+v", r)
			}
			if v := secretOf(t, here.secrets, accounts.RefreshKey(s.oauth.ID)); v != "refresh-1" {
				t.Errorf("token %q", v)
			}
		})
	}
}

// A refresh token rotates on renewal, so another one than the file's tells nothing: an OAuth
// account is a difference only when this device's sign-in does not work.
func TestAWorkingSignInWithAnotherTokenIsNoDifference(t *testing.T) {
	for _, lastError := range []error{nil, imap.ErrNet, errors.New("oauth: transport")} {
		t.Run(fmt.Sprint(lastError), func(t *testing.T) {
			s := newAccountsSender(t)
			content := s.content(t, "client-a")
			here := newDevice(t)
			mustSave(t, here.store, s.oauth)
			mustSet(t, here.secrets, accounts.RefreshKey(s.oauth.ID), "refresh-rotated")
			part := receiver(here.store, here.secrets, receiverOptions{lastError: lastError})

			if ds := part.Differences(context.Background(), content); len(ds) != 0 {
				t.Errorf("differences %+v", ds)
			}
			r := importAll(part, content, "password:olle@example.org")
			if len(r.Replaced) != 0 || secretOf(t, here.secrets, accounts.RefreshKey(s.oauth.ID)) != "refresh-rotated" {
				t.Errorf("replaced: %+v", r)
			}
		})
	}
}

// A password account still differs by its password, whatever its sign-in last did.
func TestAPasswordAccountDiffersByItsPasswordAlone(t *testing.T) {
	s := newAccountsSender(t)
	content := s.content(t, "client-a")
	here := newDevice(t)
	mustSave(t, here.store, s.password)
	mustSet(t, here.secrets, accounts.PasswordKey(s.password.ID), "chosen here")

	ds := receiver(here.store, here.secrets, receiverOptions{}).Differences(context.Background(), content)
	if !reflect.DeepEqual(ids(ds), []string{"password:pat@example.org"}) {
		t.Errorf("differences %v", ids(ds))
	}
}

// The part reads what the phone writes: the id as {"raw": UUID} in capitals, the provider as a
// bare string, an earlier Microsoft account's auth.
func TestThePhonesAccountsPartIsRead(t *testing.T) {
	content := []byte(`{"accounts":[{"account":{"id":{"raw":"11111111-2222-3333-4444-555555555555"},
		"displayName":"Sam","email":"sam@example.org","user":"sam@example.org","colorIndex":1,"sortOrder":0,
		"signature":"","imap":{"host":"imap.example.org","port":993,"security":"tls"},
		"smtp":{"host":"smtp.example.org","port":465,"security":"tls"},"auth":"password","provider":"own-server",
		"calendarVia":"calDAV","contactsVia":"cardDAV","calDAVOff":false,"cardDAVOff":false,
		"savesContactsToPhone":false},"password":"the password","notifies":true}]}`)
	here := newDevice(t)
	r := importAll(receiver(here.store, here.secrets, receiverOptions{}), content)
	if !reflect.DeepEqual(r.Added, []Item{accountItem("sam@example.org")}) {
		t.Fatalf("report %+v", r)
	}
	a := accountsOf(t, here.store)[0]
	if a.ID != "11111111-2222-3333-4444-555555555555" || a.Provider != model.Standard || a.IMAP.Port != 993 {
		t.Errorf("account %+v", a)
	}
	if v := secretOf(t, here.secrets, accounts.PasswordKey(a.ID)); v != "the password" {
		t.Errorf("password %q", v)
	}
	// Exported again, the id is the phone's form.
	back, err := receiver(here.store, here.secrets, receiverOptions{}).Export(context.Background())
	if err != nil || !strings.Contains(string(back), `"raw":"11111111-2222-3333-4444-555555555555"`) {
		t.Errorf("exported %s %v", back, err)
	}
}

// A part that holds no list of accounts cannot be read at all (an account in it that cannot be
// read is skipped alone: TestAnAccountThePartCannotTakeIsSkippedAndTheOthersComeIn).
func TestAnAccountsPartWithoutAListCannotBeRead(t *testing.T) {
	for _, content := range []string{`{"accounts":"none"}`, `{}`, `[]`} {
		here := newDevice(t)
		part := receiver(here.store, here.secrets, receiverOptions{})
		if _, err := part.Summary([]byte(content)); err == nil {
			t.Errorf("read %s", content)
		}
		if r := importAll(part, []byte(content)); len(r.Skipped) != 1 || r.Skipped[0].Reason != Failed ||
			r.Skipped[0].Item.Kind != ItemPart {
			t.Errorf("report %+v", r)
		}
	}
}

// One address twice in a file is one account here: asked about once.
func TestAnAddressTwiceInAFileIsAskedAboutOnce(t *testing.T) {
	s := newAccountsSender(t)
	twice := passwordAccount("PAT@example.org")
	twice.User, twice.SortOrder = "pat@example.org", 9
	mustSave(t, s.store, twice)
	mustSet(t, s.secrets, accounts.PasswordKey(twice.ID), "hunter3")
	content := s.content(t, "client-a")
	here := newDevice(t)
	mustSave(t, here.store, s.password)
	mustSet(t, here.secrets, accounts.PasswordKey(s.password.ID), "chosen here")

	ds := receiver(here.store, here.secrets, receiverOptions{}).Differences(context.Background(), content)
	if !reflect.DeepEqual(ids(ds), []string{"password:pat@example.org"}) {
		t.Errorf("differences %v", ids(ds))
	}
}

// phoneAccount is an accounts part with one account, its fields as given (raw JSON) over the
// phone's own.
func phoneAccount(fields map[string]string) []byte {
	base := map[string]string{
		"id": `{"raw":"11111111-2222-3333-4444-555555555555"}`, "displayName": `"Sam"`, "email": `"sam@example.org"`,
		"user": `"sam@example.org"`, "colorIndex": `1`, "sortOrder": `0`, "signature": `""`,
		"imap": `{"host":"imap.example.org","port":993,"security":"tls"}`,
		"smtp": `{"host":"smtp.example.org","port":465,"security":"tls"}`,
	}
	for k, v := range fields {
		base[k] = v
	}
	var parts []string
	for k, v := range base {
		parts = append(parts, strconv.Quote(k)+":"+v)
	}
	return []byte(`{"accounts":[{"account":{` + strings.Join(parts, ",") + `},"password":"the password"}]}`)
}

// The part reads numbers as the phone's decoder does: a whole number written with a fraction or an
// exponent is that number, while a fraction, a number out of range or a field of the wrong type
// makes the account one that cannot be read, skipped as failed.
func TestTheAccountsPartReadsNumbersAsThePhoneDoes(t *testing.T) {
	read := phoneAccount(map[string]string{
		"imap": `{"host":"imap.example.org","port":993.0,"security":"tls"}`, "colorIndex": `3.0`, "sortOrder": `2e0`,
	})
	here := newDevice(t)
	if r := importAll(receiver(here.store, here.secrets, receiverOptions{}), read); len(r.Added) != 1 {
		t.Fatalf("report %+v", r)
	}
	a := accountsOf(t, here.store)[0]
	if a.IMAP.Port != 993 || a.ColorIndex != 3 || a.SortOrder != 2 {
		t.Errorf("account %+v", a)
	}
	for _, fields := range []map[string]string{
		{"imap": `{"host":"imap.example.org","port":993.5,"security":"tls"}`},
		{"imap": `{"host":"imap.example.org","port":65536,"security":"tls"}`},
		{"imap": `{"host":"imap.example.org","port":"993","security":"tls"}`},
		{"colorIndex": `1e20`},
		{"calDAV": `7`},
		{"provider": `{"raw":"x"}`},
	} {
		fresh := newDevice(t)
		r := importAll(receiver(fresh.store, fresh.secrets, receiverOptions{}), phoneAccount(fields))
		if !reflect.DeepEqual(r.Skipped, []Skip{{Item: accountItem("sam@example.org"), Reason: Failed}}) {
			t.Errorf("%v: report %+v", fields, r)
		}
	}
}

// accountsPartSeeds are FuzzAccountsPart's seeds, run as unit cases by TestAccountsPartSeeds.
func accountsPartSeeds(f testing.TB, add func(content []byte)) {
	add(newAccountsSender(f).content(f, "client-a"))
	add([]byte(`{"accounts":[{"account":{"id":{"raw":"x"}}}]}`))
}

func TestAccountsPartSeeds(t *testing.T) {
	accountsPartSeeds(t, func(content []byte) { checkAccountsPart(t, content) })
}

func checkAccountsPart(t *testing.T, content []byte) {
	here := newDevice(t)
	mustSave(t, here.store, passwordAccount("pat@example.org"))
	part := receiver(here.store, here.secrets, receiverOptions{})
	_, _ = part.Summary(content)
	_ = part.Differences(context.Background(), content)
	_ = importAll(part, content, "password:pat@example.org", "servers:pat@example.org", "signature:pat@example.org")
	for _, a := range accountsOf(t, here.store) {
		if a.Validate() != nil {
			t.Errorf("an account out of shape kept: %+v", a)
		}
	}
}
