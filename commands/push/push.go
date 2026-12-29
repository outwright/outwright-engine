// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package push is the phone's push commands: its status per account, the APNs token, switching
// push on and off, the renewals, an addressed method's address and a push received. Every one is the app's own:
// never offered to an agent, and refused on any connection but the owner's own.
package push

import (
	"context"
	"encoding/base64"
	"net/url"
	"strconv"
	"time"

	"github.com/outwright/outwright-engine/commands"
	mailcmd "github.com/outwright/outwright-engine/commands/mail"
	"github.com/outwright/outwright-engine/commands/transfer"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	pushsvc "github.com/outwright/outwright-engine/services/push"
)

const group = "Push"

// maxToken is the longest APNs token taken (they are 32 bytes).
const maxToken = 256

const (
	// maxPayload is the longest push payload taken; the relay's are under 200 bytes.
	maxPayload = 4 * 1024
	// standardBudget is a push's time when the extension names none: iOS gives it about 30 s in all.
	standardBudget = 20 * time.Second
	// maxBudget is the most time a push is given.
	maxBudget = time.Minute
)

// Service is the push service the commands work on (services/push.Service).
type Service interface {
	IsEnabled(ctx context.Context, account model.AccountID) bool
	SetupGuide(ctx context.Context, a model.Account) *url.URL
	Address(ctx context.Context, account model.AccountID) *url.URL
	IsAddressActive(ctx context.Context, account model.AccountID) bool
	AddressDropped(ctx context.Context, account model.AccountID) bool
	CoversFolders(ctx context.Context, account model.AccountID) bool
	SetDeviceToken(ctx context.Context, token []byte)
	SetIncluded(ctx context.Context, included bool) (changed bool, err error)
	Enable(ctx context.Context, a model.Account) error
	Disable(ctx context.Context, account model.AccountID) error
	Want(ctx context.Context, a model.Account, on bool)
	RenewAll(ctx context.Context) pushsvc.Renewed
	IssueAddress(ctx context.Context, a model.Account, joining *url.URL) (*url.URL, error)
	RemoveAddress(ctx context.Context, account model.AccountID) error
	Received(ctx context.Context, payload []byte, budget time.Duration) pushsvc.Received
	Shown(ctx context.Context, payload []byte, why pushsvc.Why, shown pushsvc.Shown)
	ImportRegistry(ctx context.Context, h pushsvc.Handed, held []model.Account) (pushsvc.Imported, error)
}

// Accounts is where the accounts are read (the store).
type Accounts interface {
	Accounts(ctx context.Context) ([]model.Account, error)
	Account(ctx context.Context, id model.AccountID) (model.Account, error)
}

// Deps is what the push commands work on. Push nil: this build offers no push. Transfers holds
// an upload between its pieces (nil: none taken, only data).
type Deps struct {
	Push      Service
	Accounts  Accounts
	Transfers *transfer.Transfers
	// Budgets are the times push.received gives the service; zero is today's.
	Budgets Budgets
}

// Budgets are a push's time when the extension names none (Standard, 20 s) and the most it is
// given (Max, a minute).
type Budgets struct{ Standard, Max time.Duration }

// RenewAnswer is push.renew's payload.
type RenewAnswer struct {
	// Deferred is whether something could not be checked or restored for a passing reason (no token
	// from APNs yet, the relay or the mail server not answering): the app asks again soon.
	Deferred bool `json:"deferred"`
	// RetryAt is when an account waiting after a passing failure may be tried again (RFC 3339), left
	// out when none waits: the app renews again from then on.
	RetryAt string `json:"retry_at,omitempty"`
}

// StatusAnswer is push.status' payload, from what this device holds: no account's server is asked
// (push.enable asks whether one offers push).
type StatusAnswer struct {
	// Offered is whether this build offers push at all.
	Offered  bool            `json:"offered"`
	Accounts []AccountStatus `json:"accounts"`
}

// AccountStatus is one account's push.
type AccountStatus struct {
	Account string `json:"account"`
	Enabled bool   `json:"enabled"`
	// Guide is where the account's server side is set up, after a switch on found it is not.
	Guide          string `json:"guide"`
	Address        string `json:"address"`
	AddressActive  bool   `json:"address_active"`
	AddressDropped bool   `json:"address_dropped"`
	// Folders is whether push wakes the phone for the alerting folders too, not the Inbox alone.
	Folders bool `json:"folders"`
}

