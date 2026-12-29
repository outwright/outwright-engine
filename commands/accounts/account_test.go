// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/commands"
	accountscmd "github.com/outwright/outwright-engine/commands/accounts"
	"github.com/outwright/outwright-engine/fakes/davserver"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/fakes/smtpserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	accountservice "github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/activity"
	"github.com/outwright/outwright-engine/services/gmail"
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

// progressSink keeps the progress a command reports.
type progressSink struct {
	owner
	got []accountscmd.RemoveProgress
}

func (s *progressSink) Report(_ string, payload any) {
	if p, ok := payload.(accountscmd.RemoveProgress); ok {
		s.got = append(s.got, p)
	}
}

// pushes is the push to the phone, as accounts.set and accounts.set_off tell it.
type pushes struct {
	changed, moved, enabled []model.Account
	disabled                []model.AccountID
}

func (p *pushes) Enable(_ context.Context, a model.Account) error {
	p.enabled = append(p.enabled, a)
	return nil
}
func (p *pushes) Disable(_ context.Context, id model.AccountID) error {
	p.disabled = append(p.disabled, id)
	return nil
}
func (p *pushes) AccountChanged(_ context.Context, a model.Account) { p.changed = append(p.changed, a) }
func (p *pushes) MailboxChanged(_ context.Context, a model.Account) { p.moved = append(p.moved, a) }

// failingDrop is the calendars and contacts beside the mail, whose dropping of a side's data fails.
type failingDrop struct {
	accountscmd.DAVSettings
	sides []bool
	fail  bool
}

func (d *failingDrop) SideChanged(ctx context.Context, a model.Account, calendars bool) error {
	d.sides = append(d.sides, calendars)
	if d.fail {
		return errors.New("the store is full")
	}
	return d.DAVSettings.SideChanged(ctx, a, calendars)
}

// listing is an address source answering found.
type listing struct {
	found         []model.SenderAddress
	authoritative bool
}

func (l listing) Addresses(context.Context, model.Account) ([]model.SenderAddress, bool, error) {
	return l.found, l.authoritative, nil
}

type changeFixture struct {
	t        testing.TB
	imap     *imapserver.Server
	smtp     *smtpserver.Server
	env      *mailtest.Env
	registry *commands.Registry
	pushes   *pushes
	drop     *failingDrop
}

// newChangeFixture is a fake IMAP and SMTP server with an environment and the commands, no calendars
// or contacts.
func newChangeFixture(t testing.TB) *changeFixture {
	t.Helper()
	f := &changeFixture{t: t, imap: imapserver.Start(t, imapserver.Options{}), smtp: smtpserver.Start(t, smtpserver.Options{}),
		env: mailtest.New(t)}
	f.imap.AddFolder("Drafts", `\Drafts`)
	f.env.NoDAV()
	f.register(accountscmd.Deps{Accounts: f.env.Accounts, Mail: f.env.Coordinator})
	return f
}

// newSettingsFixture is newChangeFixture with the calendars and contacts beside the mail, the push
// and the activity board, and the drop of a side's data that can be made to fail.
func newSettingsFixture(t *testing.T, board *activity.Board) *changeFixture {
	t.Helper()
	f := &changeFixture{t: t, imap: imapserver.Start(t, imapserver.Options{}), smtp: smtpserver.Start(t, smtpserver.Options{}),
		env: mailtest.NewWith(t, mailtest.Options{DAV: true, Board: board}), pushes: &pushes{}, drop: &failingDrop{}}
	f.imap.AddFolder("Drafts", `\Drafts`)
	f.drop.DAVSettings = f.env.DAV
	f.register(accountscmd.Deps{Accounts: f.env.Accounts, Mail: f.env.Coordinator, DAV: f.drop, Push: f.pushes})
	return f
}

