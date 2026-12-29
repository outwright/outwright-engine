// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package managesieve

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/outwright/outwright-engine/fakes/sieveserver"
	"github.com/outwright/outwright-engine/model"
)

// TestManageSieveSession is a session with a fake ManageSieve server: its encryption required, the
// four ways of signing in, and a script put, activated, read and removed.
func TestManageSieveSession(t *testing.T) {
	ctx := context.Background()
	if !t.Run("a script is checked, put, activated, listed, read and deleted", func(t *testing.T) {
		s := start(t, sieveserver.Options{Sieve: []string{"fileinto", "special-use", "vacation"}})
		c := signedIn(t, s)
		caps := c.Capabilities()
		if !slices.Contains(caps.Sieve, "fileinto") || !slices.Contains(caps.Sieve, "special-use") || !slices.Contains(caps.SASL, "PLAIN") {
			t.Fatalf("capabilities after STARTTLS: %+v", caps)
		}
		script := "require \"fileinto\";\r\n# \"quoted\" {3}\r\nkeep;\r\n"
		if err := c.CheckScript(ctx, script); err != nil {
			t.Fatal(err)
		}
		if err := c.PutScript(ctx, "outwright", script); err != nil {
			t.Fatal(err)
		}
		if err := c.SetActive(ctx, "outwright"); err != nil || s.Active(user) != "outwright" {
			t.Fatalf("activate: %v, active %q", err, s.Active(user))
		}
		if list, err := c.ListScripts(ctx); err != nil || !slices.Equal(list, []Script{{Name: "outwright", Active: true}}) {
			t.Fatalf("ListScripts = %+v, %v", list, err)
		}
		if got, err := c.GetScript(ctx, "outwright"); err != nil || got != script {
			t.Fatalf("GetScript = %q, %v", got, err)
		}
		if err := c.SetActive(ctx, ""); err != nil {
			t.Fatal(err)
		}
		if err := c.DeleteScript(ctx, "outwright"); err != nil {
			t.Fatal(err)
		}
		var refused *Refused
		if _, ok := s.Script(user, "outwright"); ok {
			t.Fatal("the script is still on the server")
		}
		if _, err := c.GetScript(ctx, "outwright"); !errors.As(err, &refused) || refused.Code != "NONEXISTENT" {
			t.Fatalf("GetScript of a deleted script: %v", err)
		}
	}) {
		return
	}

	if !t.Run("STARTTLS is required, and a refused check or login changes nothing", func(t *testing.T) {
		if _, err := connect(t, start(t, sieveserver.Options{NoStartTLS: true})); !errors.Is(err, ErrNoStartTLS) {
			t.Fatalf("no STARTTLS offered: %v", err)
		}
		s := start(t, sieveserver.Options{RefuseCheck: true})
		s.SetScript(user, "own", "keep;", true)
		c := signedIn(t, s)
		var refused *Refused
		if err := c.CheckScript(ctx, "bad"); !errors.As(err, &refused) {
			t.Fatalf("CheckScript of a refused script: %v", err)
		}
		if err := c.PutScript(ctx, "own", "bad"); !errors.As(err, &refused) {
			t.Fatalf("PutScript of a refused script: %v", err)
		}
		if got, _ := s.Script(user, "own"); got != "keep;" || s.Active(user) != "own" {
			t.Fatalf("the server changed: %q, active %q", got, s.Active(user))
		}
		bad, err := connect(t, start(t, sieveserver.Options{}))
		if err != nil {
			t.Fatal(err)
		}
		if err := bad.AuthenticatePlain(ctx, user, model.NewSecret("wrong")); !errors.Is(err, ErrAuth) {
			t.Fatalf("a wrong password: %v", err)
		}
	}) {
		return
	}

	t.Run("signing in with a token", func(t *testing.T) {
		s := start(t, sieveserver.Options{Users: map[string]string{user: "token"}})
		c, err := connect(t, s)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.AuthenticateXOAuth2(ctx, user, model.NewSecret("wrong")); !errors.Is(err, ErrAuth) {
			t.Fatalf("a refused XOAUTH2 token: %v", err)
		}
		if err := c.AuthenticateXOAuth2(ctx, user, model.NewSecret("token")); err != nil {
			t.Fatalf("the right XOAUTH2 token: %v", err)
		}
		if _, err := c.ListScripts(ctx); err != nil {
			t.Fatal(err)
		}
		b, err := connect(t, s)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.AuthenticateOAuthBearer(ctx, user, "127.0.0.1", s.Port(), model.NewSecret("wrong")); !errors.Is(err, ErrAuth) {
			t.Fatalf("a refused OAUTHBEARER token: %v", err)
		}
		if err := b.AuthenticateOAuthBearer(ctx, user, "127.0.0.1", s.Port(), model.NewSecret("token")); err != nil {
			t.Fatalf("the right OAUTHBEARER token: %v", err)
		}
		if _, err := b.ListScripts(ctx); err != nil {
			t.Fatal(err)
		}
		attempts := s.TokenAttempts()
		if last := attempts[len(attempts)-1]; last.Host != "127.0.0.1" || last.Port != strconv.Itoa(int(s.Port())) || !last.Accepted {
			t.Fatalf("sign-ins on the server: %+v", attempts)
		}
	})
}
