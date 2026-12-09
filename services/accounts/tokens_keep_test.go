// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package accounts_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/oauth"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/services/accounts"
)

// slowWrites holds every write until released.
type slowWrites struct {
	*fake.Secrets
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *slowWrites) Set(key string, v model.Secret) error {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return s.Secrets.Set(key, v)
}

// A keychain slow to keep one account's rotated refresh token holds up no other account's token
// already held.
func TestSlowKeychainDoesNotBlockCachedTokens(t *testing.T) {
	secrets := &slowWrites{Secrets: &fake.Secrets{}, entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(secrets.release) })
	t.Cleanup(release)
	renewing, held := loopbackAccount(), loopbackAccount()
	if err := accounts.KeepSecret(secrets.Secrets, accounts.RefreshKey(renewing.ID), renewing, model.NewSecret("refresh-0")); err != nil {
		t.Fatal(err)
	}
	s := &accounts.Tokens{Secrets: secrets, Refresher: &resourceRefresher{}}
	s.Hold(held.ID, accounts.ResourceMail, oauth.Tokens{Access: model.NewSecret("held"), Expires: time.Now().Add(time.Hour)})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.AccessToken(context.Background(), renewing, accounts.ResourceMail)
	}()
	wait.Recv(t, "the rotated refresh token's write under way", secrets.entered)
	// The write is still held: the held token is answered all the same.
	var got model.Secret
	wait.Returns(t, "the held token answered while the keychain write is held", func() {
		got = token(t, s, held, accounts.ResourceMail)
	})
	if got.Reveal() != "held" {
		t.Fatalf("token %q", got.Reveal())
	}
	release()
	wait.Recv(t, "the renewal's end", done)
}

// recordingRefresher is resourceRefresher, noting the refresh token each renewal was given.
type recordingRefresher struct {
	resourceRefresher
	mu    sync.Mutex
	given []string
}

func (r *recordingRefresher) Refresh(ctx context.Context, refresh model.Secret, res accounts.Resource) (oauth.Tokens, error) {
	r.mu.Lock()
	r.given = append(r.given, refresh.Reveal())
	r.mu.Unlock()
	return r.resourceRefresher.Refresh(ctx, refresh, res)
}

// A rotated refresh token the keychain would not keep is not lost: the failure is said, and the
// next renewal redeems the rotated token, not the one the server replaced.
func TestAFailedKeepHoldsTheRotatedRefreshToken(t *testing.T) {
	secrets := &failingWrites{Secrets: &fake.Secrets{}}
	id := loopbackAccount()
	if err := accounts.KeepSecret(secrets.Secrets, accounts.RefreshKey(id.ID), id, model.NewSecret("refresh-0")); err != nil {
		t.Fatal(err)
	}
	r := &recordingRefresher{}
	s := &accounts.Tokens{Secrets: secrets, Refresher: r}
	secrets.failNext.Store(true)
	if _, err := s.AccessToken(context.Background(), id, accounts.ResourceMail); !errors.Is(err, errLocked) {
		t.Fatalf("err = %v", err)
	}
	token(t, s, id, accounts.ResourceMail)
	r.mu.Lock()
	given := r.given
	r.mu.Unlock()
	if len(given) != 2 || given[1] != "refresh-1" {
		t.Fatalf("renewed with %v", given)
	}
	if kept, _, _ := accounts.ReadSecret(secrets, accounts.RefreshKey(id.ID), id); kept.Reveal() != "refresh-2" {
		t.Errorf("kept %q", kept.Reveal())
	}
}
