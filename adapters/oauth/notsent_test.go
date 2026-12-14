// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package oauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/model"
)

// notSent is a transport whose every request ended waiting out its server's pause, unsent.
type notSent struct{}

func (notSent) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("%w: %w", httpx.ErrNotSent, context.DeadlineExceeded)
}

// A token request that ended while it waited out the endpoint's pause, never sent, is the endpoint
// asking to wait (a 429), never an endpoint out of reach.
func TestATokenRequestNeverSentIsTheEndpointAskingToWait(t *testing.T) {
	c := Client{Token: "https://login.example.org/token", ClientID: "client", HTTP: &http.Client{Transport: notSent{}}}
	_, err := c.Refresh(context.Background(), model.NewSecret("refresh"), nil)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindHTTP || e.Status != http.StatusTooManyRequests {
		t.Fatalf("a token request never sent: %v", err)
	}
}

// cancelledInPause is a transport whose every request ended because its context did, while it
// waited out the endpoint's pause.
type cancelledInPause struct{}

func (cancelledInPause) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("%w: %w", httpx.ErrNotSent, context.Canceled)
}

// A token request cancelled while it waited out the endpoint's pause is no endpoint asking to wait.
func TestATokenRequestCancelledInAPauseIsNoThrottle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := Client{Token: "https://login.example.org/token", ClientID: "client", HTTP: &http.Client{Transport: cancelledInPause{}}}
	_, err := c.Refresh(ctx, model.NewSecret("refresh"), nil)
	var e *Error
	if !errors.As(err, &e) || e.Kind == KindHTTP {
		t.Fatalf("a token request cancelled in a pause: %v", err)
	}
}
