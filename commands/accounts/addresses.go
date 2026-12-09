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

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	accountservice "github.com/outwright/outwright-engine/services/accounts"
)

// SenderAddress is one of an account's extra sender addresses, as accounts.addresses lists it.
type SenderAddress struct {
	Address string `json:"address"`
	Name    string `json:"name"`
	// Signature is the address's own signature, used when OwnSignature; else the account's.
	Signature    string `json:"signature"`
	OwnSignature bool   `json:"ownSignature"`
}

// AddressesAnswer is accounts.addresses' payload, and that of the commands that change them.
type AddressesAnswer struct {
	Addresses []SenderAddress `json:"addresses"`
}

// SuggestAnswer is accounts.addresses.suggest's payload: the addresses the account's server knows
// that it does not send from yet, and whether that list is the server's own word on who may send
// (FromServer: adding one of them with from_server needs no check).
type SuggestAnswer struct {
	Addresses  []SenderAddress `json:"addresses"`
	FromServer bool            `json:"fromServer"`
}

// SenderRefusal is the payload of a refused accounts.addresses.add: the server's answer.
type SenderRefusal struct {
	Code int    `json:"code"`
	Text string `json:"text"`
}

var addressesTrusted = []string{"ownSignature"}

// Addresses is the extra addresses an account sends from: accounts.addresses (read) and their
// add, update and remove (accounts).
func Addresses(d Deps) []commands.Spec {
	id := accountParam
	address := protocol.Param{Name: "address", Kind: protocol.KindString, Required: true, Positional: 2,
		Help: "The other address, such as sales@example.org"}
	name := protocol.Param{Name: "name", Kind: protocol.KindString, Help: "The name mail from it goes out under, such as Example Sales"}
	return []commands.Spec{
		{
			Command: protocol.Command{
				Name: "accounts.addresses", CLIPath: "accounts addresses", Title: "List an account's sender addresses", Group: group,
				Summary: "List the other addresses an account sends from. Each with its name and signature.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{id}, Trusted: addressesTrusted,
			},
			Run: d.addresses,
		},
		{
			Command: protocol.Command{
				Name: "accounts.addresses.suggest", Title: "List the server's addresses for an account", Group: group,
				Summary: "List the addresses an account's server says it has, that it does not send from yet; empty where the server cannot say.",
				Class:   protocol.ClassRead, Read: true,
				Params: []protocol.Param{id}, Trusted: []string{"fromServer"},
			},
			Run: d.suggest,
		},
		{
			Command: protocol.Command{
				Name: "accounts.addresses.add", CLIPath: "accounts addresses add", Title: "Add a sender address", Group: group,
				Summary: "Let an account send from another address. Its mail server is asked first whether it may.",
				Class:   protocol.ClassAccounts,
				Params:  []protocol.Param{id, address, name, {Name: "from_server", Kind: protocol.KindBool, CLIHidden: true}},
				Trusted: addressesTrusted,
			},
			Run:     d.addAddress,
			Confirm: d.confirmAddress("Let the account %s send from %s?"),
		},
		{
			Command: protocol.Command{
				Name: "accounts.addresses.update", CLIPath: "accounts addresses update", Title: "Change a sender address", Group: group,
				Summary: "Change the name and signature another address of an account sends with. Without a signature of its own it signs with the account's.",
				Class:   protocol.ClassAccounts,
				Params: []protocol.Param{id, address, name,
					{Name: "signature", Kind: protocol.KindString, Help: "The signature mail from this address ends with"},
					{Name: "own_signature", Kind: protocol.KindBool, CLIName: "own-signature",
						Help: "Sign with this address's own signature, not the account's"}},
				Trusted: addressesTrusted,
			},
			Run:     d.updateAddress,
			Confirm: d.confirmAddress("Change how the account %s sends from %s?"),
		},
		{
			Command: protocol.Command{
				Name: "accounts.addresses.remove", CLIPath: "accounts addresses remove", Title: "Remove a sender address", Group: group,
				Summary: "Stop an account sending from one of its other addresses.",
				Class:   protocol.ClassAccounts,
				Params:  []protocol.Param{id, address},
				Trusted: addressesTrusted,
			},
			Run:     d.removeAddress,
			Confirm: d.confirmAddress("Stop the account %s sending from %s?"),
		},
	}
}

func (d Deps) confirmAddress(format string) func(commands.Request) protocol.Ask {
	return func(req commands.Request) protocol.Ask {
		name := d.named(req.Params["id"])
		report, _ := json.Marshal(map[string]string{"account": name, "address": req.Params["address"]})
		return protocol.Ask{Text: fmt.Sprintf(format, strconv.Quote(name), strconv.Quote(req.Params["address"])), Report: report}
	}
}

