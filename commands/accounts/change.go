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
	mailservice "github.com/outwright/outwright-engine/services/mail"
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
	// AccountChanged takes the account as it is now (its name) into its push registration.
	AccountChanged(ctx context.Context, a model.Account)
	// MailboxChanged is the account now signed in to another mailbox (another user name or IMAP
	// host): its push is made again there.
	MailboxChanged(ctx context.Context, a model.Account) error
}

// AddAnswer is accounts.add's answer: the account kept.
type AddAnswer struct {
	Account Account `json:"account"`
}

// RemoveAnswer is accounts.remove's answer: the account removed.
type RemoveAnswer struct {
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

// Change is accounts.add and accounts.remove (accounts), and accounts.check (read).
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
			return d.signInTo(ctx, sink, provider, r.Email)
		}
		return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "this address signs in with a password, and none was given")
	}
	a, err := d.Accounts.Add(ctx, r)
	var consent *accountservice.NeedsConsentError
	if errors.As(err, &consent) {
		// The servers found are elsewhere: the owner says whether the password goes there.
		if err := askConsent(ctx, sink, r.Email, consent.Hosts); err != nil {
			return commands.Result{}, err
		}
		r.ConsentOutsideDomain = true
		a, err = d.Accounts.Add(ctx, r)
	}
	if err != nil {
		return commands.Result{}, addErr(err)
	}
	if err := d.Mail.AccountsChanged(ctx); err != nil {
		return commands.Result{}, err
	}
	return commands.Result{
		Payload: AddAnswer{Account: accountOf(a, Sync{})},
		Answer:  "Added " + a.Email + ".",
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
