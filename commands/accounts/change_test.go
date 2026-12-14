// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/commands"
	accountscmd "github.com/outwright/outwright-engine/commands/accounts"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/mail/mailtest"
)

// owner answers the owner's questions as scripted, and keeps them.
type owner struct {
	answers []bool
	asked   []protocol.Ask
}

func (o *owner) Progress(string) {}
func (o *owner) Ask(context.Context, protocol.Ask) (protocol.Answer, error) {
	return protocol.Answer{}, errors.New("an ordinary question")
}
func (o *owner) Confirm(_ context.Context, q protocol.Ask) error {
	o.asked = append(o.asked, q)
	if len(o.answers) == 0 || !o.answers[0] {
		return commands.Fail(protocol.CodeDeclined, "the owner said no")
	}
	o.answers = o.answers[1:]
	return nil
}

type changeFixture struct {
	t        *testing.T
	imap     *imapserver.Server
	smtp     *smtpserver.Server
	env      *mailtest.Env
	registry *commands.Registry
}

func newChangeFixture(t *testing.T) *changeFixture {
	t.Helper()
	f := &changeFixture{t: t, imap: imapserver.Start(t, imapserver.Options{}), smtp: smtpserver.Start(t, smtpserver.Options{}),
		env: mailtest.New(t)}
	f.imap.AddFolder("Drafts", `\Drafts`)
	f.env.NoDAV()
	f.registry = commands.NewRegistry()
	deps := accountscmd.Deps{Accounts: f.env.Accounts, Mail: f.env.Coordinator}
	for _, s := range slices.Concat(accountscmd.Read(f.env.Coordinator, nil), accountscmd.Change(deps), accountscmd.SignIn(deps),
		accountscmd.Settings(deps), accountscmd.Addresses(deps)) {
		f.registry.Add(s)
	}
	return f
}

func endpoint(host string, port uint16) string {
	return fmt.Sprintf("%s:%d/plain-loopback", host, port)
}

func (f *changeFixture) params(password string) map[string]string {
	return map[string]string{"email": imapserver.User, "password": password, "sender_name": "Göran",
		"imap": endpoint(f.imap.Host(), f.imap.Port()), "smtp": endpoint(f.smtp.Host(), f.smtp.Port())}
}

func (f *changeFixture) run(name string, params map[string]string, sink commands.Sink) (commands.Result, error) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve(name, params)
	if err != nil {
		return commands.Result{}, err
	}
	if sink == nil {
		sink = &owner{}
	}
	return spec.Run(context.Background(), commands.Request{Params: resolved, Account: resolved["account"]}, sink)
}

