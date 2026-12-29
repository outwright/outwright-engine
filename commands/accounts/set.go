// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	accountservice "github.com/outwright/outwright-engine/services/accounts"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// CodeChangedMeanwhile is an accounts.set whose servers or user name were changed by something else
// while it ran: nothing was kept, and the same call made again is tried against what is there now.
const CodeChangedMeanwhile = "changed_meanwhile"

// The params of accounts.set, one for each setting. The command line writes them as a setting word
// and its value (accounts set <account> <setting> <value>), each by its CLIName.
const (
	paramName     = "name"
	paramSender   = "sender_name"
	paramInitials = "initials"
	paramUser     = "user"
	paramIMAP     = "imap"
	paramSMTP     = "smtp"
	paramCalDAV   = "caldav"
	paramCardDAV  = "carddav"
	paramPassword = "password"
	paramUseJMAP  = "use_jmap"
)

// settingParams are the settings that take a value, in the order a question names them: where the
// password goes first, so that no long user name or name pushes it out of a system alert.
var settingParams = []string{paramIMAP, paramSMTP, paramCalDAV, paramCardDAV, paramUser, paramName, paramSender, paramInitials}

// The longest values the settings take: names and the user name in characters, a calendars or
// contacts address in bytes.
const (
	maxName    = 100
	maxUser    = 256
	maxAddress = 2048
)

// edit is what an accounts.set changes: the account it is for as read, the edit, each setting given
// as trimmed (an empty one clears it), and the unsent changes a blanked address loses.
type edit struct {
	account model.Account
	edit    accountservice.Edit
	values  map[string]string
	// unsent is the changes not on the server yet that a blanked calendars or contacts address
	// loses, by its param; a side not counted loses none.
	unsent map[string]int
}

// MustAsk is true when the edit loses unsent changes: the owner is asked even where the gate would
// not ask (an owner's app, a standing yes), and an owner's app is answered with the question.
func (e edit) MustAsk() bool { return len(e.unsent) > 0 }

// editOf is the edit the params ask for, the account aside: invalid_input for none, or for a value no
// account may have. Nothing is looked up, so it refuses before the owner is asked.
func editOf(params map[string]string) (edit, error) {
	c := edit{values: map[string]string{}, unsent: map[string]int{}}
	for _, p := range settingParams {
		if v, ok := params[p]; ok {
			c.values[p] = strings.TrimSpace(v)
		}
	}
	password, hasPassword := params[paramPassword]
	if v, ok := params[paramUseJMAP]; ok {
		if v != protocol.BoolYes && v != protocol.BoolNo {
			return c, commands.Fail(protocol.CodeInvalidInput, "%s is yes or no", paramUseJMAP)
		}
		on := v == protocol.BoolYes
		c.edit.UseJMAP = &on
	}
	switch {
	case !hasPassword && len(c.values) == 0 && c.edit.UseJMAP == nil:
		return c, commands.Fail(protocol.CodeInvalidInput, "say what to change: %s, %s or %s", strings.Join(settingParams, ", "),
			paramUseJMAP, paramPassword)
	case hasPassword && strings.TrimSpace(password) == "":
		return c, commands.Fail(protocol.CodeInvalidInput, "an account needs a password")
	case hasPassword:
		secret := model.NewSecret(password)
		c.edit.Password = &secret
	}
	for _, p := range []string{paramName, paramSender, paramUser} {
		limit := maxName
		if p == paramUser {
			limit = maxUser
		}
		if v, ok := c.values[p]; ok && utf8.RuneCountInString(v) > limit {
			return c, commands.Fail(protocol.CodeInvalidInput, "%s is at most %d characters", p, limit)
		}
	}
	text := func(p string) *string {
		if v, ok := c.values[p]; ok {
			return &v
		}
		return nil
	}
	c.edit.Label, c.edit.DisplayName, c.edit.User = text(paramName), text(paramSender), text(paramUser)
	if v := text(paramInitials); v != nil {
		if _, err := model.CleanInitials(*v); err != nil {
			return c, commands.Fail(protocol.CodeInvalidInput, "initials are at most %d letters, without spaces", model.MaxInitials)
		}
		c.edit.Initials = v
	}
	var err error
	if c.edit.IMAP, err = givenServer(c.values, paramIMAP); err != nil {
		return c, err
	}
	if c.edit.SMTP, err = givenServer(c.values, paramSMTP); err != nil {
		return c, err
	}
	for _, p := range []string{paramCalDAV, paramCardDAV} {
		v := text(p)
		if v == nil {
			continue
		}
		if len(*v) > maxAddress {
			return c, commands.Fail(protocol.CodeInvalidInput, "a calendars or contacts address is at most %d characters", maxAddress)
		}
		if _, err := accountservice.GivenDAV(*v); err != nil {
			return c, commands.Fail(protocol.CodeInvalidInput,
				"a calendars or contacts address starts with https:// (http:// only for this computer), with no user name or password in it")
		}
		if p == paramCalDAV {
			c.edit.CalDAV = v
		} else {
			c.edit.CardDAV = v
		}
	}
	return c, nil
}

