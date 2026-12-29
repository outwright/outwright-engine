// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/outwright/outwright-engine/commands"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/protocol"
	accountservice "github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/activity"
	mailservice "github.com/outwright/outwright-engine/services/mail"
)

// Sync is how an account's sync stands: its state as the sync broadcast tells it ("" before
// the first sync has said), how many changes wait to reach its server, and the part of the
// account failing now (mail, contacts or calendar, as the journal names them) with the failure's
// code.
type Sync struct {
	State   string `json:"state,omitempty"`
	Pending int    `json:"pending"`
	Area    string `json:"area,omitempty"`
	Code    string `json:"code,omitempty"`
	// SyncedAt is when the account's last sync with the server ended (RFC 3339), "" before the
	// first; Work what the engine is doing for it now, as the activity broadcast tells it.
	SyncedAt string `json:"synced_at,omitempty"`
	Work     []Work `json:"work"`
}

// Work is one piece of the engine's work for an account, as protocol.md's activity names it.
type Work struct {
	Kind      activity.Kind `json:"kind"`
	Folder    string        `json:"folder,omitempty"`
	Area      activity.Area `json:"area,omitempty"`
	Done      int           `json:"done,omitempty"`
	Total     int           `json:"total,omitempty"`
	PerMinute int           `json:"per_minute,omitempty"`
	Waiting   activity.Wait `json:"waiting,omitempty"`
	Opened    bool          `json:"opened,omitempty"`
}

// WorkOf is the board's work as the protocol carries it; never nil.
func WorkOf(work []activity.Work) []Work {
	out := make([]Work, 0, len(work))
	for _, w := range work {
		wp := Work{Kind: w.Kind, Area: w.Area, Done: w.Done, Total: w.Total, PerMinute: w.PerMinute, Waiting: w.Waiting, Opened: w.Opened}
		if w.Folder != 0 {
			wp.Folder = w.Folder.Wire()
		}
		out = append(out, wp)
	}
	return out
}

// syncOf is how the account's sync stands.
func syncOf(ctx context.Context, mail *mailservice.Coordinator, id model.AccountID) (Sync, error) {
	s, err := mail.SyncStanding(ctx, id)
	if err != nil {
		return Sync{}, err
	}
	out := Sync{State: s.State, Pending: s.Pending, Area: s.Area, Code: s.Code, Work: WorkOf(s.Work)}
	if !s.SyncedAt.IsZero() {
		out.SyncedAt = s.SyncedAt.UTC().Format(time.RFC3339)
	}
	return out, nil
}

// Account is one account of accounts.list.
type Account struct {
	ID string `json:"id"`
	// Name is what the account is called (model.Account.Name), DefaultName what it is called
	// without the owner's name for it, SenderName the name its mail goes out under, Initials the
	// owner's for its badge ("" for its name's).
	Name        string `json:"name"`
	DefaultName string `json:"default_name"`
	SenderName  string `json:"sender_name"`
	Initials    string `json:"initials,omitempty"`
	Address     string `json:"address"`
	Provider    string `json:"provider"`
	// Color is the account's colour, 0 to 7.
	Color int  `json:"color"`
	Sync  Sync `json:"sync"`
	// JMAPOffered is whether the account's server offers JMAP, as it last answered.
	JMAPOffered bool `json:"jmap_offered"`
	// ServerSignIn is whether the account may sign in on its own server's page, as accounts.get
	// gives it.
	ServerSignIn bool `json:"server_sign_in"`
	// Senders are the extra addresses the account sends from (accounts.addresses); none: omitted.
	Senders []Sender `json:"senders,omitempty"`
	// Attention is what needs the owner's attention about the account now (accounts.Attention);
	// never null.
	Attention []AttentionItem `json:"attention"`
	// Off is whether the account is turned off on this device (accounts.set_off): held, but
	// neither synced nor shown here.
	Off bool `json:"off,omitempty"`
}

// AttentionItem is one thing about an account its owner should see, as accounts.list gives it:
// its kind by an id stable per source ("send.failed", "mail.failed"; each source names its own),
// and the codes and facts a client words it from, never anyone's text.
type AttentionItem struct {
	ID string `json:"id"`
	// Code is the failure's code, where the item is one, and Class how it stands
	// (model.FailureClass); Retryable whether it is worth another try without the owner doing
	// anything (its class passing; kept for clients that read no class).
	Code      string `json:"code,omitempty"`
	Class     string `json:"class,omitempty"`
	Retryable bool   `json:"retryable,omitempty"`
	// At is when the item's moment is (RFC 3339), where it has one: a certificate's expiry.
	At string `json:"at,omitempty"`
	// Address is the extra sender address the item is about; left out for the account's own.
	Address string `json:"address,omitempty"`
}

