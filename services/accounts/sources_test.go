// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/outwright/outwright-engine/adapters/retry"
	"github.com/outwright/outwright-engine/fakes/imapserver"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/services/accounts"
)

// listing is an address source answering found, or that it cannot say.
type listing struct {
	found         []model.SenderAddress
	authoritative bool
	cannot        bool
}

func (l listing) Addresses(context.Context, model.Account) ([]model.SenderAddress, bool, error) {
	if l.cannot {
		return nil, false, accounts.ErrCannotSay
	}
	return l.found, l.authoritative, nil
}

func TestSuggestedFilters(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	ctx := context.Background()
	if err := h.service.AddAddress(ctx, a.ID, model.SenderAddress{Email: "kept@example.org"}, true); err != nil {
		t.Fatal(err)
	}
	found := []model.SenderAddress{{Email: a.Email}, {Email: "KEPT@example.org"}, {Email: "*@example.org"},
		{Email: "new@example.org", Name: "New"}, {Email: "new@example.org"}, {Email: "broken\r\n@example.org"}}
	for i := range 60 {
		found = append(found, model.SenderAddress{Email: fmt.Sprintf("n%d@example.org", i)})
	}
	h.service.Sources = []accounts.AddressSource{listing{cannot: true}, listing{found: found, authoritative: true}, listing{}}
	got, authoritative, err := h.service.Suggested(ctx, a.ID)
	if err != nil || !authoritative {
		t.Fatalf("%v %v", authoritative, err)
	}
	if len(got) != model.MaxSenderAddresses || got[0] != (model.SenderAddress{Email: "new@example.org", Name: "New"}) || got[1].Email != "n0@example.org" {
		t.Fatalf("got %d: %+v", len(got), got[:2])
	}
}

func TestSuggestedNoSource(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	h.service.Sources = []accounts.AddressSource{listing{cannot: true}}
	got, authoritative, err := h.service.Suggested(context.Background(), a.ID)
	if err != nil || authoritative || len(got) != 0 {
		t.Fatalf("%+v %v %v", got, authoritative, err)
	}
}

func TestSuggestedSourceFailureIsNoList(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	h.service.Sources = []accounts.AddressSource{failing{}}
	got, authoritative, err := h.service.Suggested(context.Background(), a.ID)
	if err != nil || authoritative || len(got) != 0 {
		t.Fatalf("%+v %v %v", got, authoritative, err)
	}
}

type failing struct{}

func (failing) Addresses(context.Context, model.Account) ([]model.SenderAddress, bool, error) {
	return nil, false, errors.New("server gone")
}

func TestJMAPSourceListsIdentities(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte(a.User+":"+imapserver.Password)) {
			w.WriteHeader(401)
			return
		}
		switch r.URL.Path {
		case "/.well-known/jmap":
			_ = json.NewEncoder(w).Encode(map[string]any{"apiUrl": "http://" + r.Host + "/api", "username": a.User,
				"primaryAccounts": map[string]string{"urn:ietf:params:jmap:submission": "A"}})
		case "/api":
			_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{"Identity/get",
				map[string]any{"list": []map[string]string{{"email": "info@example.org", "name": "Info"}}}, "0"}}})
		}
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	source := &accounts.JMAPSource{Secrets: h.secrets, Host: func(model.Account) string { return "http://" + u.Host }}
	got, authoritative, err := source.Addresses(context.Background(), a)
	if err != nil || authoritative || !reflect.DeepEqual(got, []model.SenderAddress{{Email: "info@example.org", Name: "Info"}}) {
		t.Fatalf("%+v %v %v", got, authoritative, err)
	}
	oauth := a
	oauth.Auth = model.AuthOAuth
	if _, _, err := source.Addresses(context.Background(), oauth); !errors.Is(err, accounts.ErrCannotSay) {
		t.Fatalf("an OAuth account: %v", err)
	}
	gone := &accounts.JMAPSource{Secrets: h.secrets, Host: func(model.Account) string { return "127.0.0.1:1" }}
	if _, _, err := gone.Addresses(context.Background(), a); !errors.Is(err, accounts.ErrCannotSay) {
		t.Fatalf("no JMAP server: %v", err)
	}
}

