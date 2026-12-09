// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package mail

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/outwright/outwright-engine/adapters/graph"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// syncerOf is the coordinator's syncer for an account of the harness's server saved with via.
func syncerOf(t *testing.T, via model.MailVia) mailSyncer {
	t.Helper()
	h := newHarness(t)
	h.account.MailVia = via
	must(t, h.store.SaveAccount(ctx(), h.account))
	c, _ := h.coordinator(func(cfg *CoordinatorConfig) {
		cfg.GraphBase = func(model.Account) string { return "https://graph.example.org/v1.0/" }
	})
	must(t, c.AccountsChanged(ctx()))
	s, ok := c.Syncer(h.account.ID)
	if !ok {
		t.Fatal("the account has no syncer")
	}
	return s
}

func TestAGraphAccountGetsAGraphSyncer(t *testing.T) {
	t.Parallel()
	s := syncerOf(t, model.MailViaGraph)
	if _, ok := s.(*GraphSyncer); !ok {
		t.Fatalf("a Graph account's syncer is %T", s)
	}
	if s.Account().MailVia != model.MailViaGraph {
		t.Errorf("the syncer's account %+v", s.Account())
	}
}

func TestAnIMAPAccountStillGetsASyncer(t *testing.T) {
	t.Parallel()
	for _, via := range []model.MailVia{model.MailViaIMAP, ""} {
		if s := syncerOf(t, via); !isIMAPSyncer(s) {
			t.Errorf("%q: the syncer is %T", via, s)
		}
	}
}

func isIMAPSyncer(s mailSyncer) bool {
	_, ok := s.(*Syncer)
	return ok
}

func TestGraphErrorsCodesAndRetry(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		err   error
		code  string
		retry bool
	}{
		{&graph.Error{Kind: graph.KindNet}, "graph.net", true},
		{&graph.Error{Kind: graph.KindToken, Err: errors.New("renewal failed")}, "graph.net", true},
		{graph.ErrThrottled, "graph.throttled", true},
		{&graph.Error{Kind: graph.KindStatus, Status: 503}, "graph.status.503", true},
		{graph.ErrUnauthorized, "graph.unauthorized", false},
		{graph.ErrForbidden, "graph.forbidden", false},
		{graph.ErrNotFound, "graph.not_found", false},
		{&graph.Error{Kind: graph.KindStatus, Status: 400, Code: "ErrorInvalidRequest"}, "graph.status.400", false},
		{graph.ErrDeltaExpired, "graph.delta_expired", false},
		{ErrMailBlocked, "graph.mail_blocked", false},
		{context.Canceled, "cancelled", true},
		{accounts.ErrNeedsSignIn, "needs_sign_in", false},
	} {
		se := asSync(graphErr(c.err))
		if got := se.Code(); got != c.code {
			t.Errorf("%v: code %q, want %q", c.err, got, c.code)
		}
		if got := se.Retryable(); got != c.retry {
			t.Errorf("%s: retryable %v", c.code, got)
		}
		if strings.Contains(se.Error(), "ErrorInvalidRequest") {
			t.Errorf("%s: %q carries the server's code", c.code, se.Error())
		}
	}
}

func TestAGraph401AsksToSignInAgain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.account.MailVia = model.MailViaGraph
	must(t, h.store.SaveAccount(ctx(), h.account))
	c, r := h.coordinator()
	must(t, c.AccountsChanged(ctx()))
	id := h.account.ID
	for _, step := range []struct {
		err  error
		want string
	}{
		{graphErr(graph.ErrUnauthorized), "sign_in_needed"},
		{graphErr(ErrMailBlocked), "error"},
		// The first unreachable in a row is passed over, the second is offline.
		{graphErr(graph.ErrNet), "error"},
		{graphErr(graph.ErrNet), "offline"},
	} {
		c.begin(ctx(), id)
		c.record(ctx(), id, step.err)
		got := r.stateList()
		if last := got[len(got)-1]; last != step.want+":0" {
			t.Errorf("%v: told %s, want %s", step.err, last, step.want)
		}
	}
}
