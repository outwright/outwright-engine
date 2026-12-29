// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// The registry of providers, what each says of an address, the attention items, the server
// software read from a greeting, and the sender addresses a source suggests.
func TestProvidersAndSoftware(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)

	if !t.Run("providers are kept in order, once each; an account of a missing provider is kept, not carried", func(t *testing.T) {
		h.fresh(t)
		r := accounts.NewRegistry(accounts.Standard{}, stubProvider{id: "stub", tokens: fixedToken("t")}, stubProvider{id: model.Standard, tokens: fixedToken("x")})
		if got := r.IDs(); !slices.Equal(got, []model.ProviderID{model.Standard, "stub"}) {
			t.Fatalf("IDs = %v", got)
		}
		if own, ok := r.Provider(model.Standard); !ok || own.Tokens() != nil {
			t.Error("the owner's own server renews tokens")
		}
		stub, ok := r.Provider("stub")
		if !ok {
			t.Fatal("the stub is gone")
		}
		if tok, err := stub.Tokens().AccessToken(ctx, model.Account{ID: "a"}, accounts.ResourceMail); err != nil || tok.Reveal() != "t" {
			t.Errorf("token %v", err)
		}
		if _, ok := r.Provider("gone"); ok {
			t.Error("a provider never registered is found")
		}
		gone := h.account
		gone.Provider = "gone"
		if err := h.service.Store.SaveAccount(ctx, gone); err != nil {
			t.Fatal(err)
		}
		if all := h.list(t); len(all) != 1 || h.service.Providers.Carries(all[0]) {
			t.Errorf("a missing provider's account: %+v", all)
		}
		if !h.service.Providers.Carries(h.account) {
			t.Error("the owner's own server is not carried")
		}
	}) {
		return
	}

	if !t.Run("an add needs the own-server provider; an address a provider claims is its, every other the own server's", func(t *testing.T) {
		h.fresh(t)
		own := h.service.Providers
		h.service.Providers = accounts.NewRegistry()
		sessions := len(h.imap.SessionStarts())
		if _, err := h.service.Add(ctx, h.request("secret")); err == nil || len(h.imap.SessionStarts()) != sessions {
			t.Errorf("an account was added without its provider: %v", err)
		}
		h.service.Providers = own

		resolver := &fakes.DoH{}
		s := &accounts.Service{DoH: resolver, Providers: accounts.NewRegistry(accounts.Standard{}, stubProvider{id: "silent"}, claimingProvider{stubProvider{id: "stub"}, "claimed.example"})}
		if got := s.ProviderFor(ctx, "jk@claimed.example"); got != "stub" {
			t.Errorf("a claimed address is %q's", got)
		}
		if s.ProviderFor(ctx, "jk@example.org") != model.Standard || s.ProviderFor(ctx, "not an address") != model.Standard {
			t.Error("an unclaimed address or a non-address is not the own server's")
		}
		if asked := resolver.Asked(); !slices.Equal(asked, []string{"claimed.example", "example.org"}) {
			t.Errorf("asked %v", asked)
		}
		if !s.OwnerKeepsRecords(model.Account{Provider: model.Standard}, "me@example.org") {
			t.Error("the own server's owner cannot keep a record")
		}
		quiet := &accounts.Service{Providers: accounts.NewRegistry(accounts.Standard{}, stubProvider{id: "stub"})}
		if quiet.OwnerKeepsRecords(model.Account{Provider: "stub"}, "me@example.org") || quiet.OwnerKeepsRecords(model.Account{Provider: "missing"}, "me@example.org") {
			t.Error("a provider that does not say, or a missing one, answered yes")
		}
	}) {
		return
	}

	if !t.Run("attention: a look tells only a change, a list before the look keeps it told, a halt ends a look that runs again", func(t *testing.T) {
		src := &switched{}
		reg := accounts.NewRegistry()
		reg.RegisterAttention(src)
		var told []model.AccountID
		a := accounts.NewAttention(reg, func(id model.AccountID) { told = append(told, id) })
		if items := a.Items(ctx, "a1"); items == nil || len(items) != 0 {
			t.Fatalf("items %v, want none and never nil", items)
		}
		a.Look("a1")
		a.Wait()
		if len(told) != 0 {
			t.Fatalf("told %v with nothing changed", told)
		}
		src.set(true)
		a.Look("a1")
		a.Wait()
		a.Look("a1")
		a.Wait()
		if len(told) != 1 || told[0] != "a1" {
			t.Fatalf("told %v, want the one change once", told)
		}
		if items := a.Items(ctx, "a1"); len(items) != 1 || items[0].ID != "test.on" {
			t.Errorf("items %v", items)
		}

		before := &switched{}
		reg2 := accounts.NewRegistry()
		reg2.RegisterAttention(before)
		var told2 []model.AccountID
		b := accounts.NewAttention(reg2, func(id model.AccountID) { told2 = append(told2, id) })
		b.Items(ctx, "a1")
		before.set(true)
		b.Items(ctx, "a1")
		b.Look("a1")
		b.Wait()
		if len(told2) != 1 {
			t.Errorf("told %v, want the change", told2)
		}

		stall := &stalled{asked: make(chan struct{}, 1), release: make(chan struct{}), items: []model.AttentionItem{{ID: "test.on"}}}
		reg3 := accounts.NewRegistry()
		reg3.RegisterAttention(stall)
		var mu sync.Mutex
		var told3 []model.AccountID
		c := accounts.NewAttention(reg3, func(id model.AccountID) { mu.Lock(); told3 = append(told3, id); mu.Unlock() })
		behind := &model.Behind{}
		c.Behind = behind
		c.Look("a1")
		wait.Recv(t, "the look under way", stall.asked)
		if err := behind.Halt(wait.Context(t)); err != nil || !stall.ended.Load() {
			t.Fatalf("the halt did not end the look: %v", err)
		}
		mu.Lock()
		early := len(told3)
		mu.Unlock()
		close(stall.release)
		behind.Open()
		c.Resume()
		c.Wait()
		mu.Lock()
		defer mu.Unlock()
		if early != 0 || len(told3) != 1 {
			t.Errorf("told %d of a failed look, %d after the resume", early, len(told3))
		}
	}) {
		return
	}

	if !t.Run("software: a DAV server names itself, the mail server's is learned at the last connect, a failed check keeps what was learned", func(t *testing.T) {
		h.fresh(t)
		var authorized atomic.Bool
		dav := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authorized.Store(r.Header.Get("Authorization") != "")
			w.Header().Set("Server", "Radicale/3.2.0")
		}))
		t.Cleanup(dav.Close)
		a := h.added(t)
		a.CalDAV = dav.URL + "/dav/"
		if got := h.service.DAVSoftware(ctx, a, accounts.CalDAV); got != "Radicale/3.2.0" || !authorized.Load() || h.service.DAVSoftware(ctx, a, accounts.CardDAV) != "" {
			t.Errorf("calendars %q, with the credential %v", got, authorized.Load())
		}
		off := a
		off.CalDAVOff = true
		if got := h.service.DAVSoftware(ctx, off, accounts.CalDAV); got != "" {
			t.Errorf("a side switched off answered %q", got)
		}

		var asked atomic.Int32
		release := make(chan struct{})
		letGo := sync.OnceFunc(func() { close(release) })
		t.Cleanup(letGo)
		mailID := func(c context.Context) (map[string]string, error) {
			asked.Add(1)
			select {
			case <-release:
			case <-c.Done():
				return nil, c.Err()
			}
			return map[string]string{"name": "Dovecot", "version": "2.3.21"}, nil
		}
		var first accounts.Software
		wait.Returns(t, "the read answered while the server is held", func() { first = h.service.Software(ctx, a, mailID) })
		if first.MailName != "" || !first.Checking || !h.service.Software(ctx, a, mailID).Checking {
			t.Errorf("answered %+v before anything was learned", first)
		}
		letGo()
		h.service.WaitSoftware()
		if got := h.service.Software(ctx, a, mailID); got.Checking || got.MailName != "Dovecot" || got.MailVersion != "2.3.21" {
			t.Errorf("answered %+v, want what the server said", got)
		}
		h.service.WaitSoftware()
		if asked.Load() != 1 {
			t.Errorf("the server was asked %d times", asked.Load())
		}
		moved := a
		moved.IMAP.Host = "mail.example.org"
		if got := h.service.Software(ctx, moved, func(context.Context) (map[string]string, error) { return nil, context.Canceled }); got.MailName != "" {
			t.Errorf("answered %+v for another server", got)
		}
		h.service.WaitSoftware()

		h.service.AfterSoftwareCheckStarts(h.service.WaitSoftware)
		fastEnd := h.added(t)
		if got := h.service.Software(ctx, fastEnd, func(context.Context) (map[string]string, error) { return nil, nil }); !got.Checking {
			t.Errorf("a check that ends at once answered %+v", got)
		}

		held := make(chan struct{})
		answer := sync.OnceFunc(func() { close(held) })
		t.Cleanup(answer)
		slow := func(c context.Context) (map[string]string, error) {
			select {
			case <-held:
			case <-c.Done():
				return nil, c.Err()
			}
			return map[string]string{"name": "Cyrus", "version": "3.8"}, nil
		}
		waited := h.added(t)
		gone, leave := context.WithCancel(ctx)
		h.service.AfterSoftwareCheckStarts(leave)
		wait.Returns(t, "a caller gone stops waiting", func() {
			if got := h.service.SoftwareChecked(gone, waited, slow); got.MailName != "" {
				t.Errorf("answered %+v before the server did", got)
			}
		})
		answer()
		h.service.WaitSoftware()
		held = make(chan struct{})
		answer = sync.OnceFunc(func() { close(held) })
		later := h.added(t)
		h.service.AfterSoftwareCheckStarts(answer)
		wait.Returns(t, "the checked read", func() {
			if got := h.service.SoftwareChecked(ctx, later, slow); got.MailName != "Cyrus" || got.Checking {
				t.Errorf("answered %+v, want what the server said once asked", got)
			}
		})
		h.service.AfterSoftwareCheckStarts(nil)

		var down atomic.Bool
		flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if down.Load() {
				panic(http.ErrAbortHandler)
			}
			w.Header().Set("Server", "Radicale/3.2.0")
		}))
		t.Cleanup(flaky.Close)
		now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
		h.service.Now = func() time.Time { return now }
		t.Cleanup(func() { h.service.Now = nil })
		b := h.added(t)
		b.CalDAV = flaky.URL + "/dav/"
		var learned atomic.Int32
		known := func(context.Context) (map[string]string, error) {
			learned.Add(1)
			return map[string]string{"name": "Dovecot", "version": "2.3.21"}, nil
		}
		h.service.Software(ctx, b, known)
		h.service.WaitSoftware()
		now = now.Add(25 * time.Hour)
		down.Store(true)
		h.service.Software(ctx, b, known)
		h.service.WaitSoftware()
		got := h.service.Software(ctx, b, known)
		h.service.WaitSoftware()
		if got.MailName != "Dovecot" || got.Calendars != "Radicale/3.2.0" {
			t.Errorf("answered %+v, want what was learned before", got)
		}
		before := learned.Load()
		now, _ = now.Add(time.Hour), down.Swap(false)
		h.service.Software(ctx, b, known)
		h.service.WaitSoftware()
		if learned.Load() == before {
			t.Fatal("not asked again an hour after a failed check")
		}
		before = learned.Load()
		now = now.Add(time.Hour)
		h.service.Software(ctx, b, known)
		h.service.WaitSoftware()
		if learned.Load() != before {
			t.Error("asked again an hour after a whole answer")
		}

		behind := &model.Behind{}
		h.service.Behind = behind
		t.Cleanup(func() { h.service.Behind = nil })
		c := h.added(t)
		started := make(chan struct{})
		h.service.Software(ctx, c, func(cx context.Context) (map[string]string, error) {
			close(started)
			wait.Never(cx)
			return nil, cx.Err()
		})
		wait.Recv(t, "the check under way", started)
		if err := behind.Halt(wait.Context(t)); err != nil {
			t.Fatalf("the check outlived the halt: %v", err)
		}
		if _, ok, _ := h.service.Store.AccountSetting(ctx, c.ID, "server_software"); ok {
			t.Error("a check cut short kept something")
		}
	}) {
		return
	}

	if !t.Run("suggested addresses come from the sources, filtered and capped; a JMAP source lists identities once per session", func(t *testing.T) {
		h.fresh(t)
		a := h.added(t)
		if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: "kept@example.org"}, true); err != nil {
			t.Fatal(err)
		}
		found := []model.SenderAddress{{Email: a.Email}, {Email: "KEPT@example.org"}, {Email: "*@example.org"}, {Email: "new@example.org", Name: "New"}, {Email: "new@example.org"}, {Email: "broken\r\n@example.org"}}
		for i := range 60 {
			found = append(found, model.SenderAddress{Email: fmt.Sprintf("n%d@example.org", i)})
		}
		h.service.Sources = []accounts.AddressSource{listing{cannot: true}, listing{found: found, authoritative: true}, listing{}}
		t.Cleanup(func() { h.service.Sources = nil })
		got, authoritative, err := h.service.Suggested(ctx, a.ID)
		if err != nil || !authoritative || len(got) != model.MaxSenderAddresses || got[0] != (model.SenderAddress{Email: "new@example.org", Name: "New"}) || got[1].Email != "n0@example.org" {
			t.Fatalf("suggested %d: %v %v", len(got), authoritative, err)
		}
		for _, src := range []accounts.AddressSource{listing{cannot: true}, failing{}} {
			h.service.Sources = []accounts.AddressSource{src}
			if got, authoritative, err := h.service.Suggested(ctx, a.ID); err != nil || authoritative || len(got) != 0 {
				t.Errorf("a source that cannot say: %+v %v %v", got, authoritative, err)
			}
		}

		var sessions, identities atomic.Int32
		jmap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/.well-known/jmap":
				sessions.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"apiUrl": "http://" + r.Host + "/api", "username": a.User, "primaryAccounts": map[string]string{"urn:ietf:params:jmap:submission": "A"}})
			case "/api":
				identities.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{"Identity/get", map[string]any{"list": []map[string]string{{"email": "info@example.org", "name": "Info"}}}, "0"}}})
			}
		}))
		t.Cleanup(jmap.Close)
		source := &accounts.JMAPSource{Secrets: h.secrets, Host: func(model.Account) string { return jmap.URL }}
		h.service.Sources = []accounts.AddressSource{source}
		for range 3 {
			if got, auth, err := source.Addresses(ctx, a); err != nil || auth || len(got) != 1 || got[0].Email != "info@example.org" {
				t.Fatalf("identities: %+v %v %v", got, auth, err)
			}
		}
		if sessions.Load() != 1 || source.Held() != 1 {
			t.Errorf("discovered %d times, %d held", sessions.Load(), source.Held())
		}
		oauth := a
		oauth.Auth = model.AuthOAuth
		if _, _, err := source.Addresses(ctx, oauth); !errors.Is(err, accounts.ErrCannotSay) {
			t.Errorf("an OAuth account: %v", err)
		}
		if err := h.service.Reset(ctx, a.ID, func(context.Context) error { return nil }); err != nil || source.Held() != 0 {
			t.Errorf("a reset left the account's session held: %v", err)
		}
		if _, _, err := source.Addresses(ctx, a); err != nil || source.Held() != 1 {
			t.Fatal(err)
		}
		if err := h.service.Remove(ctx, a.ID); err != nil || source.Held() != 0 {
			t.Errorf("a removed account's session is still held: %v", err)
		}

		var asked atomic.Int32
		busy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(busy.Close)
		failingSource := &accounts.JMAPSource{Secrets: h.secrets, Host: func(model.Account) string { return busy.URL }}
		b := h.added(t)
		for range 2 {
			_, _, _ = failingSource.Addresses(ctx, b)
		}
		if asked.Load() != int32(2*(retry.Tries+1)) {
			t.Errorf("a failing server was asked %d times, want each time", asked.Load())
		}
		var none atomic.Int32
		missing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { none.Add(1); w.WriteHeader(http.StatusNotFound) }))
		t.Cleanup(missing.Close)
		without := &accounts.JMAPSource{Secrets: h.secrets, Host: func(model.Account) string { return missing.URL }}
		for range 3 {
			if _, _, err := without.Addresses(ctx, b); !errors.Is(err, accounts.ErrCannotSay) {
				t.Fatalf("no JMAP: %v", err)
			}
		}
		if none.Load() != 1 {
			t.Errorf("a server with no JMAP was asked %d times", none.Load())
		}
		gone := &accounts.JMAPSource{Secrets: h.secrets, Host: func(model.Account) string { return "127.0.0.1:1" }}
		if _, _, err := gone.Addresses(ctx, b); !errors.Is(err, accounts.ErrCannotSay) {
			t.Errorf("no JMAP server: %v", err)
		}
	}) {
		return
	}
}
