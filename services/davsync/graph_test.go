// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package davsync

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/graphserver"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/mail"
)

// OAuthSyncTests' coordinator tests and GraphContactSyncTests.coordinatorSyncsMicrosoftContacts:
// an OAuth account's mail over XOAUTH2, its calendar and contacts over a fake Graph, all through
// the mail coordinator with this service beside it.

const graphProvider model.ProviderID = "example-oauth"

type graphTokenProvider struct{ tokens *accounts.Tokens }

func (p graphTokenProvider) ID() model.ProviderID         { return graphProvider }
func (p graphTokenProvider) Tokens() accounts.TokenSource { return p.tokens }

// withGraph makes the harness's account an OAuth one whose calendar and contacts are over Graph,
// signed in to a fake token endpoint (nothing held yet: the first sync renews); the fake Graph.
func withGraph(t *testing.T, h *harness) (*graphserver.Server, *oauthserver.Server) {
	t.Helper()
	o := oauthserver.Start(t, oauthserver.Config{})
	client := oauth.Client{Authorize: o.Authorize, Token: o.Token, ClientID: o.ClientID(), Redirect: "http://127.0.0.1:4711/",
		Scopes: []string{"offline_access"}}
	r := oauth.NewRequest()
	signIn, err := client.Exchange(h.ctx, o.IssueCode(oauth.Challenge(r.Verifier), client.Redirect), r.Verifier, client.Scopes)
	h.must(err)
	h.must(h.secrets.Remove(accounts.PasswordKey(h.account.ID)))
	h.must(accounts.KeepSignIn(h.secrets, h.account, signIn))
	tokens := &accounts.Tokens{Secrets: h.secrets,
		Refresher: accounts.OAuthRefresher{Client: client, Scopes: func(accounts.Resource) []string { return client.Scopes }}}
	h.accounts.Providers.Register(graphTokenProvider{tokens: tokens})
	h.account.Auth, h.account.Provider = model.AuthOAuth, graphProvider
	h.account.CalendarVia, h.account.ContactsVia = model.CalendarViaGraph, model.ContactsViaGraph
	h.must(h.store.SaveAccount(h.ctx, h.account))
	// The mail token, then the Graph one (the scripted refresh token is not the fake's own).
	o.Script(oauthserver.Answer("shared-access", "scripted-refresh", 3600), oauthserver.Answer("graph-access", "scripted-refresh", 3600))
	h.imap.AcceptToken("shared-access", "")
	return graphserver.Start(t), o
}

func (h *harness) graphService(base string) *Service {
	return New(Config{Store: h.store, Accounts: h.accounts, Locks: h.locks, Notifier: h.notifier, Events: h.events,
		Now: h.clock.Now, Zone: h.clock.Zone, GraphBases: map[model.ProviderID]string{graphProvider: base}})
}

