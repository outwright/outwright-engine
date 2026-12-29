// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	accountservice "github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/davsync"
)

// Server is one of an account's servers.
type Server struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Security string `json:"security"`
}

// Details is accounts.get's account: what its settings show, never a secret.
type Details struct {
	ID string `json:"id"`
	// Name, DefaultName, SenderName and Initials are as accounts.list gives them.
	Name        string `json:"name"`
	DefaultName string `json:"default_name"`
	SenderName  string `json:"sender_name"`
	Initials    string `json:"initials,omitempty"`
	Address     string `json:"address"`
	Provider    string `json:"provider"`
	Color       int    `json:"color"`
	User        string `json:"user"`
	Auth        string `json:"auth"`
	IMAP        Server `json:"imap"`
	SMTP        Server `json:"smtp"`
	// CalDAV is the address in use, CalDAVWaiting one found off the address's domain waiting for
	// the owner's yes, CalDAVOff whether the calendars are off; the same for CardDAV.
	CalDAV         string `json:"caldav"`
	CalDAVWaiting  string `json:"caldav_waiting"`
	CalDAVOff      bool   `json:"caldav_off"`
	CardDAV        string `json:"carddav"`
	CardDAVWaiting string `json:"carddav_waiting"`
	CardDAVOff     bool   `json:"carddav_off"`
	// MailVia is the protocol the account's mail comes over (imap, jmap or graph), as decided.
	MailVia      string `json:"mail_via"`
	CalendarsVia string `json:"calendars_via"`
	ContactsVia  string `json:"contacts_via"`
	// JMAPOffered is whether the account's server offers JMAP, as it last answered; UseJMAP is the
	// owner's Use JMAP (its mail over JMAP where offered), on until turned off.
	JMAPOffered bool `json:"jmap_offered"`
	UseJMAP     bool `json:"use_jmap"`
	// ServerSignIn is whether the account may sign in on its own server's page: its servers offer
	// it for every side the account uses, or it signs in that way now (accounts.ServerSignIn).
	ServerSignIn bool `json:"server_sign_in"`
}

// DetailsAnswer is accounts.get's answer, and accounts.set's and accounts.dav_confirm's: the account
// as kept.
type DetailsAnswer struct {
	Account Details `json:"account"`
}

// DiscoverAnswer is accounts.discover's answer: the servers found for the address, and whether
// they are a guess (no SRV record named them).
type DiscoverAnswer struct {
	IMAP    Server `json:"imap"`
	SMTP    Server `json:"smtp"`
	Guessed bool   `json:"guessed"`
	// CalDAV and CardDAV are the calendars' and contacts' addresses found (RFC 6764), left out
	// where none was.
	CalDAV  string `json:"caldav,omitempty"`
	CardDAV string `json:"carddav,omitempty"`
	// Outside are the hosts of what was found outside the address's domain, which the owner is
	// asked about before a password goes there.
	Outside []string `json:"outside,omitempty"`
	// Provider is whose the address is: a provider whose servers are known (gmail), else the
	// owner's own server.
	Provider string `json:"provider"`
	// OAuth is whether the owner's own servers offer a sign-in by OAuth this build can use: Add
	// account then signs in in the browser (accounts.signin, provider standard), with no password.
	OAuth bool `json:"oauth,omitempty"`
}

// SoftwareAnswer is accounts.software's answer: what the account's servers say they run.
type SoftwareAnswer struct {
	Mail      Software `json:"mail"`
	Calendars Software `json:"calendars"`
	Contacts  Software `json:"contacts"`
	// Checking is the servers being asked after this answer: a client asks again once they have
	// answered, as this one may be what was learned before.
	Checking bool `json:"checking,omitempty"`
}

// Software is a server's name for itself and its version, as it says them; empty when it says
// nothing.
type Software struct {
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
}

// The kinds of accounts.dav_confirm.
const (
	kindCalendars = "calendars"
	kindContacts  = "contacts"
)

// detailsTrusted are the fields of accounts.get that are ours: the account's names, address, user
// and servers are the owner's, as every account change asks the owner and a server is a host name
// or an address (model.IsServerHost); a DAV address is framed, as a server's lookup may have given
// it.
var detailsTrusted = []string{"id", "name", "default_name", "sender_name", "initials", "address", "user", "host",
	"provider", "color", "auth", "port", "security", "caldav_off", "carddav_off", "calendars_via", "contacts_via"}