// attentionOf is the account's items as accounts.list gives them; never nil.
func attentionOf(items []model.AttentionItem) []AttentionItem {
	out := make([]AttentionItem, 0, len(items))
	for _, i := range items {
		item := AttentionItem{ID: i.ID, Code: i.Code, Class: string(i.Class), Retryable: i.Class.Retryable(), Address: i.Address}
		if !i.At.IsZero() {
			item.At = i.At.UTC().Format(time.RFC3339)
		}
		out = append(out, item)
	}
	return out
}

// Sender is one of an account's extra addresses as a list names it.
type Sender struct {
	Address string `json:"address"`
	Name    string `json:"name"`
}

// accountOf is the account as a list or an answer names it.
func accountOf(a model.Account, sync Sync) Account {
	return Account{ID: string(a.ID), Name: a.Name(), DefaultName: model.DefaultAccountName(a.Email), SenderName: a.DisplayName, Initials: a.Initials, Address: a.Email,
		Provider: string(a.Provider), Color: a.ColorIndex, Sync: sync, Senders: sendersOf(a), Attention: []AttentionItem{}}
}

// sendersOf is the account's extra addresses as a list names them; nil for none.
func sendersOf(a model.Account) []Sender {
	var out []Sender
	for _, s := range a.Addresses {
		out = append(out, Sender{Address: s.Email, Name: s.Name})
	}
	return out
}

// ListAnswer is accounts.list's answer, in the owner's order.
type ListAnswer struct {
	Accounts []Account `json:"accounts"`
	// Leaving is the accounts being removed, none of them among Accounts.
	Leaving []LeavingAccount `json:"leaving,omitempty"`
}

// LeavingAccount is an account being removed: its address, and how many of its messages are
// deleted of all it had.
type LeavingAccount struct {
	ID      string `json:"id"`
	Address string `json:"address"`
	Deleted int    `json:"deleted"`
	Total   int    `json:"total"`
}

// accountTrusted are the fields of an account answered that are ours: its id, provider and how
// its sync stands.
var accountTrusted = []string{"id", "provider", "off", "state", "area", "code", "synced_at", "kind", "folder", "waiting", "at", "deleted", "total"}

// Read is the read commands: accounts.list, each account with what needs the owner's attention
// about it (attention; nil: nothing).
func Read(mail *mailservice.Coordinator, attention *accountservice.Attention) []commands.Spec {
	return []commands.Spec{{
		Command: protocol.Command{
			Name: "accounts.list", CLIPath: "accounts", CLICommon: true, Title: "List accounts", Group: "Accounts",
			Summary:    "List your accounts. Each with its name, address, how its sync stands and what needs your attention.",
			CLIAliases: []protocol.CLIAlias{{Path: "accounts list"}},
			Class:      protocol.ClassRead, Read: true,
			// An account's name and its addresses are the owner's: an agent changes them only with the
			// owner's yes.
			Trusted: append(slices.Clone(accountTrusted), "name", "default_name", "sender_name", "initials", "address"),
		},
		Run: func(ctx context.Context, _ commands.Request, _ commands.Sink) (commands.Result, error) {
			list, err := mail.Accounts(ctx)
			if err != nil {
				return commands.Result{}, err
			}
			off, err := mail.OffAccounts(ctx)
			if err != nil {
				return commands.Result{}, err
			}
			answer := ListAnswer{Accounts: make([]Account, 0, len(list))}
			for _, a := range list {
				sync, err := syncOf(ctx, mail, a.ID)
				if err != nil {
					return commands.Result{}, err
				}
				row := accountOf(a, sync)
				row.Off = off[a.ID]
				row.JMAPOffered = mail.JMAPOffered(ctx, a.ID)
				row.ServerSignIn = mail.ServerSignIn(ctx, a)
				if attention != nil {
					row.Attention = attentionOf(attention.Items(ctx, a.ID))
				}
				answer.Accounts = append(answer.Accounts, row)
			}
			leaving, err := mail.Leaving(ctx)
			if err != nil {
				return commands.Result{}, err
			}
			for _, l := range leaving {
				answer.Leaving = append(answer.Leaving, LeavingAccount{ID: string(l.ID), Address: l.Email, Deleted: l.Deleted, Total: l.Total})
			}
			text := strconv.Itoa(len(list)) + " accounts."
			if len(list) == 1 {
				text = "1 account."
			}
			return commands.Result{Payload: answer, Answer: text}, nil
		},
	}}
}