// coordinatorSyncsAMicrosoftAccount, coordinatorSyncsAMicrosoftCalendar and
// coordinatorSyncsMicrosoftContacts: the mail, the calendar and the contacts all come in, with
// no error, and neither CalDAV nor CardDAV is asked.
func TestTheCoordinatorSyncsAnOAuthAccountsMailCalendarAndContactsOverGraph(t *testing.T) {
	h := newHarness(t)
	h.imap.Deliver([]byte("From: bo@example.org\r\nTo: jk@example.org\r\nSubject: via the coordinator\r\nDate: Thu, 05 Nov 2026 10:00:00 +0000\r\n\r\nHi\r\n"), "INBOX")
	g, _ := withGraph(t, h)
	home := g.AddCalendar(graphserver.Calendar{Name: "Calendar", Default: true})
	start := fixedNow.Add(24 * time.Hour).UTC()
	event, _ := json.Marshal(map[string]any{"subject": "Lunch",
		"start": map[string]any{"dateTime": start.Format("2006-01-02T15:04:05"), "timeZone": "UTC"},
		"end":   map[string]any{"dateTime": start.Add(time.Hour).Format("2006-01-02T15:04:05"), "timeZone": "UTC"}})
	g.PutEvent(event, home)
	contact, _ := json.Marshal(map[string]any{"givenName": "Via", "surname": "Coordinator"})
	g.Put(contact, "")
	c := h.coordinator(h.graphService(g.URL))
	c.RefreshAll(h.ctx)
	if err := c.LastError(h.account.ID); err != nil {
		t.Fatalf("last error %v", err)
	}
	inbox, err := h.store.Folders(h.ctx, h.account.ID)
	h.must(err)
	subjects := 0
	for _, f := range inbox {
		if f.Kind == model.FolderInbox {
			index, err := h.store.FolderIndexRange(h.ctx, f.ID, 1, math.MaxUint32, math.MaxInt)
			h.must(err)
			subjects = len(index)
		}
	}
	held := h.occurrences(fixedNow, fixedNow.AddDate(0, 0, 30))
	contacts, err := storedContacts(h.ctx, h.store)
	h.must(err)
	if subjects != 1 || len(held) != 1 || held[0].Occurrence.Details.Title != "Lunch" || len(contacts) != 1 || contacts[0].Details.Name() != "Via Coordinator" {
		t.Errorf("%d in the Inbox, %d events, %d contacts", subjects, len(held), len(contacts))
	}
	if len(h.caldav.Requests()) != 0 || len(h.carddav.Requests()) != 0 {
		t.Errorf("CalDAV %d, CardDAV %d", len(h.caldav.Requests()), len(h.carddav.Requests()))
	}
}

// A Graph sign-in gone is the account's "needs sign-in", as the mail coordinator records it.
func TestAGraphSignInGoneIsTheAccountsNeedsSignIn(t *testing.T) {
	h := newHarness(t, options{noCalDAV: true, noCardDAV: true})
	g, _ := withGraph(t, h)
	g.AddCalendar(graphserver.Calendar{Name: "Calendar"})
	g.SetAcceptedTokens([]string{})
	err := h.graphService(g.URL).Refresh(h.ctx, h.account)
	if !errors.Is(err, mail.ErrNeedsSignIn) {
		t.Fatalf("err = %v", err)
	}
}

// Graph's own failure is the account's error by its Graph code.
func TestAGraphFailureIsTheAccountsErrorByItsCode(t *testing.T) {
	h := newHarness(t, options{noCalDAV: true, noCardDAV: true})
	g, _ := withGraph(t, h)
	for range lasting(429) {
		g.FailNext(429)
	}
	err := h.graphService(g.URL).Refresh(h.ctx, h.account)
	var se *mail.SyncError
	if !errors.As(err, &se) || se.Code() != "graph.throttled" {
		t.Fatalf("err = %v", err)
	}
}

// The calendar's Graph failure is the account's error by its Graph code too.
func TestAGraphCalendarFailureIsTheAccountsErrorByItsCode(t *testing.T) {
	h := newHarness(t, options{noCalDAV: true, noCardDAV: true})
	g, _ := withGraph(t, h)
	h.account.ContactsVia = model.ContactsViaCardDAV
	h.must(h.store.SaveAccount(h.ctx, h.account))
	for range lasting(429) {
		g.FailNext(429)
	}
	err := h.graphService(g.URL).Refresh(h.ctx, h.account)
	var se *mail.SyncError
	if !errors.As(err, &se) || se.Code() != "graph.throttled" {
		t.Fatalf("err = %v", err)
	}
}

// An account over Graph whose provider has no Graph address in this build syncs nothing there.
func TestAGraphAccountWithoutAGraphAddressSyncsNothing(t *testing.T) {
	h := newHarness(t, options{noCalDAV: true, noCardDAV: true})
	g, _ := withGraph(t, h)
	if err := h.service().Refresh(h.ctx, h.account); err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(g.Requests()) != 0 {
		t.Errorf("%d requests", len(g.Requests()))
	}
}
