// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package calendar

import (
	"net/http"
	"sync"

	"github.com/outwright/outwright-engine/adapters/retry"
)

// writes counts the requests that change something on the server, and those of them asked as
// requests that can wait (retry.Paced).
type writes struct {
	mu           sync.Mutex
	sent, spaced int
}

func (w *writes) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.Method {
	case http.MethodPut, http.MethodPost, http.MethodPatch, http.MethodDelete:
		w.mu.Lock()
		w.sent++
		if retry.IsPaced(r.Context()) {
			w.spaced++
		}
		w.mu.Unlock()
	}
	return http.DefaultTransport.RoundTrip(r)
}

func (w *writes) counted() (sent, spaced int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sent, w.spaced
}
