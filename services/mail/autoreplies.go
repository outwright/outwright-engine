// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/store"
)

// Automatic replies (L73). An account's setting is kept in the store at once (Set) and written to
// its server behind, by the first way the server answers (find): a region of the active Sieve
// script over JMAP or ManageSieve, JMAP's VacationResponse, or Graph's automatic replies; where
// none does, the account has none. A reply another app set on the server is never written over:
// Outwright's own is taken out beside it.

// Attention items of automatic replies: Outwright's going out, and another app's (where the path
// tells it).
const (
	AttentionAutoRepliesOn        = "autoreplies.on"
	AttentionAutoRepliesElsewhere = "autoreplies.elsewhere"
)

const (
	// replyRefresh is how old the automatic replies read last may be before they are read again.
	replyRefresh = 15 * time.Minute
	// noneFor is how long an account found with no way to keep automatic replies is not looked at
	// again: its server may gain one, or the look may have met a server that was down.
	noneFor = 24 * time.Hour
	// replyWait bounds one flush of an account's automatic replies.
	replyWait = time.Minute
	// graphConsumerTenant is the tenant of personal Microsoft accounts (outlook.com), which have no
	// organization.
	graphConsumerTenant = "9188040d-6c67-4c5b-b112-36a304b66dad"
)

var (
	// ErrAutoReplyUnsupported is a setting the account's path cannot keep: none at all, a period
	// where the server takes none, an audience or a message to people outside where there is no
	// organization.
	ErrAutoReplyUnsupported = errors.New("mail: the account's server cannot keep that automatic reply")
	// ErrAutoReplyEmpty is replies turned on with no message.
	ErrAutoReplyEmpty = errors.New("mail: an automatic reply needs a message")
	// errReplyRefused is a setting the server refused for what it is: not tried again.
	errReplyRefused = errors.New("mail: the server refused the automatic reply")
	// errReplySignIn is a Graph account without the consent to its mailbox settings.
	errReplySignIn = errors.New("mail: the account has not consented to its mailbox settings")
)

// replyRead is what a path read: the automatic replies, and on a Sieve path whether Outwright's
// region and another app's reply are on the server; known is another app's reply whose setting the
// read tells (a VacationResponse), so it is kept as read.
type replyRead struct {
	model.AutoReplies
	ours, foreign, known bool
}

// replyServer is the automatic replies on one path.
type replyServer interface {
	read(ctx context.Context) (replyRead, error)
	// write makes the server's setting s, against what read last found: errReplyRefused (joined
	// with the server's reason) when the server refuses it, errStale when it changed meanwhile.
	write(ctx context.Context, s model.AutoReplySetting) error
	close()
}

// AutoReplies keeps each account's automatic replies.
type AutoReplies struct {
	blocks    *Blocks
	store     *store.Store
	accounts  *accounts.Service
	graphBase func(model.Account) string
	now       func() time.Time
	log       *slog.Logger
	later     func(context.Context, func(context.Context)) bool
	// changed tells clients an account's automatic replies changed behind the owner; nil tells
	// nobody.
	changed func(model.AccountID)

	mu sync.Mutex
	// behind is the accounts with a flush waiting behind the owner; ends their periods' timers.
	behind map[string]bool
	ends   map[model.AccountID]*time.Timer
}

func newAutoReplies(c *Coordinator) *AutoReplies {
	return &AutoReplies{blocks: c.blocks, store: c.cfg.Store, accounts: c.cfg.Accounts, graphBase: c.cfg.GraphBase,
		now: c.cfg.Now, log: c.log, later: c.Later, changed: c.cfg.AutoRepliesChanged,
		behind: map[string]bool{}, ends: map[model.AccountID]*time.Timer{}}
}

// AutoReplies is the accounts' automatic replies.
func (c *Coordinator) AutoReplies() *AutoReplies { return c.autoReplies }

// Get is the account's automatic replies as held here, at once; they are read from the server
// behind when they were never read, are older than replyRefresh, or a change waits.
func (r *AutoReplies) Get(ctx context.Context, account string) (model.AutoReplies, error) {
	held, err := r.store.AutoReplies(ctx, account)
	if err != nil {
		return model.AutoReplies{}, storeErr(err)
	}
	if r.lookAgain(ctx, account, held) {
		held.Path = model.AutoReplyPathUndecided
	}
	_, queued, _ := r.store.AutoReplyChange(ctx, account)
	if held.Path != model.AutoReplyPathNone && (queued || r.now().Sub(held.ReadAt) >= replyRefresh) {
		r.flushBehind(ctx, account)
	}
	return held, nil
}

