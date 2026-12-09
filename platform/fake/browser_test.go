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

	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
)

func TestTheFakeBrowserRecordsWhatItOpens(t *testing.T) {
	b := &fake.Browser{}
	if err := b.Open(context.Background(), "https://login.example.org/a"); err != nil {
		t.Fatal(err)
	}
	if err := b.Open(context.Background(), "file:///etc/passwd"); !errors.Is(err, platform.ErrNotWebAddress) {
		t.Errorf("a file was opened: %v", err)
	}
	if got := b.Opened(); !slices.Equal(got, []string{"https://login.example.org/a"}) {
		t.Errorf("opened %v", got)
	}
	b.Err = errors.New("no browser")
	if err := b.Open(context.Background(), "https://login.example.org/b"); err == nil || len(b.Opened()) != 1 {
		t.Error("a failing browser opened a page")
	}
}

// A visiting fake browser follows the page's redirect back to this computer, as a sign-in's does.
func TestTheFakeBrowserFollowsTheRedirectBack(t *testing.T) {
	back := make(chan string, 1)
	landing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { back <- r.URL.RawQuery }))
	defer landing.Close()
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, landing.URL+"/?code=c&state=s", http.StatusFound)
	}))
	defer page.Close()
	answered := make(chan string, 1)
	b := &fake.Browser{Visit: true, OnOpen: func(url string) { answered <- url }}
	if err := b.Open(context.Background(), page.URL+"/authorize"); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []chan string{back, answered} {
		if got := wait.Recv(t, "the redirect to be followed", ch); got != "code=c&state=s" && got != page.URL+"/authorize" {
			t.Errorf("got %q", got)
		}
	}
}