// Settings is what an account's settings do: accounts.get (read), accounts.set and
// accounts.dav_confirm (accounts), and Add account's lookup accounts.discover (read, the app's
// alone).
func Settings(d Deps) []commands.Spec {
	id := accountParam
	account := protocol.Param{Name: "account", Kind: protocol.KindID, Required: true, Positional: 1, Of: protocol.OfAccount,
		Help: "The account: its address or name, such as me@example.org"}
	kind := protocol.Param{Name: "kind", Kind: protocol.KindString, Required: true, Choices: []string{kindCalendars, kindContacts},
		Help: "Which to set: calendars or contacts"}
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "accounts.get", CLIPath: "accounts get", Title: "Show an account", Group: group,
				Summary: "Show an account's settings. Its servers, user name, how it signs in, and where its calendars and contacts are.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{id}, Trusted: detailsTrusted,
			},
			Run: d.get,
		},
		{
			Command: protocol.Command{
				Name: "accounts.set", CLIPath: "accounts set", Title: "Change an account's settings", Group: group,
				Summary: "Change an account's settings, all or none: its name, the name its mail goes out under, the initials on its badge, its user name, " +
					"its mail servers, where its calendars and contacts are, and its password. " +
					"A changed user name, server or password is tried against the servers first, and kept only when they take it. " +
					"Give at least one; an empty value clears a name, sender name or initials, makes the user name the address, and turns off a calendars or contacts address that was set.",
				Class: protocol.ClassAccounts,
				Params: []protocol.Param{account,
					{Name: paramName, Kind: protocol.KindString, CLISetting: true,
						Help: "What to call the account, such as Work; blank, it is called after its domain"},
					{Name: paramSender, Kind: protocol.KindString, CLISetting: true, CLIName: "sender-name", Help: "The name your mail goes out under, such as Ann Smith"},
					{Name: paramInitials, Kind: protocol.KindString, CLISetting: true,
						Help: "Up to three letters on the account's badge, such as VK; blank, they come from its name"},
					{Name: paramUser, Kind: protocol.KindString, CLISetting: true, CLIName: "username",
						Help: helpUser},
					{Name: paramIMAP, Kind: protocol.KindString, CLISetting: true,
						Help: "The incoming mail server: host, host:port or host:port/starttls, such as imap.example.org:993"},
					{Name: paramSMTP, Kind: protocol.KindString, CLISetting: true,
						Help: "The outgoing mail server: host, host:port or host:port/starttls, such as smtp.example.org:465"},
					{Name: paramCalDAV, Kind: protocol.KindString, CLISetting: true, CLIName: "calendar-address",
						Help: helpCalDAV},
					{Name: paramCardDAV, Kind: protocol.KindString, CLISetting: true, CLIName: "contacts-address",
						Help: helpCardDAV},
					{Name: paramPassword, Kind: protocol.KindString, Secret: true, CLISetting: true,
						Help: "New password for the account; asked for at the command line, never written there"},
					{Name: paramUseJMAP, Kind: protocol.KindBool, CLISetting: true, CLIName: "use-jmap",
						Help: "Sync the account's mail over JMAP where its server offers it (yes, the default), or over IMAP (no)"}},
				Trusted: detailsTrusted,
			},
			Prepare: d.prepareSet,
			Run:     d.set,
			Confirm: d.confirmSet,
		},
		{
			Command: protocol.Command{
				Name: "accounts.set_off", CLIPath: "accounts off", Title: "Turn an account off on this device", Group: group,
				Summary: "Turn an account off on this device, or on again. Off, its mail, calendars and contacts are not synced or shown here, " +
					"and nothing is removed; your other devices keep it. On again, it is back as it was.",
				Class: protocol.ClassAccounts,
				Params: []protocol.Param{account,
					{Name: "off", Kind: protocol.KindBool, Required: true, Positional: 2,
						Help: "yes to turn the account off on this device, no to turn it on again"}},
				Trusted: detailsTrusted,
			},
			Run: d.setOff,
		},
		{
			Command: protocol.Command{
				Name: "accounts.dav_confirm", Title: "Answer for an address found elsewhere", Group: group,
				Summary: "Say yes or no to the calendars or contacts address found outside the account's domain.",
				Class:   protocol.ClassAccounts,
				Params:  []protocol.Param{account, kind, {Name: "yes", Kind: protocol.KindBool, Required: true}},
				Trusted: detailsTrusted,
			},
			Prepare: d.prepareDAVConfirm,
			Run:     d.davConfirm,
			Confirm: d.confirmDAVConfirm,
		},
		{
			Command: protocol.Command{
				Name: "accounts.discover", Title: "Find an address's servers", Group: group,
				Summary: "Find the mail servers an address's domain names, else the usual names, and its calendars' and contacts' addresses, as Add account's form shows them, " +
					"and whether they offer a sign-in in the browser (OAuth).",
				Class: protocol.ClassRead, Read: true, NotForAgents: true,
				Params:  []protocol.Param{{Name: "email", Kind: protocol.KindString, Required: true}},
				Trusted: []string{"port", "security", "guessed", "oauth"},
			},
			Run: d.discover,
		},
		{
			Command: protocol.Command{
				Name: "accounts.software", Title: "Name an account's servers' software", Group: group,
				Summary: "What an account's mail, calendar and contacts servers say they run, for the usage statistics you allowed.",
				Class:   protocol.ClassRead, Read: true, NotForAgents: true,
				Params: []protocol.Param{account},
			},
			Run: d.software,
		},
	}
}