// lookAgain makes an account found with none undecided again once noneFor has passed, so its
// server is looked at once more; whether it did.
func (r *AutoReplies) lookAgain(ctx context.Context, account string, held model.AutoReplies) bool {
	if held.Path != model.AutoReplyPathNone || r.now().Sub(held.ReadAt) < noneFor {
		return false
	}
	return r.store.SetAutoReplyPath(ctx, account, model.AutoReplyPathUndecided) == nil
}

// Set keeps the owner's setting at once and writes it to the server behind. A setting the
// account's path cannot keep is ErrAutoReplyUnsupported.
func (r *AutoReplies) Set(ctx context.Context, account string, s model.AutoReplySetting) error {
	held, err := r.store.AutoReplies(ctx, account)
	if err != nil {
		return storeErr(err)
	}
	decided := held.Path != model.AutoReplyPathUndecided
	switch {
	case held.Path == model.AutoReplyPathNone,
		!s.Start.IsZero() && !s.HasPeriod(),
		decided && s.HasPeriod() && !held.CanSchedule,
		decided && !held.CanAudience && (s.Audience != "" || s.ExternalMessage != ""):
		return ErrAutoReplyUnsupported
	}
	s.Message, s.ExternalMessage = model.AutoReplyMessage(s.Message), model.AutoReplyMessage(s.ExternalMessage)
	if s.Enabled && strings.TrimSpace(s.Message) == "" {
		return ErrAutoReplyEmpty
	}
	if !s.HasPeriod() {
		s.Start, s.End = time.Time{}, time.Time{}
	}
	if err := r.store.QueueAutoReplies(ctx, account, s); err != nil {
		return storeErr(err)
	}
	r.flushBehind(ctx, account)
	return nil
}

// flushDue reads the account's automatic replies again behind a sync when a change waits or what
// was read last is older than replyRefresh; an account whose path is not decided is left until
// its replies are first asked for.
func (r *AutoReplies) flushDue(ctx context.Context, account model.AccountID) {
	held, err := r.store.AutoReplies(ctx, string(account))
	if err == nil && r.lookAgain(ctx, string(account), held) {
		r.flushBehind(ctx, string(account))
		return
	}
	if err != nil || held.Path == model.AutoReplyPathUndecided || held.Path == model.AutoReplyPathNone {
		return
	}
	_, queued, _ := r.store.AutoReplyChange(ctx, string(account))
	if queued || r.now().Sub(held.ReadAt) >= replyRefresh {
		r.flushBehind(ctx, string(account))
	}
}

// flushBehind flushes the account behind the owner, once however often it is asked meanwhile.
func (r *AutoReplies) flushBehind(ctx context.Context, account string) {
	r.mu.Lock()
	if r.behind[account] {
		r.mu.Unlock()
		return
	}
	r.behind[account] = true
	r.mu.Unlock()
	begun := r.later(ctx, func(ctx context.Context) {
		r.mu.Lock()
		delete(r.behind, account)
		r.mu.Unlock()
		ctx, cancel := context.WithTimeout(ctx, replyWait)
		defer cancel()
		a, err := r.store.Account(ctx, model.AccountID(account))
		if err != nil {
			return
		}
		if err := r.Flush(ctx, a); err != nil {
			r.log.Info("automatic replies", "account", account, "code", asSync(err).Code())
		}
	})
	if !begun {
		r.mu.Lock()
		delete(r.behind, account)
		r.mu.Unlock()
	}
}

