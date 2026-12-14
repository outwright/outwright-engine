// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package jmap

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/outwright/outwright-engine/adapters/httpx"
	"github.com/outwright/outwright-engine/model"
)

// notSent is a transport whose every request ended waiting out its server's pause, unsent.
type notSent struct{}

func (notSent) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("%w: %w", httpx.ErrNotSent, context.DeadlineExceeded)
}

// A request that ended while it waited out the server's pause, never sent, is the server asking
// to wait (a 429), never a timeout or a lost connection.
func TestARequestNeverSentIsTheServerAskingToWait(t *testing.T) {
	_, _, err := Open(context.Background(), &http.Client{Transport: notSent{}}, "https://jmap.example.org",
		Auth{User: "jk@example.org", Password: model.NewSecret("pw")})
	var h *HTTPError
	if !errors.As(err, &h) || h.Status != http.StatusTooManyRequests {
		t.Fatalf("a request never sent: %v", err)
	}
	c := &Client{http: &http.Client{Transport: notSent{}}, session: Session{EventSourceURL: "https://jmap.example.org/events"}}
	err = c.Watch(context.Background(), []string{"Email"}, time.Minute, func() {}, func(map[string]string) {})
	if !errors.As(err, &h) || h.Status != http.StatusTooManyRequests {
		t.Fatalf("an event source never opened: %v", err)
	}
}

// cancelledInPause is a transport whose every request ended because its context did, while it
// waited out the server's pause.
type cancelledInPause struct{}

func (cancelledInPause) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("%w: %w", httpx.ErrNotSent, context.Canceled)
}

// A request cancelled while it waited out the server's pause is cancelled, never the server asking
// to wait: a cancel is no throttle.
func TestARequestCancelledInAPauseIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := Open(ctx, &http.Client{Transport: cancelledInPause{}}, "https://jmap.example.org",
		Auth{User: "jk@example.org", Password: model.NewSecret("pw")})
	if !errors.Is(err, ErrCancelled) {
		t.Fatalf("a request cancelled in a pause: %v", err)
	}
}
