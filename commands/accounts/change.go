// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	accountservice "github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/activity"
	mailservice "github.com/outwright/outwright-engine/services/mail"
	setupservice "github.com/outwright/outwright-engine/services/setup"
	"github.com/outwright/outwright-engine/services/syncerr"
)

// The default ports of a server given without one, and the security of one given without.
const (
	imapPort        = 993
	smtpPort        = 465
	defaultSecurity = "tls"
)

// Deps is what the account changes work with.
type Deps struct {
	Accounts *accountservice.Service
	Mail     *mailservice.Coordinator
	// DAV is the calendars and contacts beside the mail, nil for none.
	DAV DAVSettings
	// Push is the push to the phone, nil for none.
	Push Push
	// Forget is the daemon's secret store when it can remove every secret (accounts.forget), nil
	// where it cannot.
	Forget SecretsRemover
	// OwnerSign makes, on the owner of a command's sink, what a source told of an account about
	// to be removed signs with; nil gives none.
	OwnerSign func(commands.Owner) setupservice.SignFunc
}

// DAVSettings is what the account commands ask of the calendars and contacts beside the mail:
// davsync.Service in a daemon.
type DAVSettings interface {
	// ConfirmDAV is the owner's yes or no to the CalDAV or CardDAV address found off the domain that
	// the owner was asked about (address), answering the account as kept: another address waiting
	// by then is davsync.ErrOtherAddress, and nothing is kept.
	ConfirmDAV(ctx context.Context, id model.AccountID, calendars, yes bool, address string) (model.Account, error)
	// SideChanged follows an account kept with another CalDAV or CardDAV address: its syncers, and a
	// side left without an address dropping what it held.
	SideChanged(ctx context.Context, a model.Account, calendars bool) error
	// UnsentChanges is how many of the side's changes are not on the server yet.
	UnsentChanges(ctx context.Context, id model.AccountID, calendars bool) (int, error)
}

// Push is what the account commands tell the push to the phone of an account changed:
// push.Service in a daemon.
type Push interface {
	// AccountChanged takes the account as it is now (its name) into its push registration, behind
	// the answer.
	AccountChanged(ctx context.Context, a model.Account)
	// MailboxChanged is the account now signed in to another mailbox (another user name or IMAP
	// host): its push is made again there, behind the answer, and how that ended is told by the push
	// broadcast.
	MailboxChanged(ctx context.Context, a model.Account)
	// Enable makes push for the account; Disable takes it away (the account turned on and off on
	// this device).
	Enable(ctx context.Context, a model.Account) error
	Disable(ctx context.Context, id model.AccountID) error
}

// AddAnswer is accounts.add's answer: the account kept.
type AddAnswer struct {
	Account Account `json:"account"`
}

// RemoveAnswer is accounts.remove's answer: the account removed.
type RemoveAnswer struct {
	ID string `json:"id"`
}

// ResetAnswer is accounts.reset's answer: the account reset.
type ResetAnswer struct {
	ID string `json:"id"`
}

// RemoveProgress is accounts.remove's progress while it deletes the account's mail: the messages
// deleted so far, of all it had.
type RemoveProgress struct {
	Deleted int `json:"deleted"`
	Total   int `json:"total"`
}

// removeEvery is how often at most a removal tells how far it has got, its last step aside.
const removeEvery = 100 * time.Millisecond

// removeReporter tells the client how far a removal has got, at most every removeEvery and when it
// is done; nil when the client hears no progress.
func removeReporter(sink commands.Sink) func(done, total int) {
	r, ok := sink.(commands.Reporter)
	if !ok {
		return nil
	}
	var last time.Time
	return func(done, total int) {
		if done < total && time.Since(last) < removeEvery {
			return
		}
		last = time.Now()
		r.Report(fmt.Sprintf("Deleted %d of %d messages.", done, total), RemoveProgress{Deleted: done, Total: total})
	}
}

