// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build unix

package compose_test

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/compose"
	"github.com/outwright/outwright-engine/fakes/oauthserver"
	"github.com/outwright/outwright-engine/fakes/wait"
	"github.com/outwright/outwright-engine/model"
	"github.com/outwright/outwright-engine/platform"
	"github.com/outwright/outwright-engine/platform/fake"
	"github.com/outwright/outwright-engine/protocol"
	"github.com/outwright/outwright-engine/services/accounts"
	"github.com/outwright/outwright-engine/services/accounts/accountstest"
)

// A sign-in waiting on the owner in the browser (the phone's owner gone to an authenticator app)
// is neither waited for nor cancelled by a suspension: its loopback listener stays, and the
// redirect after the resume signs the account in.
func TestASignInWaitingOnTheBrowserSurvivesSuspend(t *testing.T) {
	server := oauthserver.Start(t, oauthserver.Config{Address: "bo@example.net"})
	opened := make(chan string, 1)
	browser := &fake.Browser{OnOpen: func(url string) { opened <- url }}
	r := startEngineWith(t, &fake.Alert{Allow: true}, func(o *compose.Options) {
		o.Platform.Browser = browser
		o.Providers = func(secrets platform.Secrets) []accounts.Provider {
			return []accounts.Provider{accountstest.New(secrets, accountstest.Options{
				ID: "browser-test", Authorize: server.Authorize, Token: server.Token, ClientID: server.ClientID(),
				IMAP:   model.Endpoint{Host: "127.0.0.1", Port: 1, Security: "plain-loopback"},
				SMTP:   model.Endpoint{Host: "127.0.0.1", Port: 1, Security: "plain-loopback"},
				Domain: "example.net",
			})}
		}
	})
	answered := make(chan protocol.Event, 1)
	go func() {
		ev, _ := r.client.Run(context.Background(), protocol.CommandRequest{Command: "accounts.signin",
			Params: map[string]string{"email": "bo@example.net"}}, nil)
		answered <- ev
	}()
	page := wait.Recv(t, "the browser to open", opened)
	waiting := func() bool {
		jobs, err := r.client.Jobs(context.Background())
		return err == nil && len(jobs) == 1 && jobs[0].State == protocol.JobWaiting
	}
	wait.Until(t, "the sign-in to wait on the owner", waiting)
	// The suspension's deadline is far past the test's wait: one that waited for the sign-in would
	// run the wait out.
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(2*wait.Limit))
	wait.Returns(t, "the suspension", func() {
		if err := r.engine.Suspend(ctx); err != nil {
			t.Errorf("suspend: %v", err)
		}
	})
	cancel()
	// What the suspension cancels has ended by its return: the sign-in still waits.
	select {
	case ev := <-answered:
		t.Fatalf("the sign-in ended at the suspension: %+v", ev)
	default:
	}
	if err := r.engine.Resume(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !waiting() {
		jobs, err := r.client.Jobs(context.Background())
		t.Fatalf("after the suspension, the sign-in no longer waits on the owner: %+v %v", jobs, err)
	}
	resp, err := http.Get(page)
	if err != nil {
		t.Fatalf("the redirect after the resume: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if ev := wait.Recv(t, "the sign-in's answer after the resume", answered); ev.Type != protocol.TypeResult {
		t.Fatalf("after the resume: %+v", ev)
	}
}
