// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package relay

import (
	"errors"
	"fmt"
)

// Why a push operation failed. No error carries a secret or a URL path.
var (
	ErrLimit       = errors.New("relay: subscription limit reached")
	ErrRateLimited = errors.New("relay: rate limited")
	ErrMalformed   = errors.New("relay: malformed answer")
	// ErrNotSent is a request refused here before anything was sent (an id or a path that is no
	// base64url segment, a request that cannot be built): no answer of the relay's, so never its
	// fault.
	ErrNotSent   = errors.New("relay: the request was not sent")
	ErrTransport = errors.New("relay: unreachable")
	ErrCrypto    = errors.New("relay: push cryptography failed")
	// ErrRefused is the relay's 403, or its 401 of the app's proof (DPoP): it does not take the app.
	ErrRefused = errors.New("relay: the app was refused")
	ErrTimeout = errors.New("relay: timed out")
)

// HTTPError is a status the relay answered that no other error names.
type HTTPError struct{ Status int }

func (e *HTTPError) Error() string { return fmt.Sprintf("relay: answered HTTP %d", e.Status) }
