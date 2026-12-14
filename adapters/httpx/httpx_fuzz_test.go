// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

//go:build fuzz

package httpx

import (
	"testing"
)

func FuzzIsLoopback(f *testing.F) {
	isLoopbackSeeds(f, func(host string) { f.Add(host) })
	f.Fuzz(checkIsLoopback)
}

func FuzzRetryAfter(f *testing.F) {
	retryAfterSeeds(f, func(value string) { f.Add(value) })
	f.Fuzz(checkRetryAfter)
}