// givenServer is the mail server the param gives, the param's default port where none is given; nil
// where it is not given.
func givenServer(values map[string]string, param string) (*model.Endpoint, error) {
	v, ok := values[param]
	if !ok {
		return nil, nil
	}
	port := uint16(imapPort)
	if param == paramSMTP {
		port = smtpPort
	}
	e, err := endpoint(v, port)
	if err == nil && e == nil {
		err = commands.Fail(protocol.CodeInvalidInput, "a server needs its name, such as imap.example.org")
	}
	if err != nil {
		return nil, asInvalid(err)
	}
	if _, ok := accountservice.Endpoint(*e); !ok {
		return nil, commands.Fail(protocol.CodeInvalidInput, "a server's security is tls or starttls (plain-loopback for a server on this computer)")
	}
	if !model.IsServerHost(e.Host) {
		return nil, commands.Fail(protocol.CodeInvalidInput, "a server is a host name or an address, such as imap.example.org")
	}
	return e, nil
}

// asInvalid is a failure said again as invalid_input, its text kept.
func asInvalid(err error) error {
	var fail *commands.Failure
	if errors.As(err, &fail) {
		return commands.Fail(protocol.CodeInvalidInput, "%s", fail.Msg)
	}
	return err
}

// parse is the edit the params ask for, and the account it is for: refused before the owner is
// asked when the engine would refuse it, the unsent changes a blanked address loses counted.
func (d Deps) parse(ctx context.Context, params map[string]string) (edit, error) {
	c, err := editOf(params)
	if err != nil {
		return c, err
	}
	if c.account, err = d.account(ctx, params["account"]); err != nil {
		return c, err
	}
	switch err := accountservice.CheckEdit(c.account, c.edit); {
	case errors.Is(err, accountservice.ErrSignsInInBrowser):
		return c, &commands.Failure{Code: protocol.CodeResolveFailed,
			Msg: "this account signs in in the browser and has no password; sign in to it again instead", Use: "accounts.signin"}
	case err != nil:
		return c, commands.Fail(protocol.CodeInvalidInput,
			"this account signs in in the browser, and its servers, user name, calendars and contacts are its provider's")
	}
	for _, p := range []string{paramCalDAV, paramCardDAV} {
		v, ok := c.values[p]
		if !ok {
			continue
		}
		if d.DAV == nil {
			return c, commands.Fail(protocol.CodeNotInPlan, "this version of Outwright keeps no calendars or contacts")
		}
		if v != "" || !accountservice.HadDAVAddress(c.account, p == paramCalDAV) {
			continue
		}
		n, err := d.DAV.UnsentChanges(ctx, c.account.ID, p == paramCalDAV)
		if err != nil {
			return c, err
		}
		if n > 0 {
			c.unsent[p] = n
		}
	}
	return c, nil
}

// prepareSet refuses a change before the owner is asked about it.
func (d Deps) prepareSet(ctx context.Context, req commands.Request) (any, error) {
	return d.parse(ctx, req.Params)
}

