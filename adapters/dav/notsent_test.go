// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package dav

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/outwright/outwright-engine/adapters/httpx"
)

// notSent is a transport whose every request ended waiting out its server's pause, unsent.
type notSent struct{}

func (notSent) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("%w: %w", httpx.ErrNotSent, context.DeadlineExceeded)
}

// A request that ended while it waited out the server's pause, never sent, is the server asking
// to wait (a 429), never the network or a cancel.
func TestARequestNeverSentIsTheServerAskingToWait(t *testing.T) {
	c := &Client{HTTP: &http.Client{Transport: notSent{}}}
	_, err := c.Send(context.Background(), "PROPFIND", mustURL(t, "https://dav.example.org/cal/"), nil, nil)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindStatus || e.Status != http.StatusTooManyRequests {
		t.Fatalf("a request never sent: %v", err)
	}
}

// cancelledInPause is a transport whose every request ended because its context did, while it
// waited out the server's pause.
type cancelledInPause struct{}

func (cancelledInPause) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("%w: %w", httpx.ErrNotSent, context.Canceled)
}

// A request cancelled while it waited out the server's pause ends with the cancel, never the
// server asking to wait.
func TestARequestCancelledInAPauseIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &Client{HTTP: &http.Client{Transport: cancelledInPause{}}}
	_, err := c.Send(ctx, "PROPFIND", mustURL(t, "https://dav.example.org/cal/"), nil, nil)
	var e *Error
	if !errors.Is(err, context.Canceled) || (errors.As(err, &e) && e.Kind == KindStatus) {
		t.Fatalf("a request cancelled in a pause: %v", err)
	}
}
