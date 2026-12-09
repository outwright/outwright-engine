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
	ErrTransport   = errors.New("relay: unreachable")
	ErrCrypto      = errors.New("relay: push cryptography failed")
	ErrAttest      = errors.New("relay: device attestation failed")
	ErrTimeout     = errors.New("relay: timed out")
)

// HTTPError is a status the relay answered that no other error names.
type HTTPError struct{ Status int }

func (e *HTTPError) Error() string { return fmt.Sprintf("relay: answered HTTP %d", e.Status) }