// confirmSet is the one question for the whole change: the account and each setting, where its
// password goes first; never the password.
func (d Deps) confirmSet(req commands.Request) protocol.Ask {
	c, _ := req.Prepared.(edit)
	q := question{account: c.account, report: map[string]any{"account": c.account.Email}}
	if c.edit.Password != nil {
		q.says = append(q.says, "change its password")
	}
	for _, p := range settingParams {
		v, ok := c.values[p]
		if !ok {
			continue
		}
		q.report[p] = v
		switch p {
		case paramName:
			q.say(v, "call it "+strconv.Quote(v), "call it after its domain")
		case paramSender:
			q.say(v, "send its mail as "+strconv.Quote(v), "send its mail under no name")
		case paramInitials:
			q.say(v, "put "+strconv.Quote(v)+" on its badge", "take its badge's initials from its name")
		case paramUser:
			q.say(v, "sign in with the user name "+strconv.Quote(v), "sign in with its address as the user name")
		case paramIMAP:
			q.server("incoming", c.edit.IMAP, c.account.IMAP)
		case paramSMTP:
			q.server("outgoing", c.edit.SMTP, c.account.SMTP)
		case paramCalDAV, paramCardDAV:
			q.dav(p == paramCalDAV, v, c.unsent[p])
		}
	}
	if on := c.edit.UseJMAP; on != nil {
		q.report[paramUseJMAP] = *on
		if *on {
			q.says = append(q.says, "sync its mail over JMAP where its server offers it")
		} else {
			q.says = append(q.says, "sync its mail over IMAP")
		}
	}
	if len(q.elsewhere) > 0 {
		q.report["elsewhere"] = strings.Join(q.elsewhere, ", ")
	}
	if len(q.unencrypted) > 0 {
		q.report["unencrypted"] = strings.Join(q.unencrypted, ", ")
	}
	b, _ := json.Marshal(q.report)
	return protocol.Ask{Text: fmt.Sprintf("Change the account %s: %s?", strconv.Quote(c.account.Email), strings.Join(q.says, "; ")), Report: b}
}

// question is an accounts.set's question as it is made: what it says, its report, and the hosts the
// password newly goes to outside the address's domain or unencrypted.
type question struct {
	account                model.Account
	says                   []string
	report                 map[string]any
	elsewhere, unencrypted []string
}

// say says set of a setting given, else blank for one cleared.
func (q *question) say(v, set, blank string) {
	if v == "" {
		set = blank
	}
	q.says = append(q.says, set)
}

// server says a mail server given: its host, with its port and security when they change, and who
// gets the password.
func (q *question) server(kind string, e *model.Endpoint, was model.Endpoint) {
	if e == nil {
		return
	}
	at := strconv.Quote(e.Host)
	if e.Port != was.Port || e.Security != was.Security || !strings.EqualFold(e.Host, was.Host) {
		at += fmt.Sprintf(" (port %d, %s)", e.Port, securityWord(e.Security))
	}
	q.says = append(q.says, fmt.Sprintf("use %s as its %s mail server", at, kind)+
		q.sentTo(e.Host, was.Host, e.Security == plainLoopback, was.Security == plainLoopback))
}

// dav says a calendars or contacts address given: the server it is on and who gets the password, or
// for a blank one what goes, with the unsent changes it loses.
func (q *question) dav(calendars bool, v string, unsent int) {
	side := sideName(calendars)
	if v == "" {
		text := fmt.Sprintf("look for its %s again", side)
		if accountservice.HadDAVAddress(q.account, calendars) {
			text = fmt.Sprintf("turn off its %s", side)
		}
		if unsent > 0 {
			text += fmt.Sprintf(", losing %d %s changes not on the server yet", unsent, changeKind(calendars))
			if calendars {
				q.report["unsent_calendars"] = unsent
			} else {
				q.report["unsent_contacts"] = unsent
			}
		}
		q.says = append(q.says, text)
		return
	}
	u, err := url.Parse(v)
	if err != nil {
		return
	}
	wasHost := ""
	if old, err := url.Parse(davAddress(q.account, calendars)); err == nil {
		wasHost = old.Hostname()
	}
	q.says = append(q.says, fmt.Sprintf("take its %s from the server %s", side, strconv.Quote(u.Hostname()))+
		q.sentTo(u.Hostname(), wasHost, u.Scheme == "http", strings.HasPrefix(davAddress(q.account, calendars), "http:")))
}

// sentTo is what a question adds of where the password now goes: a new host outside the address's
// domain (this computer aside), and unencrypted where it was not, or to a new host.
func (q *question) sentTo(host, was string, plain, wasPlain bool) string {
	moved := !strings.EqualFold(host, was)
	var notes []string
	if moved && !loopback(host) && len(accountservice.OutsideHosts(q.account.Email, model.Endpoint{Host: host})) > 0 {
		notes = append(notes, "which is run by someone else and is sent its password")
		q.elsewhere = append(q.elsewhere, host)
	}
	if plain && (moved || !wasPlain) {
		notes = append(notes, "which is sent it unencrypted")
		q.unencrypted = append(q.unencrypted, host)
	}
	if len(notes) == 0 {
		return ""
	}
	return ", " + strings.Join(notes, ", ")
}

