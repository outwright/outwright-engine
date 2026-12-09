// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The senders the owner always downloads pictures from are kept, each once, listed in order, and
// go again when removed; a message's sender is allowed by its address or by its domain.
func TestPictureSendersAreKeptAndMatched(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "outwright.db")
	s := open(t, path)
	for _, entry := range []string{"news@shop.example", "example.org", "example.org"} {
		if err := s.AllowPictures(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.PictureSenders(ctx)
	if err != nil || !slices.Equal(got, []string{"example.org", "news@shop.example"}) {
		t.Fatalf("listed %q %v", got, err)
	}
	for names, want := range map[string]bool{
		"bo@example.org":              true,
		"news@shop.example":           true,
		"eva@shop.example":            false,
		"bo@sub.example.org":          false,
		"bo@evilexample.org":          false,
		"bo@example.org.evil.example": false,
		"":                            false,
	} {
		// Each vouched for by the owner's server for its own From domain.
		_, domain, _ := strings.Cut(names, "@")
		if allowed, err := s.PicturesAllowed(ctx, names, domain); err != nil || allowed != want {
			t.Errorf("%q: %v %v", names, allowed, err)
		}
	}
	// Unvouched, the domain allows nothing, while an address still does; vouched for another
	// domain neither.
	for from, want := range map[string]bool{"bo@example.org": false, "news@shop.example": true} {
		if allowed, _ := s.PicturesAllowed(ctx, from, ""); allowed != want {
			t.Errorf("unvouched %q: %v", from, allowed)
		}
	}
	if allowed, _ := s.PicturesAllowed(ctx, "bo@example.org", "shop.example"); allowed {
		t.Error("vouched for another domain, the domain allows")
	}
	if err := s.ForgetPictures(ctx, "example.org"); err != nil {
		t.Fatal(err)
	}
	if err := s.ForgetPictures(ctx, "never.example"); err != nil {
		t.Errorf("forgetting one not kept: %v", err)
	}
	if allowed, _ := s.PicturesAllowed(ctx, "bo@example.org", "example.org"); allowed {
		t.Error("removed, the domain still allows")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	again := open(t, path)
	if got, err := again.PictureSenders(ctx); err != nil || !slices.Equal(got, []string{"news@shop.example"}) {
		t.Errorf("opened again, listed %q %v", got, err)
	}
}

// The list is capped: one more than it holds is refused, and nothing is added.
func TestPictureSendersAreCapped(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO picture_sender (sender) SELECT 'd' || i || '.example' FROM n`, MaxPictureSenders); err != nil {
		t.Fatal(err)
	}
	if err := s.AllowPictures(ctx, "one.more.example"); !errors.Is(err, ErrPictureSendersFull) {
		t.Errorf("one over the cap: %v", err)
	}
	if err := s.AllowPictures(ctx, "d1.example"); err != nil {
		t.Errorf("one already kept: %v", err)
	}
	if got, _ := s.PictureSenders(ctx); len(got) != MaxPictureSenders {
		t.Errorf("%d kept", len(got))
	}
}

// An entry a later rule refuses (a domain now told shared, text no longer read as a sender) still
// goes when removed, and allows nothing while it is there.
func TestAnEntryALaterRuleRefusesAllowsNothingAndGoes(t *testing.T) {
	ctx := context.Background()
	s := open(t, filepath.Join(t.TempDir(), "outwright.db"))
	for _, stale := range []string{"gmail.com", "co.uk", "bo\u200b@example.org"} {
		if _, err := s.db.Exec(`INSERT INTO picture_sender (sender) VALUES (?)`, stale); err != nil {
			t.Fatal(err)
		}
	}
	for _, from := range []string{"bo@gmail.com", "anna@example.co.uk"} {
		_, domain, _ := strings.Cut(from, "@")
		if allowed, err := s.PicturesAllowed(ctx, from, domain); err != nil || allowed {
			t.Errorf("%q allowed %v %v", from, allowed, err)
		}
	}
	for _, sender := range []string{" Gmail.COM ", "co.uk", "bo\u200b@example.org"} {
		if err := s.ForgetPictures(ctx, sender); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := s.PictureSenders(ctx); err != nil || len(got) != 0 {
		t.Errorf("left %q %v", got, err)
	}
}