// Flush brings the account's automatic replies and its server's in step: the path found first
// while none is, the server read, the owner's change written when it differs, and what the server
// then holds kept. Another app's reply takes Outwright's out and stops the owner's change; a
// refused change is dropped with its reason. Any other error leaves the change queued.
func (r *AutoReplies) Flush(ctx context.Context, a model.Account) error {
	account := string(a.ID)
	// One turn per account for the script, shared with the blocked senders.
	t := r.blocks.turn(account)
	t.Lock()
	defer t.Unlock()
	before, err := r.store.AutoReplies(ctx, account)
	if err != nil {
		return storeErr(err)
	}
	path := before.Path
	var srv replyServer
	if path == model.AutoReplyPathUndecided {
		if path, srv, err = r.find(ctx, a); err != nil {
			return err
		}
		if err := r.store.SetAutoReplyPath(ctx, account, path); err != nil {
			if srv != nil {
				srv.close()
			}
			return storeErr(err)
		}
	} else if path != model.AutoReplyPathNone {
		if srv, err = r.open(ctx, a, path); err != nil {
			return r.unread(ctx, a, path, err)
		}
	}
	if srv == nil {
		return r.settle(ctx, a, model.AutoReplies{Path: path}, nil)
	}
	defer srv.close()
	for attempt := 0; ; attempt++ {
		got, err := srv.read(ctx)
		if err != nil {
			return r.unread(ctx, a, path, err)
		}
		got.Path = path
		change, queued, err := r.store.AutoReplyChange(ctx, account)
		if err != nil {
			return storeErr(err)
		}
		if got.foreign {
			return r.another(ctx, a, srv, got, before, queued)
		}
		if !queued || sameSetting(got.AutoReplySetting, change) {
			keepMessage(&got.AutoReplies, before)
			var applied *model.AutoReplySetting
			if queued {
				applied = &change
			}
			return r.settle(ctx, a, got.AutoReplies, applied)
		}
		err = srv.write(ctx, change)
		switch {
		case errors.Is(err, errStale) && attempt == 0:
			continue
		case errors.Is(err, errReplyRefused):
			if derr := r.store.DropAutoReplyChange(ctx, account, refusalReason(err), &change); derr != nil {
				return storeErr(derr)
			}
			r.tell(a.ID)
			return nil
		case errors.Is(err, errReplySignIn):
			return r.unread(ctx, a, path, err)
		case err != nil:
			return err
		}
		got.AutoReplySetting = change
		return r.settle(ctx, a, got.AutoReplies, &change)
	}
}

// another is another app's reply found on a Sieve path: Outwright's own taken out beside it, the
// owner's change dropped (it cannot be written there), and the replies kept as set elsewhere.
func (r *AutoReplies) another(ctx context.Context, a model.Account, srv replyServer, got replyRead, before model.AutoReplies, queued bool) error {
	replaced := before.ReplacedByOther && before.SetElsewhere
	if got.ours {
		if err := srv.write(ctx, model.AutoReplySetting{}); err != nil && !errors.Is(err, errReplyRefused) {
			return err
		}
		replaced = true
	}
	if queued {
		if err := r.store.DropAutoReplyChange(ctx, string(a.ID), "", nil); err != nil {
			return storeErr(err)
		}
	}
	state := got.AutoReplies
	state.SetElsewhere, state.ReplacedByOther = true, replaced
	if !got.known {
		// Another app's reply in the script: whether and when it answers is not read.
		state.Enabled = false
		state.Message, state.Start, state.End = before.Message, before.Start, before.End
	}
	return r.settle(ctx, a, state, nil)
}

// unread is a path that could not be read or written: a Graph account without the consent is kept
// as one that must sign in again; anything else is returned and changes nothing.
func (r *AutoReplies) unread(ctx context.Context, a model.Account, path model.AutoReplyPath, err error) error {
	if !errors.Is(err, errReplySignIn) {
		return err
	}
	return r.settle(ctx, a, model.AutoReplies{Path: path, NeedsSignIn: true}, nil)
}

// keepMessage keeps the owner's last messages and period on replies read off (a Sieve region
// taken out holds none), so turning them on again starts from them.
func keepMessage(got *model.AutoReplies, before model.AutoReplies) {
	if got.Enabled || got.SetElsewhere {
		return
	}
	got.Message = cmp.Or(got.Message, before.Message)
	got.ExternalMessage = cmp.Or(got.ExternalMessage, before.ExternalMessage)
	if !got.HasPeriod() {
		got.Start, got.End = before.Start, before.End
	}
}

// settle keeps what the server holds, tells clients, and sets a timer for the end of a period,
// when the banner goes.
func (r *AutoReplies) settle(ctx context.Context, a model.Account, got model.AutoReplies, applied *model.AutoReplySetting) error {
	got.ReadAt = r.now()
	if err := r.store.SettleAutoReplies(ctx, string(a.ID), got, applied); err != nil {
		return storeErr(err)
	}
	r.tell(a.ID)
	r.timeEnd(a.ID, got)
	return nil
}

// tell tells clients the account's automatic replies changed.
func (r *AutoReplies) tell(account model.AccountID) {
	if r.changed != nil {
		r.changed(account)
	}
}