func (d Deps) addresses(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	a, err := d.account(ctx, req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	return commands.Result{Payload: addressesOf(a), Answer: otherAddresses(a.Email, len(a.Addresses))}, nil
}

// otherAddresses says how many other addresses the account sends from.
func otherAddresses(email string, n int) string {
	switch n {
	case 0:
		return email + " sends from no other address."
	case 1:
		return email + " sends from 1 other address."
	}
	return fmt.Sprintf("%s sends from %d other addresses.", email, n)
}

func addressesOf(a model.Account) AddressesAnswer {
	out := AddressesAnswer{Addresses: []SenderAddress{}}
	for _, s := range a.Addresses {
		out.Addresses = append(out.Addresses, SenderAddress{Address: s.Email, Name: s.Name, Signature: s.Signature, OwnSignature: s.OwnSignature})
	}
	return out
}

func (d Deps) addAddress(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	a, err := d.account(ctx, req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	s := model.SenderAddress{Email: strings.TrimSpace(req.Params["address"]), Name: strings.TrimSpace(req.Params["name"])}
	accepted := false
	if req.Params["from_server"] == protocol.BoolYes {
		accepted = d.listedByServer(ctx, a, s.Email)
	}
	if err := d.Accounts.AddAddress(ctx, a.ID, s, accepted); err != nil {
		return commands.Result{}, addressFailure(err)
	}
	return d.addressesChanged(ctx, a.ID, a.Email+" can send from "+s.Email+" now.")
}

// listedByServer is whether the account's server lists email as one it may send from, in a list
// that is its own word on that (so the address needs no check). A list that cannot be had is none.
func (d Deps) listedByServer(ctx context.Context, a model.Account, email string) bool {
	found, authoritative, err := d.Accounts.Suggested(ctx, a.ID)
	if err != nil || !authoritative {
		return false
	}
	for _, s := range found {
		if strings.EqualFold(s.Email, email) {
			return true
		}
	}
	return false
}

func (d Deps) suggest(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	a, err := d.account(ctx, req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	found, authoritative, err := d.Accounts.Suggested(ctx, a.ID)
	if err != nil {
		return commands.Result{}, err
	}
	out := SuggestAnswer{Addresses: []SenderAddress{}, FromServer: authoritative}
	for _, s := range found {
		out.Addresses = append(out.Addresses, SenderAddress{Address: s.Email, Name: s.Name})
	}
	return commands.Result{Payload: out, Answer: fmt.Sprintf("The server has %d other addresses for %s.", len(found), a.Email)}, nil
}

func (d Deps) updateAddress(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	a, err := d.account(ctx, req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	email := strings.TrimSpace(req.Params["address"])
	s, ok := a.Sender(email)
	if !ok || strings.EqualFold(email, a.Email) {
		return commands.Result{}, addressFailure(accountservice.ErrNoSuchSender)
	}
	if v, ok := req.Params["name"]; ok {
		s.Name = strings.TrimSpace(v)
	}
	if v, ok := req.Params["signature"]; ok {
		s.Signature = v
	}
	if v, ok := req.Params["own_signature"]; ok {
		s.OwnSignature = v == protocol.BoolYes
	}
	if err := d.Accounts.UpdateAddress(ctx, a.ID, s); err != nil {
		return commands.Result{}, addressFailure(err)
	}
	return d.addressesChanged(ctx, a.ID, "Changed "+s.Email+".")
}

func (d Deps) removeAddress(ctx context.Context, req commands.Request, _ commands.Sink) (commands.Result, error) {
	a, err := d.account(ctx, req.Params["id"])
	if err != nil {
		return commands.Result{}, err
	}
	email := strings.TrimSpace(req.Params["address"])
	if err := d.Accounts.RemoveAddress(ctx, a.ID, email); err != nil {
		return commands.Result{}, addressFailure(err)
	}
	return d.addressesChanged(ctx, a.ID, a.Email+" no longer sends from "+email+".")
}

// addressesChanged lets the account's syncers take the change and answers the addresses now.
func (d Deps) addressesChanged(ctx context.Context, id model.AccountID, answer string) (commands.Result, error) {
	if err := d.Mail.AccountsChanged(ctx); err != nil {
		return commands.Result{}, err
	}
	a, err := d.account(ctx, string(id))
	if err != nil {
		return commands.Result{}, err
	}
	return commands.Result{Payload: addressesOf(a), Answer: answer}, nil
}

// addressFailure is the protocol's failure for what the accounts service answered.
func addressFailure(err error) error {
	var refused *accountservice.SenderRefusedError
	switch {
	case errors.As(err, &refused):
		payload, _ := json.Marshal(SenderRefusal{Code: refused.Code, Text: refused.Text})
		return &commands.Failure{Code: protocol.CodeRefused, Msg: "the mail server does not let the account send from this address", Payload: payload}
	case errors.Is(err, accountservice.ErrSenderUnchecked):
		return commands.Fail(protocol.CodeServerFailed, "the mail server could not be asked about this address")
	case errors.Is(err, accountservice.ErrNoSuchSender):
		return commands.Fail(protocol.CodeNotFound, "the account has no such address")
	case errors.Is(err, accountservice.ErrSenderExists):
		return commands.Fail(protocol.CodeInvalidInput, "the account already sends from this address")
	case errors.Is(err, model.ErrInvalidAccount):
		return commands.Fail(protocol.CodeInvalidInput, "this is not an address the account can send from")
	}
	return err
}