// software is accounts.software: what the account's servers said they run when last asked (the
// IMAP server's ID, on the account's own connection or a JMAP account's on one of its own before
// sign-in, and the DAV servers' Server header), answered at once; servers never asked, or asked
// over a day ago, are asked in the background for the next read, and the answer says so (checking).
// Nothing is asked unless the app asks, which it does only with the owner's consent to the
// usage statistics.
func (d Deps) software(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	a, err := d.account(ctx, req.Params["account"])
	if err != nil {
		return commands.Result{}, err
	}
	kept := d.Accounts.Software(ctx, a, func(ctx context.Context) (map[string]string, error) {
		return d.Mail.ServerID(ctx, a.ID)
	})
	answer := SoftwareAnswer{Mail: Software{Name: kept.MailName, Version: kept.MailVersion}, Checking: kept.Checking}
	answer.Calendars.Name, answer.Contacts.Name = kept.Calendars, kept.Contacts
	return commands.Result{Payload: answer, Answer: "What " + a.Email + "'s servers say they run."}, nil
}

func server(e model.Endpoint) Server {
	return Server{Host: e.Host, Port: int(e.Port), Security: e.Security}
}

// details is the account's settings with what is known of its server's JMAP and the owner's Use
// JMAP; a store that cannot say leaves them at their defaults.
func (d Deps) details(ctx context.Context, a model.Account) Details {
	out := details(a)
	out.UseJMAP = true
	if d.Accounts != nil {
		out.JMAPOffered, _ = d.Accounts.JMAPOffered(ctx, a.ID)
		out.UseJMAP, _ = d.Accounts.UseJMAP(ctx, a.ID)
		out.ServerSignIn, _ = d.Accounts.ServerSignIn(ctx, a)
	}
	return out
}

func details(a model.Account) Details {
	return Details{ID: string(a.ID), Name: a.Name(), DefaultName: model.DefaultAccountName(a.Email), SenderName: a.DisplayName, Initials: a.Initials, Address: a.Email, Provider: string(a.Provider), Color: a.ColorIndex,
		User: a.User, Auth: string(a.Auth), IMAP: server(a.IMAP), SMTP: server(a.SMTP),
		CalDAV: a.CalDAV, CalDAVWaiting: a.CalDAVUnconfirmed, CalDAVOff: a.CalDAVOff,
		CardDAV: a.CardDAV, CardDAVWaiting: a.CardDAVUnconfirmed, CardDAVOff: a.CardDAVOff,
		MailVia: string(a.MailVia), CalendarsVia: string(a.CalendarVia), ContactsVia: string(a.ContactsVia)}
}

// row is the account as accounts.list gives it.
func (d Deps) row(ctx context.Context, a model.Account) (Account, error) {
	sync, err := syncOf(ctx, d.Mail, a.ID)
	if err != nil {
		return Account{}, err
	}
	return accountOf(a, sync), nil
}