func (f *changeFixture) register(deps accountscmd.Deps) {
	f.registry = commands.NewRegistry()
	for _, s := range slices.Concat(accountscmd.Read(f.env.Coordinator, nil), accountscmd.Change(deps), accountscmd.SignIn(deps),
		accountscmd.Settings(deps), accountscmd.Addresses(deps), accountscmd.AutoReplies(deps)) {
		f.registry.Add(s)
	}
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

func payload[T any](t testing.TB, res commands.Result) T {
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

func payloadJSON(t testing.TB, res commands.Result) string {
	t.Helper()
	b, err := json.Marshal(res.Payload)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func failCode(err error) string {
	var fail *commands.Failure
	if errors.As(err, &fail) {
		return fail.Code
	}
	return ""
}

func (f *changeFixture) list() []accountscmd.Account {
	f.t.Helper()
	res, err := f.run("accounts.list", nil, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return payload[accountscmd.ListAnswer](f.t, res).Accounts
}

func (f *changeFixture) add(password string, shape ...func(*model.Account)) model.Account {
	f.t.Helper()
	return f.env.AddAccount(f.t, "Göran", imapserver.User, password,
		mailtest.Loopback(f.imap.Host(), f.imap.Port()), mailtest.Loopback(f.smtp.Host(), f.smtp.Port()), shape...)
}

func (f *changeFixture) get(id model.AccountID) accountscmd.Details {
	f.t.Helper()
	res, err := f.run("accounts.get", map[string]string{"id": string(id)}, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return payload[accountscmd.DetailsAnswer](f.t, res).Account
}

func (f *changeFixture) stored(id model.AccountID) model.Account {
	f.t.Helper()
	a, err := f.env.Accounts.Store.Account(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

// change keeps the account as mutate leaves it.
func (f *changeFixture) change(id model.AccountID, mutate func(*model.Account)) {
	f.t.Helper()
	a := f.stored(id)
	mutate(&a)
	if err := f.env.Accounts.Store.SaveAccount(context.Background(), a); err != nil {
		f.t.Fatal(err)
	}
}

// added is an account added on the fixture's servers, with mail synced in.
func (f *changeFixture) added() accountscmd.Account {
	f.t.Helper()
	f.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: one\r\n\r\nHi\r\n"), "INBOX")
	res, err := f.run("accounts.add", f.params(imapserver.Password), nil)
	if err != nil {
		f.t.Fatal(err)
	}
	a := payload[accountscmd.AddAnswer](f.t, res).Account
	f.env.Coordinator.RefreshAll(context.Background())
	return a
}

// oldPassword keeps a password the servers do not take in place of the account's.
func (f *changeFixture) oldPassword(id model.AccountID) {
	f.t.Helper()
	if err := f.env.Secrets().Set(accountservice.PasswordKey(id), model.NewSecret("an old password")); err != nil {
		f.t.Fatal(err)
	}
}

// kept is the account's password as kept for its servers.
func (f *changeFixture) kept(id model.AccountID) string {
	f.t.Helper()
	v, _, err := accountservice.ReadSecret(f.env.Secrets(), accountservice.PasswordKey(id), f.stored(id))
	if err != nil {
		f.t.Fatal(err)
	}
	return v.Reveal()
}

func (f *changeFixture) calendarNames() []string {
	f.t.Helper()
	list, err := f.env.DAV.Calendars(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	var names []string
	for _, c := range list {
		names = append(names, c.Name)
	}
	slices.Sort(names)
	return names
}

func (f *changeFixture) refreshCalendars(a model.Account) {
	f.t.Helper()
	if err := f.env.DAV.RefreshParts(wait.Context(f.t), f.stored(a.ID), true, false); err != nil {
		f.t.Fatal(err)
	}
}

// setting is the params of accounts.set for one of the account's settings, named as the command
// line names it.
func setting(a model.Account, name, value string) map[string]string {
	param := map[string]string{"sender-name": "sender_name", "username": "user", "calendar-address": "caldav",
		"contacts-address": "carddav"}[name]
	if param == "" {
		param = name
	}
	return map[string]string{"account": string(a.ID), param: value}
}

// password is the params of accounts.set for the account's password, which is a param of its own.
func password(a model.Account, value string) map[string]string {
	return map[string]string{"account": string(a.ID), "password": value}
}

// question is the question accounts.set asks for params, its report and what it prepared.
func (f *changeFixture) question(params map[string]string) (protocol.Ask, map[string]any, any) {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve("accounts.set", params)
	if err != nil {
		f.t.Fatal(err)
	}
	prepared, err := spec.Prepare(context.Background(), commands.Request{Params: resolved})
	if err != nil {
		f.t.Fatal(err)
	}
	ask := spec.Confirm(commands.Request{Params: resolved, Prepared: prepared})
	var report map[string]any
	if err := json.Unmarshal(ask.Report, &report); err != nil {
		f.t.Fatal(err)
	}
	return ask, report, prepared
}

// prepareFails is the code accounts.set refuses params with before the owner is asked, empty when it does not.
func (f *changeFixture) prepareFails(params map[string]string) string {
	f.t.Helper()
	spec, resolved, err := f.registry.Resolve("accounts.set", params)
	if err != nil {
		f.t.Fatal(err)
	}
	_, err = spec.Prepare(context.Background(), commands.Request{Params: resolved})
	if err == nil {
		return "(prepared)"
	}
	return failCode(err)
}

func (f *changeFixture) senders(id string) []accountscmd.SenderAddress {
	f.t.Helper()
	res, err := f.run("accounts.addresses", map[string]string{"id": id}, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return payload[accountscmd.AddressesAnswer](f.t, res).Addresses
}

// resetIDSeeds are ids a reset may be given: the account's own, none, and nonsense.
func resetIDSeeds(add func(id string)) {
	add("")
	add("nobody")
	add("\x00\r\n")
	add(strings.Repeat("a", 4096))
	add("' OR 1=1 --")
}

// checkResetID resets the account named id: any id but the account's own is not found, and the
// account stays either way.
func checkResetID(t testing.TB, f *changeFixture, own, id string) {
	t.Helper()
	spec, _ := f.registry.Lookup("accounts.reset")
	_ = spec.Confirm(commands.Request{Params: map[string]string{"id": id}})
	_, resolved, err := f.registry.Resolve("accounts.reset", map[string]string{"id": id})
	if err == nil {
		_, err = spec.Run(context.Background(), commands.Request{Params: resolved}, &owner{})
	}
	if id != own && err == nil {
		t.Errorf("reset %.60q, which is no account", id)
	}
	list, err := f.env.Coordinator.Accounts(context.Background())
	if err != nil || len(list) != 1 {
		t.Fatalf("accounts %+v (%v) after resetting %.60q", list, err, id)
	}
}

// An account's life: added, listed, changed, turned off, reset and removed, over one pair of
// fake mail servers, a calendars server and an activity board.
func TestAnAccountsLife(t *testing.T) {
	board := activity.New(time.Now, nil, nil)
	f := newSettingsFixture(t, board)
	ctx := context.Background()
	var a accountscmd.Account
	var stored model.Account

	if !t.Run("on an empty home nothing is listed", func(t *testing.T) {
		if got := f.list(); len(got) != 0 {
			t.Fatalf("accounts %+v", got)
		}
	}) {
		return
	}
	if !t.Run("an account whose password the server refuses is not added, and a check says why a server fails", func(t *testing.T) {
		if _, err := f.run("accounts.add", f.params("not the password"), nil); failCode(err) != protocol.CodeSignInNeeded {
			t.Fatalf("got %v", err)
		}
		if got := f.list(); len(got) != 0 {
			t.Errorf("accounts %+v", got)
		}
		refusing := smtpserver.Start(t, smtpserver.Options{GreetingCode: 554})
		other := f.env.AddAccount(t, "Göran", imapserver.User, imapserver.Password,
			mailtest.Loopback(f.imap.Host(), f.imap.Port()), mailtest.Loopback(refusing.Host(), refusing.Port()))
		res, err := f.run("accounts.check", map[string]string{"id": string(other.ID)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[accountscmd.CheckAnswer](t, res); got.OK || got.Code != protocol.CodeServerFailed {
			t.Errorf("check %+v", got)
		}
		if _, err := f.run("accounts.remove", map[string]string{"id": string(other.ID)}, nil); err != nil {
			t.Fatal(err)
		}
	}) {
		return
	}
	if !t.Run("an address book address the server refuses is told in the add's answer, the account added", func(t *testing.T) {
		books := davserver.StartCardDAV(t, davserver.Options{})
		params := f.params(imapserver.Password)
		params["carddav"] = books.URL("/.we").String()
		res, err := f.run("accounts.add", params, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := payload[accountscmd.AddAnswer](t, res).Account
		if got.Sync.Area != "contacts" || !strings.HasPrefix(got.Sync.Code, "dav.") {
			t.Errorf("the refused address book is not in the answer: %+v", got.Sync)
		}
		if _, err := f.run("accounts.remove", map[string]string{"id": got.ID}, nil); err != nil {
			t.Fatal(err)
		}
		// A server that did not answer in time is no refusal, as sync never reports one either.
		timedOut := []accountservice.DAVRefusal{{Service: accountservice.CardDAV, Err: context.DeadlineExceeded}}
		if got := accountscmd.RefusedSync(timedOut); got.Area != "" || got.Code != "" {
			t.Errorf("a side that timed out is told as refused: %+v", got)
		}
	}) {
		return
	}
	if !t.Run("an account added with the right password is listed with its sync state, synced and checked, its password a secret", func(t *testing.T) {
		a = f.added()
		stored = f.stored(model.AccountID(a.ID))
		if a.Address != imapserver.User || a.Name != "Example" || a.SenderName != "Göran" {
			t.Fatalf("added %+v", a)
		}
		got := f.list()
		if len(got) != 1 || got[0].ID != a.ID || got[0].Sync.State != "synced" {
			t.Fatalf("accounts %+v", got)
		}
		if _, err := time.Parse(time.RFC3339, got[0].Sync.SyncedAt); err != nil {
			t.Errorf("synced at %q", got[0].Sync.SyncedAt)
		}
		if _, synced := f.env.Coordinator.Syncer(model.AccountID(a.ID)); !synced {
			t.Error("the coordinator was not told of the account")
		}
		check, err := f.run("accounts.check", map[string]string{"id": a.ID}, nil)
		if err != nil || !payload[accountscmd.CheckAnswer](t, check).OK {
			t.Errorf("check %+v, %v", check.Payload, err)
		}
		if _, err := f.run("accounts.check", map[string]string{"id": "no-such-account"}, nil); failCode(err) != protocol.CodeNotFound {
			t.Errorf("an unknown account: %v", err)
		}
		for _, c := range f.registry.Catalog("open").Commands {
			for _, p := range c.Params {
				if p.Secret != ((c.Name == "accounts.add" || c.Name == "accounts.set") && p.Name == "password") {
					t.Errorf("%s %s: secret %v", c.Name, p.Name, p.Secret)
				}
			}
		}
		spec, _ := f.registry.Lookup("accounts.add")
		if ask := spec.Confirm(commands.Request{Params: f.params("hunter2-distinctive")}); !strings.Contains(ask.Text, imapserver.User) ||
			strings.Contains(ask.Text+string(ask.Report), "hunter2-distinctive") {
			t.Errorf("asked %+v", ask)
		}
		if b := payloadJSON(t, mustRun(t, f, "accounts.list")); strings.Contains(b, imapserver.Password) {
			t.Error("the answer carries the password")
		}
	}) {
		return
	}
	if !t.Run("an account is added with the user name, calendars address and Use JMAP it is given, and a bad one adds nothing", func(t *testing.T) {
		params := f.params(imapserver.Password)
		params["email"] = "someone.else@example.org"
		if _, err := f.run("accounts.add", params, nil); failCode(err) != protocol.CodeSignInNeeded {
			t.Fatalf("signed in as the address: %v", err)
		}
		params["user"], params["caldav"] = imapserver.User, "https://bad host/"
		if _, err := f.run("accounts.add", params, nil); failCode(err) != protocol.CodeResolveFailed {
			t.Fatalf("a bad address: %v", err)
		}
		params["caldav"], params["use_jmap"] = "http://127.0.0.1:1/cal/", "perhaps"
		if _, err := f.run("accounts.add", params, nil); err == nil {
			t.Fatal("use_jmap perhaps was taken")
		}
		if got := f.list(); len(got) != 1 {
			t.Fatalf("kept %+v", got)
		}
		params["use_jmap"] = protocol.BoolNo
		if _, err := f.run("accounts.add", params, nil); err != nil {
			t.Fatal(err)
		}
		list, err := f.env.Coordinator.Accounts(ctx)
		if err != nil || len(list) != 2 {
			t.Fatalf("accounts %v, %v", list, err)
		}
		b := list[1]
		if b.Email == imapserver.User {
			b = list[0]
		}
		if b.Email != "someone.else@example.org" || b.User != imapserver.User || b.CalDAV != params["caldav"] {
			t.Errorf("kept %+v", b)
		}
		if on, err := f.env.Accounts.UseJMAP(ctx, b.ID); err != nil || on {
			t.Errorf("Use JMAP is %v (%v)", on, err)
		}
		if _, err := f.run("accounts.remove", map[string]string{"id": string(b.ID)}, nil); err != nil {
			t.Fatal(err)
		}
	}) {
		return
	}
	if !t.Run("an add outside the address's domain asks the owner again naming the servers, a no adds nothing", func(t *testing.T) {
		f.env.Discover("outside.example", "127.0.0.1", f.imap.Port(), "127.0.0.1", f.smtp.Port())
		params := map[string]string{"email": "pat@outside.example", "password": imapserver.Password}
		before := f.imap.LoginAttempts()
		no := &owner{answers: []bool{false}}
		if _, err := f.run("accounts.add", params, no); failCode(err) != protocol.CodeDeclined {
			t.Fatalf("got %v", err)
		}
		if len(no.asked) != 1 || !strings.Contains(no.asked[0].Text, "127.0.0.1") || !strings.Contains(string(no.asked[0].Report), "127.0.0.1") ||
			strings.Contains(no.asked[0].Text+string(no.asked[0].Report), imapserver.Password) {
			t.Fatalf("asked %+v", no.asked)
		}
		if got := f.list(); len(got) != 1 || f.imap.LoginAttempts() != before {
			t.Errorf("accounts %+v, %d logins", got, f.imap.LoginAttempts()-before)
		}
		yes := &owner{answers: []bool{true}}
		_, err := f.run("accounts.add", params, yes)
		if code := failCode(err); code == protocol.CodeDeclined || code == "" || len(yes.asked) != 1 {
			t.Fatalf("got %v, asked %d", err, len(yes.asked))
		}
	}) {
		return
	}
	if !t.Run("an account is read with its settings and never a secret, and named, its sender name and initials set and nonsense refused", func(t *testing.T) {
		got := f.get(model.AccountID(a.ID))
		if got.Address != imapserver.User || got.User != imapserver.User || got.Auth != string(model.AuthPassword) || got.Provider != string(model.Standard) ||
			got.IMAP.Host != f.imap.Host() || got.SMTP.Port != int(f.smtp.Port()) || got.MailVia != string(model.MailViaIMAP) {
			t.Errorf("got %+v", got)
		}
		if _, err := f.run("accounts.get", map[string]string{"id": "nobody"}, nil); failCode(err) != protocol.CodeNotFound {
			t.Errorf("an unknown account: %v", err)
		}
		f.change(model.AccountID(a.ID), func(m *model.Account) { m.ColorIndex = 5 })
		if got := f.list(); got[0].Color != 5 {
			t.Errorf("colour %+v", got[0])
		}
		res, err := f.run("accounts.set", setting(stored, "name", "Work"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[accountscmd.DetailsAnswer](t, res).Account; got.Name != "Work" || got.DefaultName != "Example" || got.SenderName != "Göran" {
			t.Errorf("answered %+v", got)
		}
		if _, err := f.run("accounts.set", setting(stored, "sender-name", "Ann Smith"), nil); err != nil {
			t.Fatal(err)
		}
		if got := f.list(); got[0].SenderName != "Ann Smith" || got[0].Name != "Work" {
			t.Errorf("listed %+v", got)
		}
		if syncer, ok := f.env.Coordinator.Syncer(model.AccountID(a.ID)); !ok || syncer.Account().DisplayName != "Ann Smith" {
			t.Error("the account's syncer did not follow")
		}
		if _, err := f.run("accounts.set", setting(stored, "initials", " VK "), nil); err != nil || f.get(model.AccountID(a.ID)).Initials != "VK" {
			t.Errorf("initials: %v", err)
		}
		if _, err := f.run("accounts.set", setting(stored, "name", " "), nil); err != nil {
			t.Fatal(err)
		}
		if got := f.list(); got[0].Name != "Example" {
			t.Errorf("a blank name: listed %+v", got)
		}
		for _, params := range []map[string]string{{"account": a.ID}, setting(stored, "initials", "ABCD"), setting(stored, "imap", ""),
			setting(stored, "imap", "mail.example.org:x"), setting(stored, "smtp", "mail.example.org/ssl"), setting(stored, "imap", "not a host"),
			setting(stored, "name", strings.Repeat("x", 300)), setting(stored, "calendar-address", "https://me:secret@dav.example.org/"),
			password(stored, " \n")} {
			if code := f.prepareFails(params); code != protocol.CodeInvalidInput {
				t.Errorf("%v: %s", params, code)
			}
		}
		if _, err := f.run("accounts.set", map[string]string{"account": "nobody", "name": "X"}, nil); failCode(err) != protocol.CodeNotFound {
			t.Errorf("an unknown account: %v", err)
		}
		// Several settings go in one call, one question, one answer; one bad among them keeps none.
		params := map[string]string{"account": a.ID, "name": "Work", "sender_name": "Ann", "initials": "AS", "user": imapserver.User}
		_, report, _ := f.question(params)
		if report["name"] != "Work" || report["initials"] != "AS" || report["user"] != imapserver.User {
			t.Errorf("the one question names %v", report)
		}
		if _, err := f.run("accounts.set", map[string]string{"account": a.ID, "name": "Tmp", "user": "somebody-else"}, nil); failCode(err) != protocol.CodeSignInNeeded {
			t.Fatalf("a refused user name: %v", err)
		}
		if s := f.stored(model.AccountID(a.ID)); s.Label == "Tmp" || s.User != imapserver.User {
			t.Errorf("kept %+v", s)
		}
		if _, err := f.run("accounts.set", params, nil); err != nil {
			t.Fatal(err)
		}
		if s := f.stored(model.AccountID(a.ID)); s.Label != "Work" || s.DisplayName != "Ann" || s.Initials != "AS" {
			t.Errorf("kept %+v", s)
		}
		stored = f.stored(model.AccountID(a.ID))
	}) {
		return
	}
	if !t.Run("addresses: suggested from the server, added unchecked from an authoritative list and checked from any other, refusals carrying the server's answer", func(t *testing.T) {
		id := a.ID
		if got := f.senders(id); len(got) != 0 {
			t.Fatalf("a new account has %+v", got)
		}
		f.env.Accounts.Sources = []accountservice.AddressSource{listing{found: []model.SenderAddress{{Email: "info@example.org", Name: "Info"}}, authoritative: true}}
		res, err := f.run("accounts.addresses.suggest", map[string]string{"id": id}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[accountscmd.SuggestAnswer](t, res); !got.FromServer || len(got.Addresses) != 1 || got.Addresses[0].Address != "info@example.org" {
			t.Fatalf("suggested %+v", got)
		}
		f.smtp.RefuseSender("info@example.org", 553)
		f.smtp.RefuseSender("other@example.org", 553)
		if _, err := f.run("accounts.addresses.add", map[string]string{"id": id, "address": "info@example.org", "name": "Info", "from_server": "yes"}, nil); err != nil {
			t.Fatal(err)
		}
		_, err = f.run("accounts.addresses.add", map[string]string{"id": id, "address": "other@example.org", "from_server": "yes"}, nil)
		var fail *commands.Failure
		if !errors.As(err, &fail) || fail.Code != protocol.CodeRefused {
			t.Fatalf("an address the list lacks: %v", err)
		}
		var refusal accountscmd.SenderRefusal
		if err := json.Unmarshal(fail.Payload, &refusal); err != nil || refusal.Code != 553 || refusal.Text == "" {
			t.Fatalf("payload %s: %v", fail.Payload, err)
		}
		f.env.Accounts.Sources = []accountservice.AddressSource{listing{found: []model.SenderAddress{{Email: "info2@example.org"}}}}
		f.smtp.RefuseSender("info2@example.org", 553)
		if _, err := f.run("accounts.addresses.add", map[string]string{"id": id, "address": "info2@example.org", "from_server": "yes"}, nil); failCode(err) != protocol.CodeRefused {
			t.Fatalf("a non-authoritative list: %v", err)
		}
		if _, err := f.run("accounts.addresses.add", map[string]string{"id": id, "address": "not an address"}, nil); failCode(err) != protocol.CodeInvalidInput {
			t.Fatalf("a broken address: %v", err)
		}
		if _, err := f.run("accounts.addresses.update", map[string]string{"id": id, "address": "info@example.org", "name": "Info",
			"signature": "-- Info", "own_signature": "yes"}, nil); err != nil {
			t.Fatal(err)
		}
		if want := (accountscmd.SenderAddress{Address: "info@example.org", Name: "Info", Signature: "-- Info", OwnSignature: true}); len(f.senders(id)) != 1 || f.senders(id)[0] != want {
			t.Fatalf("got %+v", f.senders(id))
		}
		if _, err := f.run("accounts.addresses.update", map[string]string{"id": id, "address": "nobody@example.org", "name": "X"}, nil); failCode(err) != protocol.CodeNotFound {
			t.Fatalf("an unknown address: %v", err)
		}
		if got := f.list(); len(got[0].Senders) != 1 || got[0].Senders[0] != (accountscmd.Sender{Address: "info@example.org", Name: "Info"}) {
			t.Fatalf("listed %+v", got[0].Senders)
		}
		if _, err := f.run("accounts.addresses.remove", map[string]string{"id": id, "address": "INFO@example.org"}, nil); err != nil || len(f.senders(id)) != 0 {
			t.Fatalf("remove: %v", err)
		}
	}) {
		return
	}
	if !t.Run("automatic replies are read, set queued with a period, refused where unsupported and keep what a call leaves out", func(t *testing.T) {
		st := f.env.Store()
		if err := st.SetAutoReplyPath(ctx, a.ID, model.AutoReplyPathManageSieve); err != nil {
			t.Fatal(err)
		}
		settle := func(schedule bool) {
			read := model.AutoReplies{AutoReplySetting: model.AutoReplySetting{Message: "Away"}, CanSchedule: schedule, ReadAt: time.Now()}
			if err := st.SettleAutoReplies(ctx, a.ID, read, nil); err != nil {
				t.Fatal(err)
			}
		}
		settle(true)
		res, err := f.run("accounts.autoreplies", map[string]string{"account": a.ID}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[accountscmd.AutoRepliesAnswer](t, res); got.Account != a.ID || got.Enabled || got.Message != "Away" || got.Path != "manageSieve" || !got.CanSchedule {
			t.Fatalf("read %+v", got)
		}
		res, err = f.run("accounts.autoreplies.set", map[string]string{"account": a.ID, "enabled": protocol.BoolYes,
			"message": "Back Monday", "start": "2026-12-20T08:00:00Z", "end": "2027-01-07T08:00:00Z"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[accountscmd.AutoRepliesAnswer](t, res); !got.Enabled || got.Message != "Back Monday" || got.Start != "2026-12-20T08:00:00Z" || got.End != "2027-01-07T08:00:00Z" {
			t.Fatalf("set %+v", got)
		}
		if s, _ := f.registry.Lookup("accounts.autoreplies.set"); s.Class != protocol.ClassAccounts {
			t.Errorf("class %+v", s.Command)
		}
		res, err = f.run("accounts.autoreplies.set", map[string]string{"account": a.ID, "enabled": protocol.BoolNo}, nil)
		if err != nil || payload[accountscmd.AutoRepliesAnswer](t, res).Message != "Back Monday" {
			t.Fatalf("omitted not kept: %v", err)
		}
		settle(false)
		for name, params := range map[string]map[string]string{
			"an audience":   {"account": a.ID, "enabled": protocol.BoolYes, "audience": "organization"},
			"a period":      {"account": a.ID, "enabled": protocol.BoolYes, "start": "2026-12-20", "end": "2026-12-27"},
			"only a start":  {"account": a.ID, "enabled": protocol.BoolYes, "start": "2026-12-20"},
			"end too early": {"account": a.ID, "enabled": protocol.BoolYes, "start": "2026-12-20", "end": "2026-12-19"},
		} {
			if _, err := f.run("accounts.autoreplies.set", params, nil); failCode(err) != protocol.CodeInvalidInput {
				t.Errorf("%s: %v", name, err)
			}
		}
	}) {
		return
	}
	if !t.Run("servers and password are checked before they are kept: a refusal keeps the old, a good one is kept and the syncer and push follow", func(t *testing.T) {
		f.oldPassword(model.AccountID(a.ID))
		if _, err := f.run("accounts.set", password(stored, "still wrong"), nil); failCode(err) != protocol.CodeSignInNeeded || f.kept(stored.ID) != "an old password" {
			t.Fatalf("a refused password: %v", err)
		}
		if _, err := f.run("accounts.set", map[string]string{"account": a.ID, "password": "wrong", "name": "Tmp"}, nil); failCode(err) != protocol.CodeSignInNeeded || f.stored(stored.ID).Label == "Tmp" {
			t.Fatalf("a refused password keeps the other settings: %v", err)
		}
		res, err := f.run("accounts.set", password(stored, imapserver.Password), nil)
		if err != nil || f.kept(stored.ID) != imapserver.Password || strings.Contains(payloadJSON(t, res)+res.Answer, imapserver.Password) {
			t.Fatalf("a good password: %v", err)
		}
		// A Gmail password is kept as Google takes it, without the spaces it is shown with.
		f.env.Accounts.Providers.Register(gmail.Provider{})
		f.change(stored.ID, func(m *model.Account) { m.Provider = gmail.ID })
		f.oldPassword(stored.ID)
		spaced := " " + imapserver.Password[:3] + " " + imapserver.Password[3:] + "\n"
		if _, err := f.run("accounts.set", password(stored, spaced), nil); err != nil || f.kept(stored.ID) != imapserver.Password {
			t.Fatalf("gmail: %v, kept %q", err, f.kept(stored.ID))
		}
		f.change(stored.ID, func(m *model.Account) { m.Provider = model.Standard })
		other := imapserver.Start(t, imapserver.Options{})
		gone := imapserver.Start(t, imapserver.Options{})
		goneAt := net.JoinHostPort(gone.Host(), strconv.Itoa(int(gone.Port())))
		gone.Stop()
		if _, err := f.run("accounts.set", setting(stored, "imap", goneAt+"/plain-loopback"), nil); failCode(err) != protocol.CodeServerFailed || f.stored(stored.ID).IMAP != stored.IMAP {
			t.Fatalf("a server that is not there: %v", err)
		}
		refusing := smtpserver.Start(t, smtpserver.Options{GreetingCode: 554})
		if _, err := f.run("accounts.set", setting(stored, "smtp", net.JoinHostPort(refusing.Host(), strconv.Itoa(int(refusing.Port())))+"/plain-loopback"), nil); failCode(err) != protocol.CodeServerFailed ||
			f.stored(stored.ID).SMTP != stored.SMTP {
			t.Fatalf("a server that refuses: %v", err)
		}
		_, report, _ := f.question(setting(stored, "imap", "imap.other.example.com:1993/plain-loopback"))
		if report["elsewhere"] != "imap.other.example.com" {
			t.Errorf("a new host outside the domain: %v", report)
		}
		if _, err := f.run("accounts.set", setting(stored, "imap", "localhost:"+strconv.Itoa(int(other.Port()))+"/plain-loopback"), nil); err != nil {
			t.Fatal(err)
		}
		if got := f.stored(stored.ID).IMAP; got.Host != "localhost" || got.Port != other.Port() {
			t.Errorf("kept %+v", got)
		}
		if len(f.pushes.moved) != 1 || f.pushes.moved[0].IMAP.Host != "localhost" {
			t.Errorf("push told of the mailbox moving: %d", len(f.pushes.moved))
		}
		if _, err := f.run("accounts.set", setting(stored, "imap", net.JoinHostPort(f.imap.Host(), strconv.Itoa(int(f.imap.Port())))+"/plain-loopback"), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := f.run("accounts.set", setting(stored, "name", "Work"), nil); err != nil || len(f.pushes.changed) == 0 || f.pushes.changed[len(f.pushes.changed)-1].Label != "Work" {
			t.Errorf("push told %+v: %v", f.pushes.changed, err)
		}
		if _, err := f.run("accounts.set", setting(stored, "name", ""), nil); err != nil {
			t.Fatal(err)
		}
	}) {
		return
	}
	if !t.Run("the calendars and contacts addresses: an https address is used and a blank one turns the side off, one found elsewhere waits for the owner's yes", func(t *testing.T) {
		first, second := davserver.StartCalDAV(t, davserver.Options{}), davserver.StartCalDAV(t, davserver.Options{})
		first.AddCalendar("Old", davserver.Calendar{})
		second.AddCalendar("New", davserver.Calendar{})
		waiting := "https://elsewhere.example.net/cal/"
		f.change(stored.ID, func(m *model.Account) {
			m.CalDAV, m.CalDAVUnconfirmed, m.CardDAVOff = first.URL("/").String(), waiting, true
		})
		f.refreshCalendars(stored)
		if names := f.calendarNames(); !slices.Equal(names, []string{"Old"}) {
			t.Fatalf("calendars %v", names)
		}
		if got := f.get(stored.ID); got.CalDAV != first.URL("/").String() || got.CalDAVWaiting != waiting || !got.CardDAVOff {
			t.Fatalf("read %+v", got)
		}
		if _, err := f.run("accounts.set", setting(stored, "calendar-address", "http://cal.example.org/"), nil); failCode(err) != protocol.CodeInvalidInput ||
			f.get(stored.ID).CalDAV != first.URL("/").String() {
			t.Fatalf("an http address: %v", err)
		}
		res, err := f.run("accounts.set", setting(stored, "calendar-address", " "+second.URL("/").String()+" "), nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[accountscmd.DetailsAnswer](t, res).Account; got.CalDAV != second.URL("/").String() || got.CalDAVWaiting != "" || got.CalDAVOff {
			t.Errorf("answered %+v", got)
		}
		f.refreshCalendars(stored)
		if names := f.calendarNames(); !slices.Equal(names, []string{"New"}) {
			t.Errorf("calendars after the change %v", names)
		}
		// The contacts were off: an address given turns them on; both given with the account's own settings go together.
		if _, err := f.run("accounts.set", map[string]string{"account": a.ID, "name": "Work", "carddav": "https://card.example.org/"}, nil); err != nil {
			t.Fatal(err)
		}
		if got := f.get(stored.ID); got.CardDAV != "https://card.example.org/" || got.CardDAVOff || got.Name != "Work" {
			t.Errorf("contacts %+v", got)
		}
		if _, err := f.run("accounts.set", map[string]string{"account": a.ID, "name": "Tmp", "caldav": "https://cal.example.org/", "carddav": "http://card.example.org/"}, nil); failCode(err) != protocol.CodeInvalidInput ||
			f.get(stored.ID).Name == "Tmp" {
			t.Errorf("one address not fine keeps nothing: %v", err)
		}
		if _, err := f.run("accounts.set", map[string]string{"account": a.ID, "user": "somebody-else", "caldav": ""}, nil); failCode(err) != protocol.CodeSignInNeeded ||
			!slices.Equal(f.calendarNames(), []string{"New"}) {
			t.Errorf("a refused check drops nothing: %v", err)
		}
		// An address found elsewhere: a yes uses it, a no beside one in use keeps that one, a no leaving none turns the side off.
		third := davserver.StartCalDAV(t, davserver.Options{})
		third.AddCalendar("Work", davserver.Calendar{})
		f.change(stored.ID, func(m *model.Account) { m.CalDAV, m.CalDAVUnconfirmed = "", third.URL("/").String() })
		if _, err := f.run("accounts.dav_confirm", map[string]string{"account": a.ID, "kind": "calendars", "yes": "yes"}, nil); err != nil {
			t.Fatal(err)
		}
		if got := f.get(stored.ID); got.CalDAV != third.URL("/").String() || got.CalDAVWaiting != "" || got.CalDAVOff {
			t.Errorf("a yes: %+v", got)
		}
		f.change(stored.ID, func(m *model.Account) { m.CalDAVUnconfirmed = "https://other.example.net/" })
		if _, err := f.run("accounts.dav_confirm", map[string]string{"account": a.ID, "kind": "calendars", "yes": "no"}, nil); err != nil ||
			f.get(stored.ID).CalDAV != third.URL("/").String() {
			t.Errorf("a no beside one in use: %v", err)
		}
		f.change(stored.ID, func(m *model.Account) { m.CalDAV, m.CalDAVUnconfirmed = "", "https://dav.other.example.net/cal/" })
		params := map[string]string{"account": a.ID, "kind": "calendars", "yes": "yes"}
		spec, resolved, err := f.registry.Resolve("accounts.dav_confirm", params)
		if err != nil {
			t.Fatal(err)
		}
		prepared, err := spec.Prepare(ctx, commands.Request{Params: resolved})
		if err != nil {
			t.Fatal(err)
		}
		if ask := spec.Confirm(commands.Request{Params: resolved, Prepared: prepared}); !strings.Contains(ask.Text, "dav.other.example.net") {
			t.Errorf("asked %q", ask.Text)
		}
		f.change(stored.ID, func(m *model.Account) { m.CalDAVUnconfirmed = "https://dav.attacker.example/" })
		if _, err := spec.Run(ctx, commands.Request{Params: resolved, Prepared: prepared}, &owner{}); failCode(err) != accountscmd.CodeChangedMeanwhile {
			t.Fatalf("an answer for another address: %v", err)
		}
		if _, err := f.run("accounts.dav_confirm", map[string]string{"account": a.ID, "kind": "calendars", "yes": "no"}, nil); err != nil {
			t.Fatal(err)
		}
		if got := f.get(stored.ID); got.CalDAV != "" || got.CalDAVWaiting != "" || !got.CalDAVOff {
			t.Errorf("a no leaving none: %+v", got)
		}
		// A blank where there was an address says what is lost when changes are unsent, drops what the side held and asks the owner; where none was it leaves the side on.
		f.change(stored.ID, func(m *model.Account) { m.CalDAV, m.CalDAVOff = first.URL("/").String(), false })
		f.refreshCalendars(stored)
		cals, err := f.env.DAV.Calendars(ctx)
		if err != nil || len(cals) == 0 {
			t.Fatalf("calendars %v, %v", cals, err)
		}
		start := time.Now().Add(2 * time.Hour)
		if _, err := f.env.DAV.CreateEvent(ctx, model.EventDetails{Title: "One", Start: model.UTCTime(start), End: model.UTCTime(start.Add(time.Hour))}, nil, cals[0].ID); err != nil {
			t.Fatal(err)
		}
		ask, report, prepared := f.question(setting(stored, "calendar-address", ""))
		if report["unsent_calendars"] != float64(1) || !strings.Contains(ask.Text, "1 event change") {
			t.Errorf("asked %q, %v", ask.Text, report)
		}
		if m, ok := prepared.(interface{ MustAsk() bool }); !ok || !m.MustAsk() {
			t.Error("an owner's app is not asked")
		}
		if _, report, _ := f.question(map[string]string{"account": a.ID, "caldav": "https://dav.other.example.com/cal/", "carddav": "http://127.0.0.1:8008/"}); report["elsewhere"] != "dav.other.example.com" || report["unencrypted"] != "127.0.0.1" {
			t.Errorf("report %v", report)
		}
		f.env.SendChanges(t)
		if _, err := f.run("accounts.set", setting(stored, "calendar-address", ""), nil); err != nil {
			t.Fatal(err)
		}
		if got := f.get(stored.ID); got.CalDAV != "" || !got.CalDAVOff || len(f.calendarNames()) != 0 {
			t.Errorf("blanked %+v, calendars %v", got, f.calendarNames())
		}
		f.change(stored.ID, func(m *model.Account) { m.CalDAV, m.CalDAVOff, m.CardDAV, m.CardDAVOff = "", false, "", false })
		if _, err := f.run("accounts.set", setting(stored, "calendar-address", ""), nil); err != nil || f.get(stored.ID).CalDAVOff {
			t.Errorf("a blank where none was: %v", err)
		}
		// What fails after the settings are kept leaves them kept and answers as kept.
		f.change(stored.ID, func(m *model.Account) { m.CalDAV, m.CardDAV = "https://cal.example.org/", "https://card.example.org/" })
		f.drop.fail, f.drop.sides = true, nil
		defer func() { f.drop.fail = false }()
		res, err = f.run("accounts.set", map[string]string{"account": a.ID, "sender_name": "Ann Smith", "caldav": "", "carddav": ""}, nil)
		if err != nil {
			t.Fatalf("the settings were kept, and the answer is an error: %v", err)
		}
		if got := payload[accountscmd.DetailsAnswer](t, res).Account; got.SenderName != "Ann Smith" || !got.CalDAVOff || !got.CardDAVOff {
			t.Errorf("answered %+v", got)
		}
		if !slices.Equal(f.drop.sides, []bool{true, false}) || len(res.Log) == 0 {
			t.Errorf("the drops tried: %v, logged %v", f.drop.sides, res.Log)
		}
		f.change(stored.ID, func(m *model.Account) { m.CalDAVOff, m.CardDAVOff = false, false })
	}) {
		return
	}
	if !t.Run("what an address's servers are, found and told: discover, the provider's own servers, the software they run and the mail's protocol", func(t *testing.T) {
		f.env.Discover("example.org", "mail.example.org", 993, "smtp.example.org", 465)
		f.env.Accounts.Probe = func(_ context.Context, u *url.URL) (*url.URL, bool, bool) {
			switch u.String() {
			case "https://example.org/.well-known/caldav":
				found, _ := url.Parse("https://dav.example.org/cal/jo/")
				return found, true, true
			case "https://example.org/.well-known/carddav":
				found, _ := url.Parse("https://dav.provider.example/book/jo/")
				return found, true, true
			}
			return nil, false, true
		}
		res, err := f.run("accounts.discover", map[string]string{"email": "jo@example.org"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := payload[accountscmd.DiscoverAnswer](t, res)
		if got.IMAP != (accountscmd.Server{Host: "mail.example.org", Port: 993, Security: "tls"}) || got.Guessed || got.CalDAV != "https://dav.example.org/cal/jo/" ||
			got.CardDAV != "https://dav.provider.example/book/jo/" || !slices.Equal(got.Outside, []string{"dav.provider.example"}) {
			t.Errorf("found %+v", got)
		}
		f.env.Discover("example.net", "imap.provider.example", 993, "smtp.example.net", 465)
		if res, err = f.run("accounts.discover", map[string]string{"email": "jo@example.net"}, nil); err != nil || !slices.Equal(payload[accountscmd.DiscoverAnswer](t, res).Outside, []string{"imap.provider.example"}) {
			t.Errorf("outside: %v", err)
		}
		if res, err = f.run("accounts.discover", map[string]string{"email": "jo@example.com"}, nil); err != nil || !payload[accountscmd.DiscoverAnswer](t, res).Guessed {
			t.Errorf("guessed: %v", err)
		}
		if _, err := f.run("accounts.discover", map[string]string{"email": "nobody"}, nil); failCode(err) != protocol.CodeResolveFailed {
			t.Errorf("no domain: %v", err)
		}
		res, err = f.run("accounts.discover", map[string]string{"email": "me@gmail.com"}, nil)
		if g := payload[accountscmd.DiscoverAnswer](t, res); err != nil || g.Provider != "gmail" || g.IMAP.Host != "imap.gmail.com" || g.SMTP.Port != 465 || g.Guessed || len(g.Outside) != 0 {
			t.Errorf("gmail %+v: %v", g, err)
		}
		f.imap.Identify(map[string]string{"name": "Dovecot", "version": "2.4.1"})
		var software accountscmd.SoftwareAnswer
		wait.Until(t, "what the servers say answered", func() bool {
			res, err := f.run("accounts.software", map[string]string{"account": a.ID}, nil)
			if err != nil {
				t.Fatal(err)
			}
			software = payload[accountscmd.SoftwareAnswer](t, res)
			return software.Mail.Name != ""
		})
		if software.Mail.Name != "Dovecot" || software.Mail.Version != "2.4.1" || software.Checking {
			t.Errorf("software %+v", software)
		}
		if _, err := f.run("accounts.software", map[string]string{"account": "nobody"}, nil); failCode(err) != protocol.CodeNotFound {
			t.Errorf("no such account: %v", err)
		}
		f.change(stored.ID, func(m *model.Account) { m.MailVia = model.MailViaJMAP })
		if got := f.get(stored.ID).MailVia; got != string(model.MailViaJMAP) {
			t.Errorf("mail via %q", got)
		}
		f.change(stored.ID, func(m *model.Account) { m.MailVia = model.MailViaIMAP })
		if got := f.get(stored.ID); got.JMAPOffered || !got.UseJMAP {
			t.Fatalf("before any answer: offered %v, use %v", got.JMAPOffered, got.UseJMAP)
		}
		if err := f.env.Accounts.SetJMAPOffered(ctx, stored.ID, true); err != nil {
			t.Fatal(err)
		}
		res, err = f.run("accounts.set", setting(stored, "use_jmap", "no"), &owner{answers: []bool{true}})
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[accountscmd.DetailsAnswer](t, res).Account; !got.JMAPOffered || got.UseJMAP {
			t.Fatalf("answered offered %v, use %v", got.JMAPOffered, got.UseJMAP)
		}
		if _, err := f.run("accounts.set", setting(stored, "use_jmap", "perhaps"), nil); err == nil {
			t.Fatal("a value that is no yes or no was taken")
		}
		if _, err := f.run("accounts.set", setting(stored, "use_jmap", "yes"), &owner{answers: []bool{true}}); err != nil {
			t.Fatal(err)
		}
	}) {
		return
	}
	if !t.Run("an account that signs in in the browser or on its own server's page has its servers from that sign-in: they are refused, a name is not, and a password switches it back", func(t *testing.T) {
		f.change(stored.ID, func(m *model.Account) {
			m.Auth, m.MailVia, m.Provider = model.AuthOAuth, model.MailViaGraph, model.ProviderID("browser-test")
		})
		for _, params := range []map[string]string{setting(stored, "imap", "mail.example.org"), setting(stored, "smtp", "mail.example.org"),
			setting(stored, "username", "x"), password(stored, "x"), setting(stored, "calendar-address", "https://dav.example.org/")} {
			if _, err := f.run("accounts.set", params, nil); err == nil {
				t.Errorf("%v: changed", params)
			}
		}
		if got := f.stored(stored.ID); got.IMAP != stored.IMAP || got.User != stored.User {
			t.Errorf("changed to %+v", got)
		}
		if _, err := f.run("accounts.set", setting(stored, "name", "Work"), nil); err != nil {
			t.Errorf("a name: %v", err)
		}
		if _, err := f.run("accounts.set", setting(stored, "name", ""), nil); err != nil {
			t.Fatal(err)
		}
		f.change(stored.ID, func(m *model.Account) {
			m.Auth, m.MailVia, m.Provider = model.AuthPassword, model.MailViaIMAP, model.Standard
		})
		if f.get(stored.ID).ServerSignIn || f.list()[0].ServerSignIn {
			t.Error("a password account whose server offers nothing")
		}
		server := &model.OAuthServer{Issuer: "https://auth.example.org", ClientID: "outwright", Registered: true,
			Scopes: []string{"urn:ietf:params:oauth:scope:mail", "offline_access"}}
		f.change(stored.ID, func(m *model.Account) { m.Auth, m.OAuth = model.AuthOAuth, server })
		if err := f.env.Secrets().Remove(accountservice.PasswordKey(stored.ID)); err != nil {
			t.Fatal(err)
		}
		if err := f.env.Secrets().Set(accountservice.RefreshKey(stored.ID), model.NewSecret("refresh")); err != nil {
			t.Fatal(err)
		}
		if !f.get(stored.ID).ServerSignIn || !f.list()[0].ServerSignIn {
			t.Error("an account that signs in on its server's page")
		}
		for _, params := range []map[string]string{setting(stored, "imap", "mail.example.org"), setting(stored, "username", "x"), setting(stored, "caldav", "https://example.org/dav/")} {
			if _, err := f.run("accounts.set", params, nil); failCode(err) != protocol.CodeInvalidInput {
				t.Errorf("%v: %v", params, err)
			}
		}
		if _, err := f.run("accounts.set", map[string]string{"account": a.ID, "password": imapserver.Password, "user": "someone"}, &owner{answers: []bool{true}}); failCode(err) != protocol.CodeInvalidInput {
			t.Errorf("a password with servers: %v", err)
		}
		if _, err := f.run("accounts.set", map[string]string{"account": a.ID, "password": "wrong"}, &owner{answers: []bool{true}}); failCode(err) != protocol.CodeSignInNeeded ||
			!accountservice.UsesOAuthBearer(f.stored(stored.ID)) {
			t.Fatalf("a wrong password: %v", err)
		}
		res, err := f.run("accounts.set", map[string]string{"account": a.ID, "password": imapserver.Password}, &owner{answers: []bool{true}})
		if err != nil {
			t.Fatal(err)
		}
		if got := payload[accountscmd.DetailsAnswer](t, res).Account; got.Auth != string(model.AuthPassword) || !got.ServerSignIn {
			t.Errorf("answered %+v", got)
		}
		if s := f.stored(stored.ID); s.Auth != model.AuthPassword || s.OAuth != nil {
			t.Errorf("kept %+v", s)
		}
	}) {
		return
	}
	if !t.Run("an account with unsent work stays on; turned off it is listed off and its push goes, turned on its push returns when its notifications are on", func(t *testing.T) {
		f.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: two\r\n\r\nHi\r\n"), "INBOX")
		f.env.Coordinator.RefreshAll(ctx)
		inbox := f.env.Folder(t, stored.ID, model.FolderInbox)
		ids, err := f.env.Accounts.Store.UnreadMessages(ctx, inbox.ID, 10)
		if err != nil || len(ids) == 0 {
			t.Fatalf("the message: %v %v", ids, err)
		}
		if _, err := f.env.Accounts.Store.Enqueue(ctx, model.SetFlagged(ids[0], true)); err != nil {
			t.Fatal(err)
		}
		off := func(value string) error {
			_, err := f.run("accounts.set_off", map[string]string{"account": a.ID, "off": value}, nil)
			return err
		}
		if err := off(protocol.BoolYes); failCode(err) != accountscmd.CodeUnsentWork || f.list()[0].Off {
			t.Fatalf("unsent work: %v", err)
		}
		f.env.SendChanges(t)
		if err := f.env.Accounts.Store.SetNotifies(ctx, stored.ID, true); err != nil {
			t.Fatal(err)
		}
		if err := off(protocol.BoolYes); err != nil || !f.list()[0].Off || !slices.Equal(f.pushes.disabled, []model.AccountID{stored.ID}) {
			t.Fatalf("off: %v, listed %+v, push turned off for %v", err, f.list(), f.pushes.disabled)
		}
		if on, err := f.env.Accounts.Store.Notifies(ctx, stored.ID); err != nil || !on {
			t.Errorf("Notifications %v, %v; want left on", on, err)
		}
		if err := off(protocol.BoolNo); err != nil || f.list()[0].Off || len(f.pushes.enabled) != 1 {
			t.Fatalf("on: %v, enabled %+v", err, f.pushes.enabled)
		}
		if err := f.env.Accounts.Store.SetNotifies(ctx, stored.ID, false); err != nil {
			t.Fatal(err)
		}
		if err := off(protocol.BoolYes); err != nil {
			t.Fatal(err)
		}
		if err := off(protocol.BoolNo); err != nil || len(f.pushes.enabled) != 1 {
			t.Errorf("on with notifications off made a push: %v, %+v", err, f.pushes.enabled)
		}
		if _, err := f.run("accounts.set_off", map[string]string{"account": "nobody", "off": protocol.BoolYes}, nil); failCode(err) != protocol.CodeNotFound {
			t.Errorf("no such account: %v", err)
		}
	}) {
		return
	}
	if !t.Run("the list says what each account's sync stands at and its work now, trusting only the owner's own values", func(t *testing.T) {
		search := board.Start(stored.ID, activity.KindSearch, 0)
		search.Wait(activity.WaitServer)
		board.Start(stored.ID, activity.KindFetchAhead, 7)
		res := mustRun(t, f, "accounts.list")
		var got struct {
			Accounts []struct {
				Sync struct {
					Work []map[string]any `json:"work"`
				} `json:"sync"`
			} `json:"accounts"`
		}
		if err := json.Unmarshal([]byte(payloadJSON(t, res)), &got); err != nil || len(got.Accounts) != 1 {
			t.Fatalf("%v: %v", got, err)
		}
		has := func(want map[string]any) bool {
			return slices.ContainsFunc(got.Accounts[0].Sync.Work, func(w map[string]any) bool {
				for k, v := range want {
					if w[k] != v {
						return false
					}
				}
				return true
			})
		}
		if !has(map[string]any{"kind": "search", "waiting": "server"}) || !has(map[string]any{"kind": "fetch_ahead", "folder": "f7"}) {
			t.Errorf("work %v", got.Accounts[0].Sync.Work)
		}
		var decoded any
		_ = json.Unmarshal([]byte(payloadJSON(t, res)), &decoded)
		spec, _ := f.registry.Lookup("accounts.list")
		var untrusted []string
		var walk func(v any, under bool)
		walk = func(v any, under bool) {
			switch v := v.(type) {
			case string:
				if !under {
					untrusted = append(untrusted, v)
				}
			case []any:
				for _, x := range v {
					walk(x, under)
				}
			case map[string]any:
				for k, x := range v {
					walk(x, under || slices.Contains(spec.Trusted, k))
				}
			}
		}
		walk(decoded, false)
		if len(untrusted) != 0 {
			t.Errorf("not trusted: %q", untrusted)
		}
	}) {
		return
	}
	if !t.Run("a reset asks the owner naming the account, keeps it synced and reports its mail deleted to the end", func(t *testing.T) {
		spec, ok := f.registry.Lookup("accounts.reset")
		if !ok || spec.Class != protocol.ClassAccounts || !spec.Destructive || spec.Confirm == nil {
			t.Fatalf("accounts.reset is %+v", spec.Command)
		}
		if ask := spec.Confirm(commands.Request{Params: map[string]string{"id": a.ID}}); !strings.Contains(string(ask.Report), imapserver.User) {
			t.Errorf("asked %+v, want the account's address", ask)
		}
		sink := &progressSink{}
		res, err := f.run("accounts.reset", map[string]string{"id": a.ID}, sink)
		if err != nil || payload[accountscmd.ResetAnswer](t, res).ID != a.ID {
			t.Fatalf("reset: %v", err)
		}
		if got := f.list(); len(got) != 1 || got[0].ID != a.ID {
			t.Errorf("accounts %+v", got)
		}
		if _, synced := f.env.Coordinator.Syncer(stored.ID); !synced {
			t.Error("the reset account is no longer synced")
		}
		if len(sink.got) == 0 {
			t.Fatal("no progress reported")
		}
		// The coordinator is never started here, so the sync a running one makes after the reset
		// is made by hand.
		f.env.Sync(t)
		wait.Until(t, "the mail the server holds downloaded again", func() bool {
			ids, err := f.env.Accounts.Store.UnreadMessages(context.Background(), f.env.Folder(t, stored.ID, model.FolderInbox).ID, 10)
			return err == nil && len(ids) > 0
		})
		if last := sink.got[len(sink.got)-1]; last.Total == 0 || last.Deleted != last.Total {
			t.Errorf("last progress %+v", last)
		}
		if _, err := f.run("accounts.reset", map[string]string{"id": "nobody"}, nil); failCode(err) != protocol.CodeNotFound {
			t.Errorf("no such account: %v", err)
		}
		resetIDSeeds(func(id string) { checkResetID(t, f, a.ID, id) })
	}) {
		return
	}
	if !t.Run("forgetting removes every secret and is asked of the owner, refused where the store cannot remove them", func(t *testing.T) {
		env := mailtest.New(t)
		env.NoDAV()
		secrets := env.Secrets()
		specs := accountscmd.Forget(accountscmd.Deps{Accounts: env.Accounts, Mail: env.Coordinator, Forget: secrets})
		if len(specs) != 1 || specs[0].Name != "accounts.forget" || specs[0].CLIPath != "daemon forget" {
			t.Fatalf("specs %+v", specs)
		}
		spec := specs[0]
		if spec.Class != protocol.ClassAccounts || !spec.Destructive || spec.Confirm == nil || len(spec.Params) != 0 || spec.Confirm(commands.Request{}).Text == "" {
			t.Fatalf("not asked of the owner: %+v", spec.Command)
		}
		for _, k := range []string{"password/a1", "refresh/a2", "push/x"} {
			if err := secrets.Set(k, model.NewSecret("v")); err != nil {
				t.Fatal(err)
			}
		}
		if res, err := spec.Run(ctx, commands.Request{Params: map[string]string{}}, &owner{}); err != nil || res.Answer == "" || len(secrets.Keys()) != 0 {
			t.Fatalf("forget: %v, left %v", err, secrets.Keys())
		}
		without := accountscmd.Forget(accountscmd.Deps{Accounts: env.Accounts, Mail: env.Coordinator})[0]
		if _, err := without.Run(ctx, commands.Request{Params: map[string]string{}}, &owner{}); failCode(err) != protocol.CodeRefused {
			t.Fatalf("without a store that can: %v", err)
		}
	}) {
		return
	}
	t.Run("a removed account is gone and not brought back, one whose removal was cut off is listed leaving until it is removed again, and a failing server shows in the list", func(t *testing.T) {
		if _, err := f.run("accounts.remove", map[string]string{"id": a.ID}, nil); err != nil {
			t.Fatal(err)
		}
		if got := f.list(); len(got) != 0 {
			t.Errorf("accounts %+v", got)
		}
		if _, synced := f.env.Coordinator.Syncer(stored.ID); synced {
			t.Error("the removed account is still synced")
		}
		if _, err := f.run("accounts.remove", map[string]string{"id": a.ID}, nil); failCode(err) != protocol.CodeNotFound {
			t.Errorf("removing it again: %v", err)
		}
		if _, err := f.run("accounts.set", setting(stored, "name", "Work"), nil); failCode(err) != protocol.CodeNotFound {
			t.Errorf("a change of a removed account: %v", err)
		}
		again := f.added()
		id := model.AccountID(again.ID)
		if err := f.env.Accounts.Store.LeaveAccount(ctx, id); err != nil {
			t.Fatal(err)
		}
		if err := f.env.Coordinator.AccountsChanged(ctx); err != nil {
			t.Fatal(err)
		}
		listed := payload[accountscmd.ListAnswer](t, mustRun(t, f, "accounts.list"))
		if len(listed.Accounts) != 0 || len(listed.Leaving) != 1 || listed.Leaving[0].ID != again.ID || listed.Leaving[0].Address != imapserver.User {
			t.Fatalf("listed %+v", listed)
		}
		if _, synced := f.env.Coordinator.Syncer(id); synced {
			t.Error("the leaving account is still synced")
		}
		if _, err := f.run("accounts.remove", map[string]string{"id": again.ID}, nil); err != nil {
			t.Fatal(err)
		}
		if listed := payload[accountscmd.ListAnswer](t, mustRun(t, f, "accounts.list")); len(listed.Accounts)+len(listed.Leaving) != 0 {
			t.Fatalf("listed %+v after the removal", listed)
		}
		last := f.added()
		f.imap.Stop()
		// An unreachable server is the account's failure from the second sync that cannot reach it.
		f.env.Coordinator.RefreshAll(ctx)
		f.env.Coordinator.RefreshAll(ctx)
		if s := f.list()[0].Sync; last.ID == "" || s.State != "offline" || s.Area != "mail" || !strings.HasPrefix(s.Code, "imap.net") {
			t.Errorf("sync %+v", s)
		}
	})
}

func mustRun(t *testing.T, f *changeFixture, name string) commands.Result {
	t.Helper()
	res, err := f.run(name, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
}