// SwitchAnswer is push.enable's and push.disable's payload.
type SwitchAnswer struct {
	Account string `json:"account"`
	Enabled bool   `json:"enabled"`
}

// AddressAnswer is push.address' payload.
type AddressAnswer struct {
	Address string `json:"address"`
}

// ReceivedAnswer is push.received's payload: the account the push is for, whether its
// subscription is known, why it came to what it did (the journal's why) and the new mail to
// notify about, as mail.new_notices answers it.
type ReceivedAnswer struct {
	Account string           `json:"account"`
	Known   bool             `json:"known"`
	Why     string           `json:"why"`
	Notices []mailcmd.Notice `json:"notices"`
}

// Commands is the push commands on d.
func Commands(d Deps) []commands.Spec {
	if d.Budgets.Standard <= 0 {
		d.Budgets.Standard = standardBudget
	}
	if d.Budgets.Max <= 0 {
		d.Budgets.Max = maxBudget
	}
	account := protocol.Param{Name: "account", Kind: protocol.KindID, Required: true}
	// wait no: the owner's wish is answered at once and its result comes by the push broadcast.
	waiting := protocol.Param{Name: "wait", Kind: protocol.KindBool, Default: protocol.BoolYes, CLIHidden: true}
	spec := func(name, title, summary string, class protocol.Class, run commands.Handler, params ...protocol.Param) commands.Spec {
		return commands.Spec{
			Command: protocol.Command{Name: name, Title: title, Group: group, Summary: summary, Class: class,
				Read: class == protocol.ClassRead, NotForAgents: true, Params: params},
			Run: owned(run),
		}
	}
	return []commands.Spec{
		spec("push.status", "Push status", "Whether push is offered, and each account's push.", protocol.ClassRead, d.status,
			protocol.Param{Name: "account", Kind: protocol.KindID}),
		spec("push.token", "Push device token", "The device's APNs token, from every launch.", protocol.ClassChange, d.token,
			protocol.Param{Name: "token", Kind: protocol.KindString, Required: true}),
		spec("push.included", "Push included", "Whether push is included for the owner, as the app's offering has it.",
			protocol.ClassChange, d.included, protocol.Param{Name: "included", Kind: protocol.KindBool, Required: true}),
		spec("push.enable", "Switch push on", "Switch push on for an account.", protocol.ClassChange, d.enable, account, waiting),
		spec("push.disable", "Switch push off", "Switch push off for an account.", protocol.ClassChange, d.disable, account, waiting),
		spec("push.renew", "Renew push", "Check push with the relay and move every subscription on.", protocol.ClassChange, d.renew),
		spec("push.address", "Push address", "Hand out an account's push address, or join one a sender posts to.",
			protocol.ClassChange, d.address, account, protocol.Param{Name: "join", Kind: protocol.KindString}),
		spec("push.address_remove", "Remove push address", "End an account's push address.", protocol.ClassChange,
			d.addressRemove, account),
		spec("push.received", "Push received", "Fetch the pushed account's new mail, for the notification extension.",
			protocol.ClassChange, d.received, protocol.Param{Name: "payload", Kind: protocol.KindString, Required: true},
			protocol.Param{Name: "budget_ms", Kind: protocol.KindInt, Default: strconv.Itoa(int(d.Budgets.Standard / time.Millisecond))}),
		spec("push.shown", "Push shown", "Note what the notification extension showed for a push, and why, in the journal.",
			protocol.ClassChange, d.shown, protocol.Param{Name: "payload", Kind: protocol.KindString, Required: true},
			protocol.Param{Name: "why", Kind: protocol.KindString, Required: true, Choices: shownWhys},
			protocol.Param{Name: "shown", Kind: protocol.KindString, Required: true,
				Choices: []string{string(pushsvc.ShownDetails), string(pushsvc.ShownPlain)}}),
		d.importRegistrySpec(spec),
	}
}

// errNotTheOwners is a push command off the owner's own connection.
var errNotTheOwners = commands.Fail(protocol.CodeRefused, "push is for the Outwright app alone")

// owned refuses run on any connection but the owner's own.
func owned(run commands.Handler) commands.Handler {
	return func(ctx context.Context, req commands.Request, sink commands.Sink) (commands.Result, error) {
		if !req.Owner {
			return commands.Result{}, errNotTheOwners
		}
		return run(ctx, req, sink)
	}
}

