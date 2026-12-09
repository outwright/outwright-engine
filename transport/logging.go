// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"log/slog"
)

// sdkLogger passes the ACP SDK's warnings and errors on with only the attributes that describe
// the connection. The SDK logs a line it cannot parse whole, and a line can carry mail, which
// the log never holds; an allowlist keeps an SDK upgrade from leaking a new key.
func sdkLogger(log *slog.Logger) *slog.Logger {
	return slog.New(&sdkHandler{next: log.Handler()})
}

var sdkKeys = map[string]bool{"err": true, "method": true, "id": true, "requestId": true}

type sdkHandler struct {
	next    slog.Handler
	grouped bool
}

func (h *sdkHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return l >= slog.LevelWarn && h.next.Enabled(ctx, l)
}

func (h *sdkHandler) Handle(ctx context.Context, r slog.Record) error {
	kept := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	if !h.grouped {
		r.Attrs(func(a slog.Attr) bool {
			if sdkKeys[a.Key] {
				kept.AddAttrs(a)
			}
			return true
		})
	}
	return h.next.Handle(ctx, kept)
}

func (h *sdkHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if h.grouped {
		return h
	}
	var kept []slog.Attr
	for _, a := range attrs {
		if sdkKeys[a.Key] {
			kept = append(kept, a)
		}
	}
	return &sdkHandler{next: h.next.WithAttrs(kept)}
}

func (h *sdkHandler) WithGroup(string) slog.Handler { return &sdkHandler{next: h.next, grouped: true} }