// plainLoopback is the security of a server on this computer that speaks without encryption.
const plainLoopback = "plain-loopback"

// loopback is whether host is this computer's.
func loopback(host string) bool { return accountservice.IsLoopback(host) }

// securityWord is a server's security as a question says it.
func securityWord(security string) string {
	switch security {
	case "starttls":
		return "STARTTLS"
	case plainLoopback:
		return "unencrypted"
	}
	return "TLS"
}

// sideName is "calendars" or "contacts", as a question and an answer say them.
func sideName(calendars bool) string {
	if calendars {
		return kindCalendars
	}
	return kindContacts
}

// changeKind is what a side's unsent changes are of, as a question says it.
func changeKind(calendars bool) string {
	if calendars {
		return "event"
	}
	return "contact"
}

// davAddress is the side's address in use, else the one waiting.
func davAddress(a model.Account, calendars bool) string {
	if calendars {
		return cmpOr(a.CalDAV, a.CalDAVUnconfirmed)
	}
	return cmpOr(a.CardDAV, a.CardDAVUnconfirmed)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (d Deps) set(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	c, err := d.parse(ctx, req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	kept, err := d.Accounts.Change(ctx, c.account.ID, c.edit)
	if err != nil {
		return commands.Result{Log: []any{"cause", err.Error()}}, updateErr(err)
	}
	// The change is kept: what follows it is the engine's own work, and a failure of it is logged,
	// never answered as if nothing was kept. A side whose data could not be dropped is dropped by the
	// next refresh (davsync.RefreshParts).
	var log []any
	note := func(what string, err error) {
		if err != nil {
			log = append(log, what, err.Error())
		}
	}
	for _, p := range []string{paramCalDAV, paramCardDAV} {
		if _, ok := c.values[p]; ok {
			note("drop_"+sideName(p == paramCalDAV), d.DAV.SideChanged(ctx, kept.Account, p == paramCalDAV))
		}
	}
	if d.Push != nil {
		if model.SameMailbox(kept.Was, kept.Account) {
			d.Push.AccountChanged(ctx, kept.Account)
		} else {
			d.Push.MailboxChanged(ctx, kept.Account)
		}
	}
	note("syncers", d.Mail.AccountsChanged(ctx))
	return commands.Result{Payload: DetailsAnswer{Account: d.details(ctx, kept.Account)}, Answer: "Changed " + kept.Account.Email + ".", Log: log}, nil
}

// updateErr is a failed change of the account as its code. Its text is ours: nothing from the
// request.
func updateErr(err error) error {
	var ce *accountservice.CheckError
	var pe *accountservice.PasswordRefusedError
	switch {
	case errors.As(err, &ce):
		return signInFailure(mailservice.SignInError(err), ce.Server)
	case errors.As(err, &pe) && errors.Is(err, accountservice.ErrServerUnreachable):
		return commands.Fail(protocol.CodeServerFailed, "the %s server could not be reached to sign in", pe.Server)
	case errors.As(err, &pe):
		return commands.Fail(protocol.CodeSignInNeeded, "the %s server did not take the password", pe.Server)
	case errors.Is(err, accountservice.ErrChangedMeanwhile):
		return commands.Fail(CodeChangedMeanwhile, "the account's servers or user name were changed by something else meanwhile; nothing was kept, so try again")
	case errors.Is(err, accountservice.ErrNoSuchAccount):
		return commands.Fail(protocol.CodeNotFound, "you have no such account")
	case errors.Is(err, accountservice.ErrBlankPassword):
		return commands.Fail(protocol.CodeInvalidInput, "an account needs a password")
	case errors.Is(err, accountservice.ErrNoPassword), errors.Is(err, accountservice.ErrNeedsSignIn):
		return commands.Fail(protocol.CodeSignInNeeded, "the account has no password to try the change with; set its password first")
	case errors.Is(err, model.ErrInvalidAccount):
		return commands.Fail(protocol.CodeInvalidInput, "the account would not be right with that; check the values given")
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	return errors.New("the account could not be changed")
}
