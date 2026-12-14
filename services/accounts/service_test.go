// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/outwright/outwright-engine/adapters/doh"
	"github.com/outwright/outwright-engine/adapters/lineconn"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// harness is a service on a store of its own, with fake servers on loopback.
type harness struct {
	servers
	service *accounts.Service
	secrets *fake.Secrets
	dbPath  string
}

func newHarness(t *testing.T) harness {
	t.Helper()
	h := harness{servers: startServers(t), secrets: &fake.Secrets{}}
	h.dbPath = filepath.Join(t.TempDir(), "engine.db")
	st, err := store.Open(h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h.service = &accounts.Service{
		Store: st, Secrets: h.secrets, Providers: accounts.NewRegistry(accounts.Standard{}), DoH: &fakes.DoH{},
		// No DAV server anywhere, and nothing asked off this computer.
		Probe: (&probe{}).ask,
	}
	return h
}

// request is an AddRequest for the fakes' account on the given servers.
func (h harness) request(password string) accounts.AddRequest {
	imapAt, smtpAt := h.account.IMAP, h.account.SMTP
	return accounts.AddRequest{
		Email: imapserver.User, DisplayName: "J K", Password: model.NewSecret(password), IMAP: &imapAt, SMTP: &smtpAt,
	}
}

func (h harness) list(t *testing.T) []model.Account {
	t.Helper()
	all, err := h.service.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func TestAddKeepsTheAccountAndItsPassword(t *testing.T) {
	h := newHarness(t)
	a, err := h.service.Add(context.Background(), h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	if a.ID == "" || a.Email != imapserver.User || a.User != imapserver.User || a.DisplayName != "J K" ||
		a.Provider != model.Standard || a.Auth != model.AuthPassword {
		t.Errorf("account = %+v", a)
	}
	if all := h.list(t); len(all) != 1 || all[0].ID != a.ID {
		t.Errorf("List = %+v", all)
	}
	got, ok, err := accounts.ReadSecret(h.secrets, accounts.PasswordKey(a.ID), a)
	if err != nil || !ok || got.Reveal() != imapserver.Password {
		t.Errorf("password kept: %v, %v", ok, err)
	}
	if h.imap.LoginAttempts() != 1 || h.smtp.AuthAttempts() != 1 {
		t.Errorf("not checked: %d IMAP, %d SMTP", h.imap.LoginAttempts(), h.smtp.AuthAttempts())
	}
}

func TestAFailedCheckKeepsNothing(t *testing.T) {
	h := newHarness(t)
	_, err := h.service.Add(context.Background(), h.request("wrong-pass"))
	if err == nil {
		t.Fatal("a wrong password was taken")
	}
	if all := h.list(t); len(all) != 0 {
		t.Errorf("accounts kept: %+v", all)
	}
	if keys := h.secrets.Keys(); len(keys) != 0 {
		t.Errorf("secrets kept: %v", keys)
	}
}

func TestAddWithoutAPasswordConnectsToNothing(t *testing.T) {
	h := newHarness(t)
	if _, err := h.service.Add(context.Background(), h.request("")); !errors.Is(err, accounts.ErrNoPassword) {
		t.Fatalf("err = %v", err)
	}
	if n := len(h.imap.SessionStarts()); n != 0 {
		t.Errorf("%d IMAP connections", n)
	}
}

// outsideHarness is a harness whose address's SRV records name the fakes on 127.0.0.1, outside
// its domain, served over TLS from the fakes' own CA.
func outsideHarness(t *testing.T) harness {
	t.Helper()
	ca := fakes.NewCA(t)
	h := newHarness(t)
	h.imap = imapserver.Start(t, imapserver.Options{TLS: ca.ServerConfig(t)})
	h.smtp = smtpserver.Start(t, smtpserver.Options{TLS: ca.ServerConfig(t)})
	r := &fakes.DoH{}
	r.SetSRV("_imaps._tcp.example.org", doh.SRV{Target: "127.0.0.1.", Port: h.imap.Port()})
	r.SetSRV("_submissions._tcp.example.org", doh.SRV{Target: "127.0.0.1.", Port: h.smtp.Port()})
	h.service.DoH = r
	h.service.TLS = lineconn.Options{RootCAs: ca.Pool()}
	return h
}

func TestAddWithoutConsentSendsNothingOutsideTheDomain(t *testing.T) {
	h := outsideHarness(t)
	_, err := h.service.Add(context.Background(), accounts.AddRequest{
		Email: imapserver.User, Password: model.NewSecret(imapserver.Password),
	})
	if !errors.Is(err, accounts.ErrNeedsConsent) {
		t.Fatalf("err = %v", err)
	}
	var consent *accounts.NeedsConsentError
	if !errors.As(err, &consent) || !slices.Equal(consent.Hosts, []string{"127.0.0.1"}) {
		t.Errorf("hosts = %+v", consent)
	}
	if n := len(h.imap.SessionStarts()); n != 0 {
		t.Errorf("%d IMAP connections", n)
	}
	if n := h.smtp.AuthAttempts(); n != 0 {
		t.Errorf("%d SMTP sign-ins", n)
	}
	if all := h.list(t); len(all) != 0 {
		t.Errorf("accounts kept: %+v", all)
	}
	if keys := h.secrets.Keys(); len(keys) != 0 {
		t.Errorf("secrets kept: %v", keys)
	}
}

func TestAddWithConsentUsesTheDiscoveredServers(t *testing.T) {
	h := outsideHarness(t)
	a, err := h.service.Add(context.Background(), accounts.AddRequest{
		Email: imapserver.User, Password: model.NewSecret(imapserver.Password), ConsentOutsideDomain: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := model.Endpoint{Host: "127.0.0.1", Port: h.imap.Port(), Security: string(lineconn.TLS)}
	if a.IMAP != want || a.SMTP.Port != h.smtp.Port() {
		t.Errorf("account = %+v", a)
	}
	if h.imap.LoginAttempts() != 1 {
		t.Errorf("%d IMAP logins", h.imap.LoginAttempts())
	}
}

func TestRemoveTakesItsSecrets(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a, err := h.service.Add(ctx, h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.secrets.Set(accounts.RefreshKey(a.ID), model.NewSecret("refresh")); err != nil {
		t.Fatal(err)
	}
	other, err := h.service.Add(ctx, h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.service.Remove(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if all := h.list(t); len(all) != 1 || all[0].ID != other.ID {
		t.Errorf("accounts = %+v", all)
	}
	if keys := h.secrets.Keys(); !slices.Equal(keys, []string{accounts.PasswordKey(other.ID)}) {
		t.Errorf("secrets left: %v", keys)
	}
}

func TestNoSecretReachesTheDatabaseFile(t *testing.T) {
	h := newHarness(t)
	const password = "Zq7-unmistakable-pass-41x"
	h.imap.AcceptPassword(password)
	h.smtp.AcceptPassword(password)
	if _, err := h.service.Add(context.Background(), h.request(password)); err != nil {
		t.Fatal(err)
	}
	if err := h.service.Store.Close(); err != nil {
		t.Fatal(err)
	}
	read := 0
	for _, path := range []string{h.dbPath, h.dbPath + "-wal", h.dbPath + "-shm"} {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		read++
		if bytes.Contains(data, []byte(password)) {
			t.Errorf("the password is in %s", filepath.Base(path))
		}
	}
	if read == 0 {
		t.Fatal("no database file was read")
	}
}

func TestCredentials(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a, err := h.service.Add(ctx, h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	c, err := h.service.Credentials(ctx, a)
	if err != nil || c.Password.Reveal() != imapserver.Password || !c.AccessToken.IsZero() {
		t.Errorf("password account: %v", err)
	}

	gone := h.account
	if _, err := h.service.Credentials(ctx, gone); !errors.Is(err, accounts.ErrNoPassword) {
		t.Errorf("no password: %v", err)
	}
}

// An OAuth account whose provider renews no tokens here cannot sign in (Swift's
// oauthAccountWithoutRefresherCannotSignIn).
func TestAnOAuthAccountWithoutATokenSourceCannotSignIn(t *testing.T) {
	h := newHarness(t)
	a := h.account
	a.Auth = model.AuthOAuth
	a.Provider = "example-oauth"
	if _, err := h.service.Credentials(context.Background(), a); !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Fatalf("err = %v", err)
	}
	h.service.Providers.Register(stubProvider{id: "example-oauth"})
	if _, err := h.service.Credentials(context.Background(), a); !errors.Is(err, accounts.ErrNeedsSignIn) {
		t.Fatalf("a provider without tokens: %v", err)
	}
}

func TestAnOAuthAccountSignsInWithItsProvidersToken(t *testing.T) {
	h := newHarness(t)
	a := h.account
	a.Auth = model.AuthOAuth
	a.Provider = "example-oauth"
	h.service.Providers.Register(stubProvider{id: "example-oauth", tokens: fixedToken("access")})
	c, err := h.service.Credentials(context.Background(), a)
	if err != nil || c.AccessToken.Reveal() != "access" || !c.Password.IsZero() {
		t.Fatalf("credential: %v", err)
	}
}

type fixedToken string

func (f fixedToken) AccessToken(context.Context, model.Account, accounts.Resource) (model.Secret, error) {
	return model.NewSecret(string(f)), nil
}

func text(v string) *string { return &v }

func (h harness) password(t *testing.T, id model.AccountID) string {
	t.Helper()
	a, err := h.service.Store.Account(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	v, ok, err := accounts.ReadSecret(h.secrets, accounts.PasswordKey(id), a)
	if err != nil || !ok {
		t.Fatalf("no password kept: %v", err)
	}
	return v.Reveal()
}

func TestChangeKeepsTheChange(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	kept, err := h.service.Change(context.Background(), a.ID, accounts.Edit{DisplayName: text("Göran"), User: text("")})
	if err != nil {
		t.Fatal(err)
	}
	if all := h.list(t); len(all) != 1 || all[0].DisplayName != "Göran" || all[0].User != a.Email || kept.Account.DisplayName != "Göran" {
		t.Errorf("accounts = %+v, kept %+v", all, kept)
	}
	if n := h.imap.LoginAttempts(); n != 1 {
		t.Errorf("a name change signed in again: %d logins", n)
	}
}

func TestChangeToOtherServersIsCheckedFirst(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.added(t)
	gone := a.IMAP
	gone.Port = 1
	if _, err := h.service.Change(ctx, a.ID, accounts.Edit{IMAP: &gone, Label: text("Work")}); err == nil {
		t.Fatal("servers that cannot be reached were kept")
	}
	if all := h.list(t); len(all) != 1 || all[0].IMAP != a.IMAP || all[0].Label != "" {
		t.Errorf("accounts = %+v", all)
	}
	other := imapserver.Start(t, imapserver.Options{})
	at := a.IMAP
	at.Port = other.Port()
	if _, err := h.service.Change(ctx, a.ID, accounts.Edit{IMAP: &at}); err != nil {
		t.Fatal(err)
	}
	if other.LoginAttempts() != 1 {
		t.Errorf("the new server was not checked: %d logins", other.LoginAttempts())
	}
}

func TestChangeOfAnAccountThatIsNotThereFails(t *testing.T) {
	h := newHarness(t)
	if _, err := h.service.Change(context.Background(), h.account.ID, accounts.Edit{Label: text("X")}); !errors.Is(err, accounts.ErrNoSuchAccount) {
		t.Fatalf("err = %v", err)
	}
}

// An account that signs in in the browser has its servers, user name and DAV addresses from its
// provider, and no password: a change of them is refused, its names are not.
func TestABrowserSignInAccountsProviderDecidesItsServers(t *testing.T) {
	a := model.Account{Auth: model.AuthOAuth}
	at := model.Endpoint{Host: "imap.example.org", Port: 993, Security: "tls"}
	secret := model.NewSecret("x")
	for _, e := range []accounts.Edit{{User: text("u")}, {IMAP: &at}, {SMTP: &at}, {CalDAV: text("")}, {CardDAV: text("https://dav.example.org/")}} {
		if err := accounts.CheckEdit(a, e); !errors.Is(err, accounts.ErrProviderOwns) {
			t.Errorf("%+v: %v", e, err)
		}
	}
	if err := accounts.CheckEdit(a, accounts.Edit{Password: &secret}); !errors.Is(err, accounts.ErrSignsInInBrowser) {
		t.Errorf("password: %v", err)
	}
	if err := accounts.CheckEdit(a, accounts.Edit{Label: text("Work"), DisplayName: text("A"), Initials: text("AB")}); err != nil {
		t.Errorf("names: %v", err)
	}
	a.Auth = model.AuthPassword
	if err := accounts.CheckEdit(a, accounts.Edit{User: text("u"), IMAP: &at, Password: &secret}); err != nil {
		t.Errorf("a password account: %v", err)
	}
}

// Change writes only what it changes, to the account as it is when it is kept: a signature, a sender
// address or any other setting saved while the servers were being checked is still there.
func TestChangeKeepsWhatWasSavedWhileItWasChecking(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.added(t)
	h.imap.OnLogin(func() {
		if err := h.service.SetSignature(ctx, a.ID, "-- \nJK"); err != nil {
			t.Error(err)
		}
		if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: "sales@example.org", Name: "Sales"}, true); err != nil {
			t.Error(err)
		}
	})
	secret := model.NewSecret(imapserver.Password)
	kept, err := h.service.Change(ctx, a.ID, accounts.Edit{Label: text("Work"), Password: &secret})
	if err != nil {
		t.Fatal(err)
	}
	all := h.list(t)
	if len(all) != 1 || all[0].Label != "Work" || all[0].Signature != "-- \nJK" || len(all[0].Addresses) != 1 {
		t.Errorf("accounts = %+v", all)
	}
	if kept.Account.Signature != "-- \nJK" {
		t.Errorf("answered %+v", kept)
	}
}

// A server or user name that was checked and then changed by someone else is not kept over theirs: the
// check was of the account as it was.
func TestChangeRefusesWhenTheCheckedServerMovedMeanwhile(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.added(t)
	other := imapserver.Start(t, imapserver.Options{})
	third := imapserver.Start(t, imapserver.Options{})
	other.OnLogin(func() {
		moved := a
		moved.IMAP.Port = third.Port()
		if err := h.service.Store.SaveAccount(ctx, moved); err != nil {
			t.Error(err)
		}
	})
	at := a.IMAP
	at.Port = other.Port()
	if _, err := h.service.Change(ctx, a.ID, accounts.Edit{IMAP: &at}); !errors.Is(err, accounts.ErrChangedMeanwhile) {
		t.Fatalf("err = %v", err)
	}
	if all := h.list(t); len(all) != 1 || all[0].IMAP.Port != third.Port() {
		t.Errorf("accounts = %+v", all)
	}
}

// An account removed while its change was being checked stays removed, and no password is kept for
// it.
func TestChangeNeverBringsARemovedAccountBack(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.added(t)
	h.imap.OnLogin(func() {
		if err := h.service.Store.RemoveAccount(ctx, a.ID); err != nil {
			t.Error(err)
		}
		if err := h.secrets.Remove(accounts.PasswordKey(a.ID)); err != nil {
			t.Error(err)
		}
	})
	secret := model.NewSecret(imapserver.Password)
	if _, err := h.service.Change(ctx, a.ID, accounts.Edit{Label: text("Work"), Password: &secret}); !errors.Is(err, accounts.ErrNoSuchAccount) {
		t.Fatalf("err = %v", err)
	}
	if all := h.list(t); len(all) != 0 {
		t.Errorf("accounts = %+v", all)
	}
	if _, ok, _ := h.secrets.Get(accounts.PasswordKey(a.ID)); ok {
		t.Error("a password was kept for the removed account")
	}
}

// A new password goes with new servers in one change: they are checked together, once, and kept
// together. Alone, it is checked against the servers kept.
func TestAPasswordIsCheckedWithTheServersItGoesWith(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.added(t)
	other := imapserver.Start(t, imapserver.Options{})
	other.AcceptPassword("new secret")
	h.smtp.AcceptPassword("new secret")
	at := a.IMAP
	at.Port = other.Port()
	secret := model.NewSecret("new secret")
	if _, err := h.service.Change(ctx, a.ID, accounts.Edit{Password: &secret}); err == nil {
		t.Fatal("a password the kept servers refuse was kept")
	}
	if got := h.password(t, a.ID); got != imapserver.Password {
		t.Fatalf("password %q", got)
	}
	if _, err := h.service.Change(ctx, a.ID, accounts.Edit{IMAP: &at, Password: &secret}); err != nil {
		t.Fatal(err)
	}
	if got := h.password(t, a.ID); got != "new secret" || other.LoginAttempts() != 1 {
		t.Errorf("password %q, %d logins", got, other.LoginAttempts())
	}
	if all := h.list(t); all[0].IMAP != at {
		t.Errorf("accounts = %+v", all)
	}
	empty := model.NewSecret("")
	if _, err := h.service.Change(ctx, a.ID, accounts.Edit{Password: &empty}); !errors.Is(err, accounts.ErrBlankPassword) {
		t.Errorf("no password: %v", err)
	}
}

// A password the servers took that cannot be kept leaves the account as it was: it never names
// servers only that password was tried with.
func TestAPasswordThatCannotBeKeptPutsTheServersBack(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.added(t)
	other := imapserver.Start(t, imapserver.Options{})
	at := a.IMAP
	at.Port = other.Port()
	secret := model.NewSecret(imapserver.Password)
	h.secrets.Err = errors.New("the keychain is locked")
	if _, err := h.service.Change(ctx, a.ID, accounts.Edit{IMAP: &at, Label: text("Work"), Password: &secret}); err == nil {
		t.Fatal("answered kept")
	}
	h.secrets.Err = nil
	if all := h.list(t); len(all) != 1 || all[0].IMAP != a.IMAP || all[0].Label != "" {
		t.Errorf("accounts = %+v", all)
	}
}

// A change and a removal of the account take turns: a removal waits for the change to end, and takes
// its password with it.
func TestARemovalWaitsForAChangeToEnd(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a := h.added(t)
	inside, held := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	t.Cleanup(release)
	h.imap.OnLogin(func() {
		close(inside)
		<-held
	})
	changed, removed := make(chan error, 1), make(chan error, 1)
	secret := model.NewSecret(imapserver.Password)
	go func() {
		_, err := h.service.Change(ctx, a.ID, accounts.Edit{Password: &secret})
		changed <- err
	}()
	wait.Recv(t, "the change under way", inside)
	go func() { removed <- h.service.Remove(ctx, a.ID) }()
	wait.Until(t, "the removal waiting for the account's turn", func() bool { return h.service.WaitingForTurn() == 1 })
	select {
	case err := <-removed:
		t.Fatalf("removed while the change was under way: %v", err)
	default:
	}
	release()
	if err := wait.Recv(t, "the change's end", changed); err != nil {
		t.Fatal(err)
	}
	if err := wait.Recv(t, "the removal's end", removed); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.secrets.Get(accounts.PasswordKey(a.ID)); ok {
		t.Error("the password stayed behind the removal")
	}
}

// A change waiting for the account's turn gives up when its caller does, keeping nothing.
func TestAChangeWaitingForItsTurnCanBeCancelled(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	inside, release := make(chan struct{}), make(chan struct{})
	h.imap.OnLogin(func() {
		close(inside)
		<-release
	})
	defer close(release)
	secret := model.NewSecret(imapserver.Password)
	go func() { _, _ = h.service.Change(context.Background(), a.ID, accounts.Edit{Password: &secret}) }()
	wait.Recv(t, "the change under way", inside)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changed := make(chan error, 1)
	go func() {
		_, err := h.service.Change(ctx, a.ID, accounts.Edit{Label: text("Work")})
		changed <- err
	}()
	wait.Until(t, "the second change waiting for the account's turn", func() bool { return h.service.WaitingForTurn() == 1 })
	cancel()
	if err := wait.Recv(t, "the cancelled change's end", changed); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if all := h.list(t); all[0].Label != "" {
		t.Errorf("accounts = %+v", all)
	}
}

// Leaving an account takes its secrets at once, before what is kept of it goes: it is no longer
// among the accounts, and is among those leaving.
func TestLeaveTakesItsSecretsAtOnce(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a, err := h.service.Add(ctx, h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.secrets.Set(accounts.RefreshKey(a.ID), model.NewSecret("refresh")); err != nil {
		t.Fatal(err)
	}
	if err := h.service.Leave(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if keys := h.secrets.Keys(); len(keys) != 0 {
		t.Errorf("secrets left: %v", keys)
	}
	if all := h.list(t); len(all) != 0 {
		t.Errorf("accounts = %+v", all)
	}
	leaving, err := h.service.Store.Leaving(ctx)
	if err != nil || len(leaving) != 1 || leaving[0].ID != a.ID {
		t.Errorf("leaving %+v, %v", leaving, err)
	}
}

// A removal whose account the store's upkeep finished while the command went on (a small account,
// the upkeep woken by the leaving) is done, not an account not found.
func TestFinishingARemovalTheUpkeepFinishedIsDone(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a, err := h.service.Add(ctx, h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.service.Leave(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.service.Store.RunUpkeep(ctx, store.UpkeepOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := h.service.FinishRemoval(ctx, a.ID, nil); err != nil {
		t.Fatalf("finishing a removal the upkeep finished: %v", err)
	}
}

// A secret that cannot be taken leaves the account as it was, not leaving with its password kept,
// and the removal fails.
func TestASecretThatCannotBeTakenLeavesTheAccountAsItWas(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	a, err := h.service.Add(ctx, h.request(imapserver.Password))
	if err != nil {
		t.Fatal(err)
	}
	h.secrets.Err = errors.New("the keychain refused")
	if err := h.service.Leave(ctx, a.ID); err == nil {
		t.Fatal("leaving with a secret that cannot be taken answered no error")
	}
	h.secrets.Err = nil
	if all := h.list(t); len(all) != 1 || all[0].ID != a.ID {
		t.Errorf("accounts = %+v, want the account as it was", all)
	}
	if leaving, err := h.service.Store.Leaving(ctx); err != nil || len(leaving) != 0 {
		t.Errorf("leaving %+v, %v", leaving, err)
	}
}