// timeEnd tells clients again when the account's period ends, so its banner goes then.
func (r *AutoReplies) timeEnd(account model.AccountID, got model.AutoReplies) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t, ok := r.ends[account]; ok {
		t.Stop()
		delete(r.ends, account)
	}
	if !got.HasPeriod() || r.changed == nil {
		return
	}
	if until := got.End.Sub(r.now()); until > 0 {
		r.ends[account] = time.AfterFunc(until, func() { r.tell(account) })
	}
}

// Attention is the account's banner while replies go out: Outwright's own, or another app's
// where the path tells it; At is the period's end.
func (r *AutoReplies) Attention(ctx context.Context, account model.AccountID) ([]model.AttentionItem, error) {
	held, err := r.store.AutoReplies(ctx, string(account))
	if err != nil {
		return nil, storeErr(err)
	}
	if !held.SendingAt(r.now()) {
		return nil, nil
	}
	item := model.AttentionItem{ID: AttentionAutoRepliesOn}
	if held.SetElsewhere {
		item.ID = AttentionAutoRepliesElsewhere
	}
	if held.HasPeriod() {
		item.At = held.End
	}
	return []model.AttentionItem{item}, nil
}

// find finds the account's path, in the order JMAP Sieve, ManageSieve on its IMAP host, JMAP's
// VacationResponse, Graph, none; a server that gave no definite answer is an error and decides
// nothing. The path's server comes open, nil for none.
func (r *AutoReplies) find(ctx context.Context, a model.Account) (model.AutoReplyPath, replyServer, error) {
	if a.MailVia == model.MailViaGraph {
		if r.graphBase == nil || r.graphBase(a) == "" {
			return model.AutoReplyPathNone, nil, nil
		}
		srv, err := r.openGraph(ctx, a)
		if err != nil {
			return model.AutoReplyPathUndecided, nil, err
		}
		return model.AutoReplyPathGraph, srv, nil
	}
	vacation := false
	if a.MailVia == model.MailViaJMAP {
		srv, hasVacation, err := r.openJMAPSieve(ctx, a)
		switch {
		case err == nil:
			return model.AutoReplyPathJMAPSieve, srv, nil
		case !errors.Is(err, errNoSieve):
			return model.AutoReplyPathUndecided, nil, err
		}
		vacation = hasVacation
	}
	waiting, cancel := r.blocks.probing(ctx)
	defer cancel()
	srv, err := r.openManageSieve(waiting, a)
	switch {
	case err == nil:
		return model.AutoReplyPathManageSieve, srv, nil
	case errors.Is(err, errSieveSignIn), !errors.Is(err, errNoSieve):
		// A refused sign-in (a password being put right) decides nothing.
		return model.AutoReplyPathUndecided, nil, err
	}
	if vacation {
		srv, err := r.openVacation(ctx, a)
		if err != nil {
			return model.AutoReplyPathUndecided, nil, err
		}
		return model.AutoReplyPathJMAPVacation, srv, nil
	}
	return model.AutoReplyPathNone, nil, nil
}

// open is the server of a path decided before.
func (r *AutoReplies) open(ctx context.Context, a model.Account, path model.AutoReplyPath) (replyServer, error) {
	switch path {
	case model.AutoReplyPathJMAPSieve:
		srv, _, err := r.openJMAPSieve(ctx, a)
		return srv, err
	case model.AutoReplyPathManageSieve:
		return r.openManageSieve(ctx, a)
	case model.AutoReplyPathJMAPVacation:
		return r.openVacation(ctx, a)
	default:
		return r.openGraph(ctx, a)
	}
}

// sameSetting is whether the server already holds what the owner set.
func sameSetting(held, want model.AutoReplySetting) bool {
	if held.Enabled != want.Enabled {
		return false
	}
	if !want.Enabled {
		return true
	}
	return held.Message == want.Message && held.ExternalMessage == want.ExternalMessage &&
		held.Audience == want.Audience && held.Start.Equal(want.Start) && held.End.Equal(want.End)
}

// replyRefusal is a refusal with the server's reason.
type replyRefusal struct{ reason string }

func (e replyRefusal) Error() string { return "mail: the server refused: " + e.reason }

// replyRefused is errReplyRefused with the server's reason.
func replyRefused(reason string) error {
	return errors.Join(errReplyRefused, replyRefusal{reason: cmp.Or(reason, "refused")})
}

// refusalReason is the server's reason in a refusal.
func refusalReason(err error) string {
	var r replyRefusal
	if errors.As(err, &r) {
		return r.reason
	}
	return "refused"
}