// CheckAnswer is accounts.check's answer: whether the servers took the stored credential, and
// when not, why (sign_in_needed or server_failed) and the failure's own code.
type CheckAnswer struct {
	ID     string `json:"id"`
	OK     bool   `json:"ok"`
	Code   string `json:"code,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// The help of the params accounts.add and accounts.set share, which agree so that an agent's one tool
// for both describes them.
const (
	helpUser    = "The user name to sign in with, when it is not the address; blank, the address"
	helpCalDAV  = "Where your calendars are, such as https://dav.example.org/; for an account already added, blank turns off an address that was set"
	helpCardDAV = "Where your contacts are, such as https://dav.example.org/; for an account already added, blank turns off an address that was set"
)

const group = "Accounts"

// confirmTime bounds looking up the account a question names.
const confirmTime = 5 * time.Second

// Change is accounts.add, accounts.remove and accounts.reset (accounts), and accounts.check (read).
func Change(d Deps) []commands.Spec {
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "accounts.add", CLIPath: "accounts add", CLICommon: true, Title: "Add an account", Group: group,
				Summary: "Connect a mail account that already exists (on your own server, Gmail, Microsoft or any other) to Outwright; nothing is created on the server. Its servers, calendars and contacts are found from the address unless you give them; an address that signs in in the browser (such as Outlook.com) is signed in to there.",
				Class:   protocol.ClassAccounts,
				Params: []protocol.Param{
					{Name: "email", Kind: protocol.KindString, Required: true, Positional: 1,
						Help: "The account's address, such as me@example.org"},
					{Name: "password", Kind: protocol.KindString, Secret: true, Help: "Password for the account"},
					{Name: "sender_name", Kind: protocol.KindString, CLIName: "sender-name", Help: "The name your mail goes out under, such as Ann Smith"},
					{Name: "user", Kind: protocol.KindString, CLIName: "username",
						Help: helpUser},
					{Name: "imap", Kind: protocol.KindString,
						Help: "The incoming mail server: host, host:port or host:port/starttls, such as imap.example.org:993"},
					{Name: "smtp", Kind: protocol.KindString,
						Help: "The outgoing mail server: host, host:port or host:port/starttls, such as smtp.example.org:465"},
					{Name: "caldav", Kind: protocol.KindString, CLIName: "calendar-address",
						Help: helpCalDAV},
					{Name: "carddav", Kind: protocol.KindString, CLIName: "contacts-address",
						Help: helpCardDAV},
					{Name: "calendars", Kind: protocol.KindBool, Default: protocol.BoolYes,
						Help: "Bring in the account's calendars too"},
					{Name: "provider", Kind: protocol.KindString, CLIHidden: true,
						Help: "The provider whose servers the account is on, such as gmail, when its domain doesn't say"},
					{Name: "contacts", Kind: protocol.KindBool, Default: protocol.BoolYes,
						Help: "Bring in the account's contacts too"},
					{Name: paramUseJMAP, Kind: protocol.KindBool, Default: protocol.BoolYes, CLIName: "use-jmap",
						Help: "Sync the account's mail over JMAP where its server offers it (yes, the default), or over IMAP (no)"},
				},
				Trusted: accountTrusted,
			},
			Run:     d.add,
			Confirm: confirmAdd,
		},
		{
			Command: protocol.Command{
				Name: "accounts.remove", CLIPath: "accounts remove", Title: "Remove an account", Group: group,
				Summary: "Remove an account. Its mail, calendars and contacts kept here go with it, and its password.",
				Class:   protocol.ClassAccounts, Destructive: true,
				Params:  []protocol.Param{accountParam},
				Trusted: []string{"id"},
			},
			Run:     d.remove,
			Confirm: d.confirmRemove,
		},
		{
			Command: protocol.Command{
				Name: "accounts.reset", CLIPath: "accounts reset", Title: "Reset an account", Group: group,
				Summary: "Reset an account: its mail, calendars and contacts kept here are deleted and downloaded again from the server. The account, its password and its settings stay.",
				Class:   protocol.ClassAccounts, Destructive: true,
				Params:  []protocol.Param{accountParam},
				Trusted: []string{"id"},
			},
			Run:     d.reset,
			Confirm: d.confirmReset,
		},
		{
			Command: protocol.Command{
				Name: "accounts.check", CLIPath: "accounts check", Title: "Check an account", Group: group,
				Summary: "Check that an account's servers still take its password.",
				Class:   protocol.ClassRead, Read: true,
				Params:  []protocol.Param{accountParam},
				Trusted: []string{"id", "code", "detail"},
			},
			Run: d.check,
		},
	}
}

// accountParam is the account a command acts on: its id, or at the command line its address or
// name too.
var accountParam = protocol.Param{Name: "id", Kind: protocol.KindID, Required: true, Positional: 1, Of: protocol.OfAccount, CLIName: "account",
	Help: "The account: its address or name, such as me@example.org"}

// endpoint reads a server as given: host, host:port or host:port/security (tls, starttls, or
// plain-loopback, which only the loopback takes); nil when none is given.
func endpoint(text string, port uint16) (*model.Endpoint, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	e := model.Endpoint{Security: defaultSecurity, Port: port}
	if at, security, ok := strings.Cut(text, "/"); ok {
		text, e.Security = at, security
	}
	e.Host = text
	if i := strings.LastIndexByte(text, ':'); i >= 0 && !strings.Contains(text[i+1:], "]") {
		n, err := strconv.ParseUint(text[i+1:], 10, 16)
		if err != nil || n == 0 {
			return nil, commands.Fail(protocol.CodeResolveFailed, "%q is not a server: write it as host or host:port, such as imap.example.org:993", text)
		}
		e.Host, e.Port = strings.Trim(text[:i], "[]"), uint16(n)
	}
	if e.Host == "" {
		return nil, commands.Fail(protocol.CodeResolveFailed, "a server needs its name, such as imap.example.org")
	}
	if !model.IsServerHost(e.Host) {
		return nil, commands.Fail(protocol.CodeResolveFailed, "a server is a host name or an address, such as imap.example.org")
	}
	return &e, nil
}

func addRequest(params map[string]string) (accountservice.AddRequest, error) {
	r := accountservice.AddRequest{
		Email: strings.TrimSpace(params["email"]), DisplayName: strings.TrimSpace(params["sender_name"]), Password: model.NewSecret(params["password"]),
		User: strings.TrimSpace(params["user"]), CalDAV: params["caldav"], CardDAV: params["carddav"],
		NoCalendars: params["calendars"] == protocol.BoolNo, NoContacts: params["contacts"] == protocol.BoolNo,
		Provider: model.ProviderID(strings.TrimSpace(params["provider"])),
	}
	if v, ok := params[paramUseJMAP]; ok {
		on := v != protocol.BoolNo
		r.UseJMAP = &on
	}
	var err error
	if r.IMAP, err = endpoint(params["imap"], imapPort); err != nil {
		return r, err
	}
	if r.SMTP, err = endpoint(params["smtp"], smtpPort); err != nil {
		return r, err
	}
	return r, nil
}

// confirmAdd is what the owner is asked before an account is added: the address and the
// servers given. Never the password.
func confirmAdd(req commands.Request) protocol.Ask {
	email := req.Params["email"]
	report := map[string]any{"email": email}
	for _, key := range []string{"user", "imap", "smtp", "caldav", "carddav"} {
		if v := req.Params[key]; v != "" {
			report[key] = v
		}
	}
	b, _ := json.Marshal(report)
	return protocol.Ask{Text: fmt.Sprintf("Add the account %s?", strconv.Quote(email)), Report: b}
}

func (d Deps) add(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
	r, err := addRequest(req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	if req.Params["password"] == "" {
		// The owner said yes: the address's provider is looked up now, its domain's mail exchangers
		// too, and one that signs in in the browser signs the address in there.
		if provider := d.Accounts.ProviderFor(ctx, r.Email); d.oauthProvider(provider) {
			return d.signInTo(ctx, sink, func(ctx context.Context) (model.Account, error) {
				return d.Accounts.SignIn(ctx, provider, r.Email)
			})
		}
		return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "this address signs in with a password, and none was given")
	}
	added, err := d.Accounts.AddAccount(ctx, r)
	var consent *accountservice.NeedsConsentError
	if errors.As(err, &consent) {
		// The servers found are elsewhere: the owner says whether the password goes there.
		if err := askConsent(ctx, sink, r.Email, consent.Hosts); err != nil {
			return commands.Result{}, err
		}
		r.ConsentOutsideDomain = true
		added, err = d.Accounts.AddAccount(ctx, r)
	}
	if err != nil {
		return commands.Result{}, addErr(err)
	}
	a := added.Account
	if err := d.Mail.AccountsChanged(ctx); err != nil {
		return commands.Result{}, err
	}
	sync := refusedSync(added.Refused)
	answer := "Added " + a.Email + "."
	if sync.Area != "" {
		answer += fmt.Sprintf(" Its %s server refused when asked with the password (%s): %s will not sync until that is put right.",
			sync.Area, sync.Code, sync.Area)
	}
	return commands.Result{
		Payload: AddAnswer{Account: accountOf(a, sync)},
		Answer:  answer,
	}, nil
}

// askConsent is the owner's second question, for servers discovered outside the address's
// domain: asked as the gate asks, never of the client that submitted the add.
func askConsent(ctx context.Context, sink commands.Sink, email string, hosts []string) error {
	confirmer, ok := sink.(commands.Confirmer)
	if !ok {
		return commands.Fail(protocol.CodeOwnerNeeded, "the servers found are outside the address's domain, and you could not be asked whether to send the password there")
	}
	quoted := make([]string, 0, len(hosts))
	for _, h := range hosts {
		quoted = append(quoted, strconv.Quote(h))
	}
	report, _ := json.Marshal(map[string]any{"email": email, "hosts": hosts})
	return confirmer.Confirm(ctx, protocol.Ask{
		Text:   fmt.Sprintf("The servers found for %s are run by someone else: %s. Send its password there?", strconv.Quote(email), strings.Join(quoted, ", ")),
		Report: report,
	})
}

// addErr is a failed add as its code. Its text is ours: nothing from the request, the password
// least of all.
func addErr(err error) error {
	switch {
	case errors.Is(err, accountservice.ErrNoPassword):
		return commands.Fail(protocol.CodeResolveFailed, "an account needs a password")
	case errors.Is(err, accountservice.ErrBadDAVAddress):
		return commands.Fail(protocol.CodeResolveFailed, "a calendars or contacts address starts with https://")
	case errors.Is(err, accountservice.ErrNoDomain):
		return commands.Fail(protocol.CodeResolveFailed, "the address has no domain")
	case errors.Is(err, model.ErrInvalidAccount):
		return &commands.Failure{Code: protocol.CodeResolveFailed, Msg: "the servers given for the account are not right; check the mail servers", Param: "imap"}
	case errors.Is(err, accountservice.ErrNoSuchPasswordProvider):
		return commands.Fail(protocol.CodeNotInPlan, "this version of Outwright has no such provider")
	case errors.Is(err, accountservice.ErrProviderUnavailable):
		return commands.Fail(protocol.CodeNotInPlan, "this version of Outwright can't add this kind of account")
	}
	var ce *accountservice.CheckError
	if errors.As(err, &ce) {
		return signInFailure(mailservice.SignInError(err), ce.Server)
	}
	return errors.New("the account could not be added; check the address and the servers")
}

// signInFailure is a sign-in that failed: sign_in_needed when the server refused it, else
// server_failed.
func signInFailure(err error, server string) error {
	if mailservice.SignInRefused(err) {
		return commands.Fail(protocol.CodeSignInNeeded, "the %s server did not take the password", server)
	}
	return commands.Fail(protocol.CodeServerFailed, "the %s server could not be reached to sign in", server)
}

// account is the account with the id, or not_found.
func (d Deps) account(ctx context.Context, id string) (model.Account, error) {
	list, err := d.Mail.Accounts(ctx)
	if err != nil {
		return model.Account{}, err
	}
	for _, a := range list {
		if string(a.ID) == id {
			return a, nil
		}
	}
	return model.Account{}, commands.Fail(protocol.CodeNotFound, "you have no such account")
}

func (d Deps) confirmRemove(req commands.Request) protocol.Ask {
	ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
	defer cancel()
	name := req.Params["id"]
	if a, err := d.account(ctx, name); err == nil {
		name = a.Email
	}
	report, _ := json.Marshal(map[string]string{"account": name})
	return protocol.Ask{Text: fmt.Sprintf("Remove the account %s, and its mail kept here?", strconv.Quote(name)), Report: report}
}

func (d Deps) remove(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
	id, email, err := d.removable(ctx, req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	if o, ok := sink.(commands.Owner); ok && d.OwnerSign != nil {
		ctx = setupservice.WithSignFunc(ctx, d.OwnerSign(o))
	}
	// Marked leaving and its secrets gone first, so its sync stops before any of it is deleted; a
	// removal cut off after that is finished by the next, or by the store's upkeep.
	if err := d.Accounts.Leave(ctx, id); err != nil {
		return commands.Result{}, err
	}
	if err := d.Mail.AccountsChanged(ctx); err != nil {
		return commands.Result{}, err
	}
	if err := d.Accounts.FinishRemoval(ctx, id, removeReporter(sink)); err != nil {
		return commands.Result{}, err
	}
	return commands.Result{Payload: RemoveAnswer{ID: string(id)}, Answer: "Removed " + email + "."}, nil
}

// removable is the account a removal names: one of the accounts, or one being removed already.
func (d Deps) removable(ctx context.Context, id string) (model.AccountID, string, error) {
	if a, err := d.account(ctx, id); err == nil {
		return a.ID, a.Email, nil
	}
	leaving, err := d.Mail.Leaving(ctx)
	if err != nil {
		return "", "", err
	}
	for _, l := range leaving {
		if string(l.ID) == id {
			return l.ID, l.Email, nil
		}
	}
	return "", "", commands.Fail(protocol.CodeNotFound, "you have no such account")
}

func (d Deps) confirmReset(req commands.Request) protocol.Ask {
	ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
	defer cancel()
	name := req.Params["id"]
	if a, err := d.account(ctx, name); err == nil {
		name = a.Email
	}
	report, _ := json.Marshal(map[string]string{"account": name})
	return protocol.Ask{Text: fmt.Sprintf("Reset the account %s, and download its mail again?", strconv.Quote(name)), Report: report}
}

// reset drops what is held of the account's mail, calendars and contacts and syncs it again, in
// the account's turn, telling how far the deletion of its mail has got as a removal does.
func (d Deps) reset(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
	a, err := d.account(ctx, req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	err = d.Accounts.Reset(ctx, a.ID, func(ctx context.Context) error {
		return d.Mail.ResetAccount(ctx, a.ID, removeReporter(sink))
	})
	if err != nil {
		return commands.Result{}, err
	}
	return commands.Result{Payload: ResetAnswer{ID: string(a.ID)}, Answer: "Reset " + a.Email + ": its mail is downloaded again."}, nil
}

func (d Deps) check(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	a, err := d.account(ctx, req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	answer := CheckAnswer{ID: string(a.ID), OK: true}
	text := "The servers take the password."
	if err := d.Mail.Check(ctx, a.ID); err != nil {
		answer.OK, answer.Code = false, protocol.CodeServerFailed
		if mailservice.SignInRefused(err) {
			answer.Code = protocol.CodeSignInNeeded
		}
		var se *mailservice.SyncError
		if errors.As(err, &se) {
			answer.Detail = se.Code()
		}
		text = "The servers could not be reached."
		if answer.Code == protocol.CodeSignInNeeded {
			text = "The servers did not take the password."
		}
	}
	return commands.Result{Payload: answer, Answer: text}, nil
}

// refusedSync is the sync state an account just added starts with: the DAV side its server refused
// when asked with the password, as sync would report it, contacts before calendars (as the clients
// show one); none when every side answered or one only did not answer in time.
func refusedSync(refused []accountservice.DAVRefusal) Sync {
	for _, service := range []accountservice.DAVService{accountservice.CardDAV, accountservice.CalDAV} {
		for _, r := range refused {
			// A server that did not answer in time is not reported, as sync reports none either.
			if r.Service != service || syncerr.DAVCode(r.Err) == "cancelled" {
				continue
			}
			area := activity.AreaCalendar
			if service == accountservice.CardDAV {
				area = activity.AreaContacts
			}
			return Sync{Area: string(area), Code: syncerr.DAVCode(r.Err)}
		}
	}
	return Sync{}
}