func (d Deps) get(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	a, err := d.account(ctx, req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	return commands.Result{Payload: DetailsAnswer{Account: d.details(ctx, a)}, Answer: "The account " + a.Email + "."}, nil
}

// named is the account's address for a question, else the id as given.
func (d Deps) named(id string) string {
	ctx, cancel := context.WithTimeout(context.Background(), confirmTime)
	defer cancel()
	if a, err := d.account(ctx, id); err == nil {
		return a.Email
	}
	return id
}

// davAnswer is an accounts.dav_confirm as read: the account, the side, and the address waiting
// that the owner is asked about.
type davAnswer struct {
	account   model.Account
	calendars bool
	yes       bool
	address   string
}

// readDAVConfirm is the answer the params give, for the account as it is.
func (d Deps) readDAVConfirm(ctx context.Context, params map[string]string) (davAnswer, error) {
	a, err := d.account(ctx, params["account"])
	if err != nil {
		return davAnswer{}, err
	}
	if d.DAV == nil {
		return davAnswer{}, commands.Fail(protocol.CodeNotInPlan, "this version of Outwright keeps no calendars or contacts")
	}
	r := davAnswer{account: a, calendars: params["kind"] == kindCalendars, yes: params["yes"] == protocol.BoolYes}
	r.address = a.CardDAVUnconfirmed
	if r.calendars {
		r.address = a.CalDAVUnconfirmed
	}
	return r, nil
}

func (d Deps) prepareDAVConfirm(ctx context.Context, req commands.Request) (any, error) {
	return d.readDAVConfirm(ctx, req.Params)
}

// confirmDAVConfirm asks about the address waiting, by its host: the answer is kept for that one only.
func (d Deps) confirmDAVConfirm(req commands.Request) protocol.Ask {
	r, _ := req.Prepared.(davAnswer)
	host := ""
	if u, err := url.Parse(r.address); err == nil {
		host = u.Hostname()
	}
	report, _ := json.Marshal(map[string]any{"account": r.account.Email, "kind": sideName(r.calendars), "yes": r.yes, "host": host})
	text := fmt.Sprintf("Take the %s of the account %s from the server %s, which is run by someone else and is sent its password?",
		sideName(r.calendars), strconv.Quote(r.account.Email), strconv.Quote(host))
	if !r.yes {
		text = fmt.Sprintf("Not take the %s of the account %s from the server %s?", sideName(r.calendars), strconv.Quote(r.account.Email), strconv.Quote(host))
	}
	return protocol.Ask{Text: text, Report: report}
}

func (d Deps) davConfirm(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	r, err := d.readDAVConfirm(ctx, req.Params)
	if err != nil {
		return commands.Result{}, err
	}
	asked, _ := req.Prepared.(davAnswer)
	if asked.address != "" {
		// What the owner was asked about, not whatever waits by now.
		r.address = asked.address
	}
	kept, err := d.DAV.ConfirmDAV(ctx, r.account.ID, r.calendars, r.yes, r.address)
	switch {
	case errors.Is(err, davsync.ErrOtherAddress):
		return commands.Result{}, commands.Fail(CodeChangedMeanwhile, "another address is waiting by now; nothing was kept, so ask again")
	case errors.Is(err, accountservice.ErrNoSuchAccount):
		return commands.Result{}, commands.Fail(protocol.CodeNotFound, "you have no such account")
	case err != nil:
		return commands.Result{Log: []any{"cause", err.Error()}}, errors.New("the answer could not be kept")
	}
	text := "The account's " + sideName(r.calendars) + " now come from the address found."
	if !r.yes {
		text = "The address found is not used for the account's " + sideName(r.calendars) + "."
	}
	var log []any
	if err := d.Mail.AccountsChanged(ctx); err != nil {
		log = []any{"syncers", err.Error()}
	}
	return commands.Result{Payload: DetailsAnswer{Account: d.details(ctx, kept)}, Answer: text, Log: log}, nil
}

func (d Deps) discover(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if d.Accounts.DoH == nil {
		return commands.Result{}, commands.Fail(protocol.CodeNotInPlan, "this version of Outwright looks no servers up")
	}
	email := strings.TrimSpace(req.Params["email"])
	found, provider, err := d.Accounts.DiscoverFor(ctx, email)
	switch {
	case errors.Is(err, accountservice.ErrNoDomain):
		return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "the address has no domain")
	case err != nil:
		return commands.Result{}, err
	}
	if preset, ok := d.Accounts.Preset(provider, email); ok {
		answer := DiscoverAnswer{IMAP: server(preset.IMAP), SMTP: server(preset.SMTP), CalDAV: preset.CalDAV,
			CardDAV: preset.CardDAV, Provider: string(provider)}
		return commands.Result{Payload: answer, Answer: "The address's provider has its servers."}, nil
	}
	text := "Found the servers the domain names."
	if found.Guessed {
		text = "No server is named for the domain: these are a guess."
	}
	answer := DiscoverAnswer{IMAP: server(found.IMAP), SMTP: server(found.SMTP), Guessed: found.Guessed,
		Outside: accountservice.OutsideHosts(email, found.IMAP, found.SMTP), Provider: string(provider)}
	calDAV, cardDAV := d.Accounts.FoundDAV(ctx, email, found.IMAP, found.SMTP)
	answer.CalDAV, answer.CardDAV = calDAV.URL, cardDAV.URL
	for _, f := range []accountservice.DAVFound{calDAV, cardDAV} {
		if u, err := url.Parse(f.URL); f.OffDomain && err == nil && u.Hostname() != "" {
			if host := strings.ToLower(u.Hostname()); !slices.Contains(answer.Outside, host) {
				answer.Outside = append(answer.Outside, host)
			}
		}
	}
	// Read with no credential from the hosts found; held for the sign-in Connect starts.
	if _, ok := d.Accounts.OwnOAuth(ctx, email, found, calDAV.URL, cardDAV.URL); ok {
		answer.OAuth = true
		text += " They offer a sign-in in the browser."
	}
	return commands.Result{Payload: answer, Answer: text}, nil
}
