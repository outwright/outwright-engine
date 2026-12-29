// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package push

import (
	"context"
	"errors"

	"github.com/outwright/outwright-engine/model"
)

// State is an account's push as the push broadcast tells it.
type State string

const (
	// StatePending: the owner's wish is on its way.
	StatePending State = "pending"
	// StateOn: push is on.
	StateOn State = "on"
	// StateOff: push is off.
	StateOff State = "off"
	// StateFailed: the wish failed, with the failure's code (Code) when it has one.
	StateFailed State = "failed"
)

// StateChange is one account's push changed: what Config.Told is told.
type StateChange struct {
	Account model.AccountID
	State   State
	// Code is a failure's push code (Code), "" for none.
	Code string
}

// wish is the owner's last wish for an account's push, kept while it is carried out.
type wish struct {
	account model.Account
	on      bool
	// asked counts the wishes for the account: one carried out while a newer came is carried out
	// again.
	asked int
}

// Want keeps the owner's wish for the account's push (on or off), tells it is on its way and
// returns: the switch is carried out behind the answer, a newer wish for the account taking the
// place of one not yet carried out, and how it ended is told (Config.Told).
func (s *Service) Want(ctx context.Context, a model.Account, on bool) {
	s.mu.Lock()
	w, running := s.wishes[a.ID]
	if !running {
		w = &wish{}
		s.wishes[a.ID] = w
	}
	w.account, w.on = a, on
	w.asked++
	delete(s.awaitingToken, a.ID)
	s.mu.Unlock()
	s.tell(a.ID, StatePending, nil)
	if running {
		return
	}
	if !s.later(ctx, func(ctx context.Context) { s.fulfil(ctx, a.ID) }) {
		s.mu.Lock()
		delete(s.wishes, a.ID)
		if s.quit.Err() == nil {
			// Nothing runs behind the answers while the engine is suspended: it is carried out at the
			// return, and stays on its way until then.
			s.cut[a.ID] = cutWish{account: a, on: on}
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		s.tell(a.ID, StateFailed, nil)
	}
}

// fulfil carries out the account's wish, again while a newer one came meanwhile, and tells how
// the last ended.
func (s *Service) fulfil(ctx context.Context, account model.AccountID) {
	for {
		s.mu.Lock()
		w := s.wishes[account]
		a, on, asked := w.account, w.on, w.asked
		s.mu.Unlock()
		var err error
		if on {
			err = s.Enable(ctx, a)
		} else {
			err = s.Disable(ctx, account)
		}
		s.mu.Lock()
		done := w.asked == asked || ctx.Err() != nil
		if done {
			delete(s.wishes, account)
			if err != nil && ctx.Err() != nil && s.quit.Err() == nil {
				// A suspension cut it short: carried out again at the return, still on its way.
				s.cut[account] = cutWish{account: w.account, on: w.on}
				s.mu.Unlock()
				return
			}
			if on && errors.Is(err, ErrNoDeviceToken) {
				// Carried out again once this launch's token comes (SetDeviceToken).
				s.awaitingToken[account] = a
			}
		}
		s.mu.Unlock()
		if done {
			s.tellResult(account, on, err)
			return
		}
	}
}

// wishesAwaitingToken carries out again the wishes that failed for want of this launch's token,
// now that it came.
func (s *Service) wishesAwaitingToken(ctx context.Context) {
	s.mu.Lock()
	waiting := s.awaitingToken
	s.awaitingToken = map[model.AccountID]model.Account{}
	s.mu.Unlock()
	for _, a := range waiting {
		s.Want(ctx, a, true)
	}
}

// later runs work behind the owner's call, as the engine's background work (Config.Behind), which
// Close ends and waits for; false (nothing run) while the service closes or the engine is
// suspended.
func (s *Service) later(ctx context.Context, work func(context.Context)) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	s.background.Add(1)
	started := s.cfg.Behind.Go(ctx, func(ctx context.Context) {
		defer s.background.Done()
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		defer context.AfterFunc(s.quit, stop)()
		work(ctx)
	})
	if !started {
		s.background.Done()
	}
	return started
}

// tellResult tells how carrying out a wish ended.
func (s *Service) tellResult(account model.AccountID, on bool, err error) {
	switch {
	case err != nil:
		s.tell(account, StateFailed, err)
	case on:
		s.tell(account, StateOn, nil)
	default:
		s.tell(account, StateOff, nil)
	}
}

// tell tells Config.Told of the account's push, with err's code for a failure.
func (s *Service) tell(account model.AccountID, state State, err error) {
	if s.cfg.Told == nil {
		return
	}
	s.cfg.Told(StateChange{Account: account, State: state, Code: Code(err)})
}

// Resume carries out again the wishes a suspension cut short (fulfil, Want): each is on its way
// still, and its result is told as it ends.
func (s *Service) Resume(ctx context.Context) {
	s.mu.Lock()
	cut := s.cut
	s.cut = map[model.AccountID]cutWish{}
	s.mu.Unlock()
	for id, w := range cut {
		s.mu.Lock()
		_, newer := s.wishes[id]
		s.mu.Unlock()
		if !newer {
			s.Want(ctx, w.account, w.on)
		}
	}
}

// cutWish is a wish a suspension cut short, carried out again at the return (Resume).
type cutWish struct {
	account model.Account
	on      bool
}
