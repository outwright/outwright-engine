// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package fake

import (
	"context"
	"io"
	"net/http"
	"slices"
	"sync"

	"github.com/outwright/outwright-engine/platform"
)

// Browser records the pages opened. With Visit, it goes to each as a browser whose owner says yes
// would: it follows the page's redirects, on this computer only, back to a sign-in's loopback.
type Browser struct {
	mu     sync.Mutex
	opened []string
	// Err fails every Open, as a system with no browser.
	Err error
	// Visit follows each page opened, in the background.
	Visit bool
	// OnOpen, when set, runs with each page opened, in the background: a test answers the
	// redirect itself.
	OnOpen func(url string)
}

// Open records url and, as set, visits it or hands it to OnOpen.
func (b *Browser) Open(_ context.Context, url string) error {
	if err := platform.CheckWebAddress(url); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Err != nil {
		return b.Err
	}
	b.opened = append(b.opened, url)
	if b.OnOpen != nil {
		go b.OnOpen(url)
	}
	if b.Visit {
		go visit(url)
	}
	return nil
}

// Opened is every page opened so far, in order.
func (b *Browser) Opened() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.opened)
}

// visit goes to url and follows its redirects, each to this computer only.
func visit(url string) {
	c := &http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 10 || platform.CheckWebAddress(r.URL.String()) != nil || r.URL.Scheme != "http" {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	resp, err := c.Get(url)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
}