// The JMAP server's session is discovered once while the engine runs, not on every suggestion; a
// server with no JMAP is not asked again on every one either.
func TestSuggestDiscoversOncePerSession(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	var sessions atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/jmap":
			sessions.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"apiUrl": "http://" + r.Host + "/api", "username": a.User,
				"primaryAccounts": map[string]string{"urn:ietf:params:jmap:submission": "A"}})
		case "/api":
			_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{"Identity/get",
				map[string]any{"list": []map[string]string{{"email": "info@example.org", "name": "Info"}}}, "0"}}})
		}
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	source := &accounts.JMAPSource{Secrets: h.secrets, Host: func(model.Account) string { return "http://" + u.Host }}
	for range 3 {
		got, _, err := source.Addresses(context.Background(), a)
		if err != nil || len(got) != 1 {
			t.Fatalf("%+v %v", got, err)
		}
	}
	if n := sessions.Load(); n != 1 {
		t.Errorf("the session was discovered %d times", n)
	}

	var asked atomic.Int32
	none := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(none.Close)
	n, _ := url.Parse(none.URL)
	without := &accounts.JMAPSource{Secrets: h.secrets, Host: func(model.Account) string { return "http://" + n.Host }}
	for range 3 {
		if _, _, err := without.Addresses(context.Background(), a); !errors.Is(err, accounts.ErrCannotSay) {
			t.Fatalf("no JMAP: %v", err)
		}
	}
	if k := asked.Load(); k != 1 {
		t.Errorf("a server with no JMAP was asked %d times", k)
	}
}

// A server that could not be reached (offline, or failing for now) is asked again next time: only a
// definite answer of no JMAP is kept.
func TestJMAPSourceAsksAgainAfterAFailure(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	var asked atomic.Int32
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(failing.Close)
	u, _ := url.Parse(failing.URL)
	source := &accounts.JMAPSource{Secrets: h.secrets, Host: func(model.Account) string { return "http://" + u.Host }}
	for range 2 {
		_, _, _ = source.Addresses(context.Background(), a)
	}
	// Each time, the client sends the ask again retry.Tries times before the server's answer is
	// the source's.
	if n := asked.Load(); n != 2*(retry.Tries+1) {
		t.Errorf("a failing server was asked %d times, want each time", n)
	}
	// A server the connection to which fails (offline), then answers.
	var down atomic.Bool
	down.Store(true)
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			panic(http.ErrAbortHandler)
		}
		switch r.URL.Path {
		case "/.well-known/jmap":
			_ = json.NewEncoder(w).Encode(map[string]any{"apiUrl": "http://" + r.Host + "/api", "username": a.User,
				"primaryAccounts": map[string]string{"urn:ietf:params:jmap:submission": "A"}})
		case "/api":
			_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{"Identity/get",
				map[string]any{"list": []map[string]string{{"email": "info@example.org", "name": "Info"}}}, "0"}}})
		}
	}))
	t.Cleanup(flaky.Close)
	f, _ := url.Parse(flaky.URL)
	offline := &accounts.JMAPSource{Secrets: h.secrets, Host: func(model.Account) string { return "http://" + f.Host }}
	_, _, _ = offline.Addresses(context.Background(), a)
	down.Store(false)
	if got, _, err := offline.Addresses(context.Background(), a); err != nil || len(got) != 1 {
		t.Fatalf("after being offline: %+v %v", got, err)
	}
}

// A removed account's JMAP session is let go.
func TestJMAPSourceForgetsARemovedAccount(t *testing.T) {
	h := newHarness(t)
	a := h.added(t)
	var sessions atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/jmap":
			sessions.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"apiUrl": "http://" + r.Host + "/api", "username": a.User,
				"primaryAccounts": map[string]string{"urn:ietf:params:jmap:submission": "A"}})
		case "/api":
			_ = json.NewEncoder(w).Encode(map[string]any{"methodResponses": []any{[]any{"Identity/get",
				map[string]any{"list": []map[string]string{{"email": "info@example.org", "name": "Info"}}}, "0"}}})
		}
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	source := &accounts.JMAPSource{Secrets: h.secrets, Host: func(model.Account) string { return "http://" + u.Host }}
	h.service.Sources = []accounts.AddressSource{source}
	if _, _, err := source.Addresses(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if source.Held() != 1 {
		t.Fatalf("%d sessions held, want the account's", source.Held())
	}
	if err := h.service.Remove(context.Background(), a.ID); err != nil {
		t.Fatal(err)
	}
	if n := source.Held(); n != 0 {
		t.Errorf("%d sessions held after the account was removed", n)
	}
}