func (d Deps) offered() error {
	if d.Push == nil {
		return commands.Fail(pushsvc.CodeNotOffered, "this version of Outwright offers no push")
	}
	return nil
}

// failed is err with its push code, when it has one.
func failed(err error) error {
	if code := pushsvc.Code(err); code != "" {
		return commands.Fail(code, "%v", err)
	}
	return err
}

func (d Deps) account(ctx context.Context, id string) (model.Account, error) {
	if d.Accounts == nil {
		return model.Account{}, commands.Fail(protocol.CodeNotFound, "no account %q", id)
	}
	a, err := d.Accounts.Account(ctx, model.AccountID(id))
	if err != nil {
		return model.Account{}, commands.Fail(protocol.CodeNotFound, "no account %q", id)
	}
	return a, nil
}

func (d Deps) status(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	var list []model.Account
	if id := req.Params["account"]; id != "" {
		a, err := d.account(ctx, id)
		if err != nil {
			return commands.Result{}, err
		}
		list = []model.Account{a}
	} else if d.Accounts != nil {
		var err error
		if list, err = d.Accounts.Accounts(ctx); err != nil {
			return commands.Result{}, err
		}
	}
	out := StatusAnswer{Offered: d.Push != nil, Accounts: []AccountStatus{}}
	for _, a := range list {
		st := AccountStatus{Account: string(a.ID)}
		if d.Push != nil {
			st.Enabled = d.Push.IsEnabled(ctx, a.ID)
			st.Guide, st.Address = text(d.Push.SetupGuide(ctx, a)), text(d.Push.Address(ctx, a.ID))
			st.AddressActive, st.AddressDropped = d.Push.IsAddressActive(ctx, a.ID), d.Push.AddressDropped(ctx, a.ID)
			st.Folders = st.Enabled && d.Push.CoversFolders(ctx, a.ID)
		}
		out.Accounts = append(out.Accounts, st)
	}
	answer := "Push is not offered."
	if out.Offered {
		answer = "Push status."
	}
	return commands.Result{Payload: out, Answer: answer}, nil
}

func text(u *url.URL) string {
	if u == nil {
		return ""
	}
	return u.String()
}

func (d Deps) token(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if err := d.offered(); err != nil {
		return commands.Result{}, err
	}
	raw := req.Params["token"]
	if len(raw) > base64.StdEncoding.EncodedLen(maxToken) {
		return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "the device token is too long")
	}
	token, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(token) == 0 || len(token) > maxToken {
		return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "that is not a device token")
	}
	d.Push.SetDeviceToken(ctx, token)
	return commands.Result{Payload: struct{}{}, Answer: "Device token taken."}, nil
}

// IncludedAnswer is push.included's payload: Changed when what the engine kept changed (never told
// before, or told otherwise).
type IncludedAnswer struct {
	Included bool `json:"included"`
	Changed  bool `json:"changed"`
}

func (d Deps) included(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if err := d.offered(); err != nil {
		return commands.Result{}, err
	}
	included := req.Params["included"] == protocol.BoolYes
	changed, err := d.Push.SetIncluded(ctx, included)
	if err != nil {
		return commands.Result{}, failed(err)
	}
	answer := "Push is not included."
	if included {
		answer = "Push is included."
	}
	return commands.Result{Payload: IncludedAnswer{Included: included, Changed: changed}, Answer: answer}, nil
}

func (d Deps) enable(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if err := d.offered(); err != nil {
		return commands.Result{}, err
	}
	a, err := d.account(ctx, req.Params["account"])
	if err != nil {
		return commands.Result{}, err
	}
	if req.Params["wait"] == protocol.BoolNo {
		d.Push.Want(ctx, a, true)
		return commands.Result{Payload: SwitchAnswer{Account: string(a.ID), Enabled: true}, Answer: "Push is on its way."}, nil
	}
	if err := d.Push.Enable(ctx, a); err != nil {
		return commands.Result{}, failed(err)
	}
	return commands.Result{Payload: SwitchAnswer{Account: string(a.ID), Enabled: true}, Answer: "Push is on."}, nil
}

