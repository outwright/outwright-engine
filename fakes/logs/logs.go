// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

// Package logs gives tests a slog handler that counts the failures logged: the records at a level
// or above that carry an error attribute. A test counts what was logged, never its wording; an
// error attribute logged as an error value is matched by errors.Is (Matching).
package logs

import (
	"context"
	"errors"
	"log/slog"
	"sync"
)

// Failures counts the records at Level or above carrying an attribute named "error".
type Failures struct {
	Level slog.Level

	mu   sync.Mutex
	n    int
	errs []error
}

// New is a counter of the failures logged at warn or above.
func New() *Failures { return &Failures{Level: slog.LevelWarn} }

// Logger is a logger whose records f counts.
func (f *Failures) Logger() *slog.Logger { return slog.New(&handler{f: f}) }

// Count is how many failures were logged so far.
func (f *Failures) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

// Matching is how many failures were logged with an error value that errors.Is target.
func (f *Failures) Matching(target error) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, err := range f.errs {
		if errors.Is(err, target) {
			n++
		}
	}
	return n
}

type handler struct {
	f        *Failures
	hasError bool
}

func (h *handler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.f.Level }

func (h *handler) Handle(_ context.Context, r slog.Record) error {
	if r.Level < h.f.Level {
		return nil
	}
	found := h.hasError
	var logged error
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "error" {
			found = true
			logged, _ = a.Value.Any().(error)
			return false
		}
		return true
	})
	if found {
		h.f.mu.Lock()
		h.f.n++
		if logged != nil {
			h.f.errs = append(h.f.errs, logged)
		}
		h.f.mu.Unlock()
	}
	return nil
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	has := h.hasError
	for _, a := range attrs {
		if a.Key == "error" {
			has = true
		}
	}
	return &handler{f: h.f, hasError: has}
}

func (h *handler) WithGroup(string) slog.Handler { return h }