func payload[T any](t *testing.T, res commands.Result) T {
	t.Helper()
	b, err := json.Marshal(res.Payload)
	if err != nil {
		t.Fatal(err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *changeFixture) list() []accountscmd.Account {
	f.t.Helper()
	res, err := f.run("accounts.list", nil, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return payload[accountscmd.ListAnswer](f.t, res).Accounts
}

func failCode(err error) string {
	var fail *commands.Failure
	if errors.As(err, &fail) {
		return fail.Code
	}
	return ""
}

// An account added on its servers is kept and synced; removed, it is gone and no longer synced.
func TestAnAccountIsAddedAndRemoved(t *testing.T) {
	f := newChangeFixture(t)
	res, err := f.run("accounts.add", f.params(imapserver.Password), nil)
	if err != nil {
		t.Fatal(err)
	}
	added := payload[accountscmd.AddAnswer](t, res).Account
	if added.Address != imapserver.User || added.Name != "Example" || added.SenderName != "Göran" {
		t.Fatalf("added %+v", added)
	}
	if got := f.list(); len(got) != 1 || got[0].ID != added.ID {
		t.Fatalf("accounts %+v", got)
	}
	if _, synced := f.env.Coordinator.Syncer(model.AccountID(added.ID)); !synced {
		t.Error("the coordinator was not told of the account")
	}
	check, err := f.run("accounts.check", map[string]string{"id": added.ID}, nil)
	if err != nil || !payload[accountscmd.CheckAnswer](t, check).OK {
		t.Errorf("check %+v, %v", check.Payload, err)
	}

	if _, err := f.run("accounts.remove", map[string]string{"id": added.ID}, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.list(); len(got) != 0 {
		t.Errorf("accounts %+v", got)
	}
	if _, synced := f.env.Coordinator.Syncer(model.AccountID(added.ID)); synced {
		t.Error("the removed account is still synced")
	}
	if _, err := f.run("accounts.remove", map[string]string{"id": added.ID}, nil); failCode(err) != protocol.CodeNotFound {
		t.Errorf("removing it again: %v", err)
	}
}

// A password the server refuses adds nothing.
func TestAWrongPasswordAddsNothing(t *testing.T) {
	f := newChangeFixture(t)
	if _, err := f.run("accounts.add", f.params("not the password"), nil); failCode(err) != protocol.CodeSignInNeeded {
		t.Fatalf("got %v", err)
	}
	if got := f.list(); len(got) != 0 {
		t.Errorf("accounts %+v", got)
	}
}

// Servers discovered outside the address's domain are a second question to the owner, naming
// them: a no adds nothing and reaches no server; a yes goes on to them.
func TestAnOutsideDomainAddAsksTheOwnerAgain(t *testing.T) {
	f := newChangeFixture(t)
	f.env.Discover("example.org", "127.0.0.1", f.imap.Port(), "127.0.0.1", f.smtp.Port())
	params := map[string]string{"email": imapserver.User, "password": imapserver.Password}

	no := &owner{answers: []bool{false}}
	if _, err := f.run("accounts.add", params, no); failCode(err) != protocol.CodeDeclined {
		t.Fatalf("got %v", err)
	}
	if len(no.asked) != 1 || !strings.Contains(no.asked[0].Text, "127.0.0.1") || !strings.Contains(string(no.asked[0].Report), "127.0.0.1") {
		t.Fatalf("asked %+v", no.asked)
	}
	if strings.Contains(no.asked[0].Text+string(no.asked[0].Report), imapserver.Password) {
		t.Error("the question carries the password")
	}
	if got := f.list(); len(got) != 0 || f.imap.LoginAttempts() != 0 {
		t.Errorf("accounts %+v, %d logins", got, f.imap.LoginAttempts())
	}

	// A yes goes on: to TLS on servers that speak none here, so the add fails, but it was tried.
	yes := &owner{answers: []bool{true}}
	_, err := f.run("accounts.add", params, yes)
	if code := failCode(err); code == protocol.CodeDeclined || code == "" || len(yes.asked) != 1 {
		t.Fatalf("got %v, asked %d", err, len(yes.asked))
	}
	if got := f.list(); len(got) != 0 {
		t.Errorf("accounts %+v", got)
	}
}

// accounts.check signs in again with the stored password: a server that refuses the session
// answers ok false and why.
func TestACheckSaysWhyItFailed(t *testing.T) {
	f := newChangeFixture(t)
	refusing := smtpserver.Start(t, smtpserver.Options{GreetingCode: 554})
	a := f.env.AddAccount(t, "Göran", imapserver.User, imapserver.Password,
		mailtest.Loopback(f.imap.Host(), f.imap.Port()), mailtest.Loopback(refusing.Host(), refusing.Port()))
	res, err := f.run("accounts.check", map[string]string{"id": string(a.ID)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := payload[accountscmd.CheckAnswer](t, res); got.OK || got.Code != protocol.CodeServerFailed {
		t.Errorf("check %+v", got)
	}
	if _, err := f.run("accounts.check", map[string]string{"id": "no-such-account"}, nil); failCode(err) != protocol.CodeNotFound {
		t.Errorf("an unknown account: %v", err)
	}
}

// The password is a secret parameter of the catalog; the other commands carry none.
func TestThePasswordIsDeclaredSecret(t *testing.T) {
	f := newChangeFixture(t)
	for _, c := range f.registry.Catalog("open").Commands {
		for _, p := range c.Params {
			if p.Secret != ((c.Name == "accounts.add" || c.Name == "accounts.set") && p.Name == "password") {
				t.Errorf("%s %s: secret %v", c.Name, p.Name, p.Secret)
			}
		}
	}
	spec, _ := f.registry.Lookup("accounts.add")
	ask := spec.Confirm(commands.Request{Params: f.params("hunter2-distinctive")})
	if !strings.Contains(ask.Text, imapserver.User) || strings.Contains(ask.Text+string(ask.Report), "hunter2-distinctive") {
		t.Errorf("asked %+v", ask)
	}
	for _, name := range []string{"accounts.add", "accounts.remove"} {
		if s, _ := f.registry.Lookup(name); s.Class != protocol.ClassAccounts {
			t.Errorf("%s is %s", name, s.Class)
		}
	}
	if s, _ := f.registry.Lookup("accounts.check"); s.Class != protocol.ClassRead {
		t.Errorf("accounts.check is %s", s.Class)
	}
}

// The CalDAV and CardDAV addresses given are the account's, as Add Account's typed ones are; one
// that is no https URL is refused, and nothing kept.
func TestAnAccountIsAddedWithItsGivenDAVAddresses(t *testing.T) {
	f := newChangeFixture(t)
	params := f.params(imapserver.Password)
	params["caldav"] = "https://bad host/"
	if _, err := f.run("accounts.add", params, nil); failCode(err) != protocol.CodeResolveFailed {
		t.Fatalf("a bad address: %v", err)
	}
	if got := f.list(); len(got) != 0 {
		t.Fatalf("kept %+v", got)
	}
	// Nothing listens there: the address cannot be confirmed, and stays on.
	params["caldav"], params["carddav"] = "http://127.0.0.1:1/cal/", "http://127.0.0.1:1/card/"
	if _, err := f.run("accounts.add", params, nil); err != nil {
		t.Fatal(err)
	}
	list, err := f.env.Coordinator.Accounts(context.Background())
	if err != nil || len(list) != 1 {
		t.Fatalf("accounts %v, %v", list, err)
	}
	if a := list[0]; a.CalDAV != params["caldav"] || a.CardDAV != params["carddav"] || a.CalDAVOff || a.CardDAVOff {
		t.Errorf("CalDAV %q CardDAV %q", a.CalDAV, a.CardDAV)
	}
}

// An account whose servers sign in by another user name than its address is added with the one
// given, and keeps it; the servers would refuse the address.
func TestAnAccountIsAddedWithTheUserNameGiven(t *testing.T) {
	f := newChangeFixture(t)
	params := f.params(imapserver.Password)
	params["email"] = "someone.else@example.org"
	if _, err := f.run("accounts.add", params, nil); failCode(err) != protocol.CodeSignInNeeded {
		t.Fatalf("signed in as the address: %v", err)
	}
	params["user"] = imapserver.User
	if _, err := f.run("accounts.add", params, nil); err != nil {
		t.Fatal(err)
	}
	list, err := f.env.Coordinator.Accounts(context.Background())
	if err != nil || len(list) != 1 {
		t.Fatalf("accounts %v, %v", list, err)
	}
	if a := list[0]; a.Email != params["email"] || a.User != imapserver.User {
		t.Errorf("kept %q as %q", a.Email, a.User)
	}
}

// An account added with use_jmap no has Use JMAP off from the start; anything but yes or no is
// refused.
func TestAnAccountIsAddedWithUseJMAPOff(t *testing.T) {
	f := newChangeFixture(t)
	params := f.params(imapserver.Password)
	params["use_jmap"] = "perhaps"
	if _, err := f.run("accounts.add", params, nil); err == nil {
		t.Fatal("use_jmap perhaps was taken")
	}
	params["use_jmap"] = protocol.BoolNo
	if _, err := f.run("accounts.add", params, nil); err != nil {
		t.Fatal(err)
	}
	list, err := f.env.Coordinator.Accounts(context.Background())
	if err != nil || len(list) != 1 {
		t.Fatalf("accounts %v, %v", list, err)
	}
	if on, err := f.env.Accounts.UseJMAP(context.Background(), list[0].ID); err != nil || on {
		t.Fatalf("Use JMAP is %v (%v) for an account added with it off", on, err)
	}
}

// An account whose removal was cut off is listed as leaving, apart from the accounts, with how far
// it got, and is not synced; removing it again finishes it.
func TestALeavingAccountIsListedApartAndRemovingItAgainFinishesIt(t *testing.T) {
	f := newChangeFixture(t)
	res, err := f.run("accounts.add", f.params(imapserver.Password), nil)
	if err != nil {
		t.Fatal(err)
	}
	added := payload[accountscmd.AddAnswer](t, res).Account
	id := model.AccountID(added.ID)
	if err := f.env.Accounts.Store.LeaveAccount(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if err := f.env.Coordinator.AccountsChanged(context.Background()); err != nil {
		t.Fatal(err)
	}
	listed, err := f.run("accounts.list", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	answer := payload[accountscmd.ListAnswer](t, listed)
	if len(answer.Accounts) != 0 || len(answer.Leaving) != 1 || answer.Leaving[0].ID != added.ID || answer.Leaving[0].Address != imapserver.User {
		t.Fatalf("listed %+v", answer)
	}
	if _, synced := f.env.Coordinator.Syncer(id); synced {
		t.Error("the leaving account is still synced")
	}
	if _, err := f.run("accounts.remove", map[string]string{"id": added.ID}, nil); err != nil {
		t.Fatal(err)
	}
	listed, err = f.run("accounts.list", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if answer := payload[accountscmd.ListAnswer](t, listed); len(answer.Accounts)+len(answer.Leaving) != 0 {
		t.Fatalf("listed %+v after the removal", answer)
	}
}
