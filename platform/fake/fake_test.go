// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fake_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
)

var (
	_ platform.Secrets          = (*fake.Secrets)(nil)
	_ platform.SecretsForgetter = (*fake.Secrets)(nil)
	_ platform.Notifier         = (*fake.Notifier)(nil)
	_ platform.Neighbours       = (*fake.Neighbours)(nil)
)

// TestTheFakePlatform is the fake platform the tests stand on, each part taken through what a test
// asks of it: secrets that keep and forget, a notifier that remembers its calls, a browser that
// records and follows, neighbours that are found. Each fails as scripted.
func TestTheFakePlatform(t *testing.T) {
	if !t.Run("secrets are kept, replaced, removed and forgotten", func(t *testing.T) {
		s := &fake.Secrets{}
		if _, ok, err := s.Get("password/nobody"); ok || err != nil {
			t.Fatalf("an absent secret: %v %v", ok, err)
		}
		if err := s.Set("", model.NewSecret("x")); err == nil {
			t.Fatal("an empty key was kept")
		}
		for _, v := range []string{"hunter2", "hunter3"} {
			if err := s.Set("password/a1", model.NewSecret(v)); err != nil {
				t.Fatal(err)
			}
		}
		if v, ok, err := s.Get("password/a1"); err != nil || !ok || v.Reveal() != "hunter3" {
			t.Fatalf("read back %v %v", ok, err)
		}
		if err := s.Set("refresh/a2", model.NewSecret("v")); err != nil {
			t.Fatal(err)
		}
		if err := s.Remove("password/a1"); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := s.Get("password/a1"); ok || err != nil {
			t.Fatalf("a removed secret: %v %v", ok, err)
		}
		if err := s.Remove("password/a1"); err != nil {
			t.Fatalf("removing an absent secret: %v", err)
		}
		if keys := s.Keys(); !slices.Equal(keys, []string{"refresh/a2"}) {
			t.Fatalf("keys %v", keys)
		}
		if err := s.RemoveAll(); err != nil || len(s.Keys()) != 0 {
			t.Fatalf("remove all: %v, left %v", err, s.Keys())
		}
		s.Err = platform.ErrSecretKey
		if _, _, err := s.Get("k"); err == nil {
			t.Fatal("a scripted failure did not fail Get")
		}
		if err := s.Set("k", model.NewSecret("x")); err == nil {
			t.Fatal("a scripted failure did not fail Set")
		}
	}) {
		return
	}

	if !t.Run("a notifier holds a reminder until it is withdrawn, tells its hook and fails as scripted", func(t *testing.T) {
		var seen []string
		n := &fake.Notifier{Before: func(op, id string) { seen = append(seen, op+":"+id) }}
		at := time.Unix(2_000_000_000, 0)
		if err := n.Schedule("outwright.event.1.1", at, "Lunch", "12:00", nil); err != nil {
			t.Fatal(err)
		}
		if err := n.Schedule("outwright.event.1.1", at.Add(time.Minute), "Lunch", "12:01", nil); err != nil {
			t.Fatal(err)
		}
		p := n.Pending()
		if len(p) != 1 || !p["outwright.event.1.1"].At.Equal(at.Add(time.Minute)) || p["outwright.event.1.1"].Body != "12:01" {
			t.Fatalf("a second schedule did not take the first one's place: %+v", p)
		}
		if err := n.Withdraw("outwright.event.1.1"); err != nil {
			t.Fatal(err)
		}
		if err := n.Withdraw("outwright.event.9.9"); err != nil {
			t.Fatalf("withdrawing what is not pending: %v", err)
		}
		if len(n.Pending()) != 0 || len(n.Calls()) != 4 {
			t.Fatalf("pending %+v calls %+v", n.Pending(), n.Calls())
		}
		if want := []string{"schedule:outwright.event.1.1", "schedule:outwright.event.1.1", "withdraw:outwright.event.1.1", "withdraw:outwright.event.9.9"}; !slices.Equal(seen, want) {
			t.Fatalf("hook saw %v", seen)
		}
		n.Err = platform.ErrSecretKey
		if err := n.Schedule("x", time.Now(), "t", "b", nil); err == nil || len(n.Pending()) != 0 {
			t.Fatalf("a scripted failure: %v, pending %v", err, n.Pending())
		}
	}) {
		return
	}

	if !t.Run("a browser records web addresses, follows a redirect when it visits, and fails as scripted", func(t *testing.T) {
		b := &fake.Browser{}
		if err := b.Open(context.Background(), "https://login.example.org/a"); err != nil {
			t.Fatal(err)
		}
		if err := b.Open(context.Background(), "file:///etc/passwd"); !errors.Is(err, platform.ErrNotWebAddress) {
			t.Fatalf("a file was opened: %v", err)
		}
		if got := b.Opened(); !slices.Equal(got, []string{"https://login.example.org/a"}) {
			t.Fatalf("opened %v", got)
		}
		b.Err = errors.New("no browser")
		if err := b.Open(context.Background(), "https://login.example.org/b"); err == nil || len(b.Opened()) != 1 {
			t.Fatal("a failing browser opened a page")
		}

		back := make(chan string, 1)
		landing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { back <- r.URL.RawQuery }))
		defer landing.Close()
		page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, landing.URL+"/?code=c&state=s", http.StatusFound)
		}))
		defer page.Close()
		answered := make(chan string, 1)
		v := &fake.Browser{Visit: true, OnOpen: func(url string) { answered <- url }}
		if err := v.Open(context.Background(), page.URL+"/authorize"); err != nil {
			t.Fatal(err)
		}
		if got := wait.Recv(t, "the redirect to be followed", back); got != "code=c&state=s" {
			t.Fatalf("the sign-in came back with %q", got)
		}
		if got := wait.Recv(t, "the opened address to be told", answered); got != page.URL+"/authorize" {
			t.Fatalf("told %q", got)
		}
	}) {
		return
	}

	t.Run("neighbours are found when advertised before or after the browse, planted ones first, and end with their context", func(t *testing.T) {
		n := &fake.Neighbours{Planted: []platform.Neighbour{{Name: "0123456789ab", Host: "127.0.0.1", Port: 9}}}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		adCtx, endAd := context.WithCancel(ctx)
		if err := n.Advertise(adCtx, "0123456789ab", 4242); err != nil {
			t.Fatal(err)
		}
		if err := n.Advertise(ctx, "other0000000", 4343); err != nil {
			t.Fatal(err)
		}
		found, err := n.Browse(ctx, "0123456789ab")
		if err != nil {
			t.Fatal(err)
		}
		if first := wait.Recv(t, "the planted neighbour", found); first.Port != 9 {
			t.Fatalf("planted first, got %+v", first)
		}
		if second := wait.Recv(t, "the advertised neighbour", found); second != (platform.Neighbour{Name: "0123456789ab", Host: "127.0.0.1", Port: 4242}) {
			t.Fatalf("then the advertised one, got %+v", second)
		}
		later, err := n.Browse(ctx, "abcdefabcdef")
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Advertise(ctx, "abcdefabcdef", 4444); err != nil {
			t.Fatal(err)
		}
		if got := wait.Recv(t, "an advertisement made after the browse", later); got.Port != 4444 {
			t.Fatalf("found %+v", got)
		}

		endAd()
		wait.Until(t, "the advertisement to end with its context", func() bool { return !n.Advertised("0123456789ab") })
		ended, endBrowse := context.WithCancel(context.Background())
		closing, _ := n.Browse(ended, "0123456789ab")
		endBrowse()
		closed := false
		wait.Until(t, "the browse to end with its context", func() bool {
			select {
			case _, ok := <-closing:
				closed = !ok
			default:
			}
			return closed
		})

		boom := errors.New("no network")
		n.Err = boom
		if err := n.Advertise(context.Background(), "x", 1); !errors.Is(err, boom) {
			t.Fatalf("advertise %v", err)
		}
		if _, err := n.Browse(context.Background(), "x"); !errors.Is(err, boom) {
			t.Fatalf("browse %v", err)
		}
	})
}
