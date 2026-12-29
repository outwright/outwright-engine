// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package notices announces new Inbox mail where the engine does it itself (the Mac's daemon): it
// claims each account's new mail once (the store's notice marks) and shows it as the system's
// notifications, as the phone's app does for its own (NoticePlan.swift).
package notices

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/store"
)

// Limit is the most messages of one account shown each its own; the rest are one summary.
const Limit = 10

// IDPrefix starts every new-mail notice's id, as the phone's.
const IDPrefix = "outwright.mail."

// Store is the new mail to claim and what decides how it is shown.
type Store interface {
	MarkedAccounts(ctx context.Context, kind string) ([]model.AccountID, error)
	ClaimNew(ctx context.Context, account model.AccountID, kind string, now time.Time) ([]model.MessageRow, error)
	Account(ctx context.Context, id model.AccountID) (model.Account, error)
	Focused(ctx context.Context) (bool, error)
	DoNotDisturb(ctx context.Context) (time.Time, error)
}

// Config is what an Announcer works on.
type Config struct {
	Store  Store
	Show   platform.Announcer
	Locale platform.Locale
	// Now is the clock Do Not Disturb is read on; nil is time.Now.
	Now func() time.Time
	// Log takes what failed; nil logs nothing.
	Log *slog.Logger
	// Limit is the most messages of one account shown each its own; zero is Limit.
	Limit int
}

// Announcer claims and shows new mail: once per AnnounceOnce, or after each Kick while Run runs.
type Announcer struct {
	cfg  Config
	kick chan struct{}
}

// New is the announcer of cfg.
func New(cfg Config) *Announcer {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Locale == nil {
		cfg.Locale = platform.EnvLocale{}
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Announcer{cfg: cfg, kick: make(chan struct{}, 1)}
}

// Kick asks for a claim: new mail may have come. Kicks while a claim waits are that claim.
func (a *Announcer) Kick() {
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

// Run claims after each kick until ctx ends.
func (a *Announcer) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.kick:
			if err := a.AnnounceOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
				a.cfg.Log.Warn("new mail", "err", err.Error())
			}
		}
	}
}

// AnnounceOnce claims the new mail (the Inbox's and the alerting folders') of the accounts with
// notifications on and shows it: none under Do Not Disturb, only the Focused while Focused Inbox
// is on, and a chime alone while the owner's app is in front. What is claimed is never shown
// later, shown or not.
func (a *Announcer) AnnounceOnce(ctx context.Context) error {
	now := a.cfg.Now()
	accounts, err := a.cfg.Store.MarkedAccounts(ctx, store.MarkNotices)
	if err != nil {
		return err
	}
	focusedOnly, err := a.cfg.Store.Focused(ctx)
	if err != nil {
		return err
	}
	var planned []platform.Notice
	for _, id := range accounts {
		rows, err := a.cfg.Store.ClaimNew(ctx, id, store.MarkNotices, now)
		if err != nil {
			return err
		}
		if focusedOnly {
			rows = focused(rows)
		}
		if len(rows) == 0 {
			continue
		}
		account, err := a.cfg.Store.Account(ctx, id)
		if err != nil {
			return err
		}
		planned = append(planned, Plan(rows, accountName(account), a.cfg.Locale.Locale(), a.cfg.Limit)...)
	}
	if len(planned) == 0 {
		return nil
	}
	if until, err := a.cfg.Store.DoNotDisturb(ctx); err != nil || now.Before(until) {
		return err
	}
	if a.cfg.Show.AppInFront() {
		a.cfg.Show.Chime()
		return nil
	}
	return a.cfg.Show.Announce(planned)
}

func focused(rows []model.MessageRow) []model.MessageRow {
	out := rows[:0:0]
	for _, r := range rows {
		if r.InboxClass != model.InboxOther {
			out = append(out, r)
		}
	}
	return out
}

func accountName(a model.Account) string {
	if name := a.Name(); name != "" {
		return name
	}
	return a.Email
}

// Plan is the notices of one account's new mail, oldest first as claimed, in posting order: the
// summary of those past the limit (Limit when zero) first, then the newest ones, each under its sender with its
// subject; words in the locale's language (Swedish for "sv", else English).
func Plan(rows []model.MessageRow, accountName, locale string, limit int) []platform.Notice {
	if limit <= 0 {
		limit = Limit
	}
	if len(rows) == 0 {
		return nil
	}
	newest := rows[len(rows)-1]
	account := string(newest.Account)
	prefix := IDPrefix + account + "."
	var out []platform.Notice
	if len(rows) > limit {
		out = append(out, platform.Notice{ID: prefix + "more." + newest.ID.Wire(), Title: more(len(rows)-limit, locale),
			Thread: account, Info: map[string]string{"account": account}})
	}
	shown := rows
	if len(shown) > limit {
		shown = shown[len(shown)-limit:]
	}
	for _, r := range shown {
		out = append(out, platform.Notice{ID: prefix + r.ID.Wire(), Title: sender(r, accountName), Body: Subject(r, locale),
			Thread: account, Info: map[string]string{"account": account, "message": r.ID.Wire()}})
	}
	return out
}

// Subject is what a notice shows of a message: its subject, or for a protected message the words
// "Encrypted message", never its subject (not on a lock screen, even once opened).
func Subject(r model.MessageRow, locale string) string {
	if r.IsProtected {
		if swedish(locale) {
			return "Krypterat meddelande"
		}
		return "Encrypted message"
	}
	return r.Subject
}

func sender(r model.MessageRow, accountName string) string {
	if name := strings.TrimSpace(r.From.Name); name != "" {
		return name
	}
	if email := strings.TrimSpace(r.From.Email); email != "" {
		return email
	}
	return accountName
}

func more(n int, locale string) string {
	if swedish(locale) {
		return fmt.Sprintf("%d nya meddelanden till", n)
	}
	return fmt.Sprintf("%d more new messages", n)
}

func swedish(locale string) bool {
	tags := strings.FieldsFunc(strings.ToLower(locale), func(r rune) bool { return r == '-' || r == '_' })
	return len(tags) > 0 && tags[0] == "sv"
}