func (d Deps) disable(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if err := d.offered(); err != nil {
		return commands.Result{}, err
	}
	id := model.AccountID(req.Params["account"])
	if req.Params["wait"] == protocol.BoolNo {
		a, err := d.account(ctx, string(id))
		if err != nil {
			return commands.Result{}, err
		}
		d.Push.Want(ctx, a, false)
		return commands.Result{Payload: SwitchAnswer{Account: string(id), Enabled: false}, Answer: "Push is going off."}, nil
	}
	if err := d.Push.Disable(ctx, id); err != nil {
		return commands.Result{}, failed(err)
	}
	return commands.Result{Payload: SwitchAnswer{Account: string(id), Enabled: false}, Answer: "Push is off."}, nil
}

func (d Deps) renew(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
	if err := d.offered(); err != nil {
		return commands.Result{}, err
	}
	renewed := d.Push.RenewAll(ctx)
	answer := RenewAnswer{Deferred: renewed.Deferred}
	if !renewed.RetryAt.IsZero() {
		answer.RetryAt = renewed.RetryAt.UTC().Format(time.RFC3339)
	}
	return commands.Result{Payload: answer, Answer: "Push renewed."}, nil
}

func (d Deps) address(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if err := d.offered(); err != nil {
		return commands.Result{}, err
	}
	a, err := d.account(ctx, req.Params["account"])
	if err != nil {
		return commands.Result{}, err
	}
	var joining *url.URL
	if join := req.Params["join"]; join != "" {
		u, err := url.Parse(join)
		if err != nil || u.Host == "" {
			return commands.Result{}, commands.Fail(pushsvc.CodeUnknownAddress, "not a push address")
		}
		joining = u
	}
	u, err := d.Push.IssueAddress(ctx, a, joining)
	if err != nil {
		return commands.Result{}, failed(err)
	}
	return commands.Result{Payload: AddressAnswer{Address: u.String()}, Answer: "The account's push address."}, nil
}

func (d Deps) addressRemove(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if err := d.offered(); err != nil {
		return commands.Result{}, err
	}
	if err := d.Push.RemoveAddress(ctx, model.AccountID(req.Params["account"])); err != nil {
		return commands.Result{}, failed(err)
	}
	return commands.Result{Payload: struct{}{}, Answer: "The push address is removed."}, nil
}

// shownWhys are the whys push.shown takes: push.received's, and outOfTime for a push the
// extension gave up on.
var shownWhys = []string{string(pushsvc.WhyFound), string(pushsvc.WhyNothingNew), string(pushsvc.WhyUnknownSubscription),
	string(pushsvc.WhySignInFailed), string(pushsvc.WhyServerFailed), string(pushsvc.WhyOutOfTime)}

func (d Deps) shown(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if err := d.offered(); err != nil {
		return commands.Result{}, err
	}
	raw := req.Params["payload"]
	if len(raw) <= base64.StdEncoding.EncodedLen(maxPayload) {
		if payload, err := base64.StdEncoding.DecodeString(raw); err == nil {
			d.Push.Shown(ctx, payload, pushsvc.Why(req.Params["why"]), pushsvc.Shown(req.Params["shown"]))
		}
	}
	return commands.Result{Payload: struct{}{}, Answer: "Noted."}, nil
}

func (d Deps) received(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	if err := d.offered(); err != nil {
		return commands.Result{}, err
	}
	budget := d.Budgets.Standard
	if text := req.Params["budget_ms"]; text != "" {
		ms, err := strconv.Atoi(text)
		if err != nil || ms <= 0 {
			return commands.Result{}, commands.Fail(protocol.CodeResolveFailed, "the time left is not a length of time")
		}
		budget = time.Duration(min(ms, int(d.Budgets.Max/time.Millisecond))) * time.Millisecond
	}
	got := pushsvc.Received{Why: pushsvc.WhyUnknownSubscription}
	raw := req.Params["payload"]
	if len(raw) <= base64.StdEncoding.EncodedLen(maxPayload) {
		if payload, err := base64.StdEncoding.DecodeString(raw); err == nil {
			got = d.Push.Received(ctx, payload, budget)
		}
	}
	out := ReceivedAnswer{Account: string(got.Account), Known: got.Known, Why: string(got.Why), Notices: mailcmd.NoticesOf(got.Mail)}
	answer := "A push for no account."
	if got.Known {
		answer = "A push for " + string(got.Account) + ": " + string(got.Why) + "."
	}
	return commands.Result{Payload: out, Answer: answer}, nil
}
