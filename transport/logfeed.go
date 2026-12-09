// SPDX-FileCopyrightText: Outwright contributors
// SPDX-License-Identifier: MIT OR Apache-2.0

package transport

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/outwright/outwright-engine/protocol"
)

// tailLines is how many recent log lines a newly listening client is sent first.
const tailLines = 200

// logLine is one line of the logs broadcast: the same line the log file holds.
type logLine struct {
	Time  time.Time `json:"time"`
	Level string    `json:"level"`
	Job   string    `json:"job,omitempty"`
	Msg   string    `json:"msg"`
}

type logsPayload struct {
	Tail  bool      `json:"tail,omitempty"`
	Lines []logLine `json:"lines"`
}

// logFeed keeps the recent lines of the daemon's log and broadcasts each new one.
type logFeed struct {
	mu    sync.Mutex
	lines []logLine
	s     *Server
}

func (f *logFeed) add(l logLine) {
	f.mu.Lock()
	f.lines = append(f.lines, l)
	if over := len(f.lines) - tailLines; over > 0 {
		f.lines = f.lines[over:]
	}
	f.mu.Unlock()
	f.s.broadcastLogs(logsPayload{Lines: []logLine{l}})
}

func (f *logFeed) tail() []logLine {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]logLine{}, f.lines...)
}

func (s *Server) broadcastLogs(p logsPayload) {
	if !s.wanted(protocol.TypeLogs) {
		return
	}
	b, err := json.Marshal(p)
	if err != nil {
		return
	}
	s.Broadcast(protocol.Event{Type: protocol.TypeLogs, Payload: b})
}

// sendTail sends a client that just opted in the recent lines, once, unless it wants no logs.
func (s *Server) sendTail(c *conn) {
	if !c.wants(protocol.TypeLogs) {
		return
	}
	b, err := json.Marshal(logsPayload{Tail: true, Lines: s.feed.tail()})
	if err != nil {
		return
	}
	c.emit(context.Background(), c.broadcastSession, protocol.Event{Type: protocol.TypeLogs, Payload: b})
}

// feedHandler passes every record to the log and to the feed.
type feedHandler struct {
	next  slog.Handler
	feed  *logFeed
	attrs []slog.Attr
}

// Enabled is the log file's: the broadcast carries exactly the lines the file holds.
func (h *feedHandler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h *feedHandler) Handle(ctx context.Context, r slog.Record) error {
	line := logLine{Time: r.Time, Level: r.Level.String(), Msg: r.Message}
	find := func(a slog.Attr) bool {
		if a.Key == "job" {
			line.Job = a.Value.String()
		}
		return true
	}
	for _, a := range h.attrs {
		find(a)
	}
	r.Attrs(find)
	if !h.next.Enabled(ctx, r.Level) {
		return nil
	}
	h.feed.add(line)
	return h.next.Handle(ctx, r)
}

func (h *feedHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &feedHandler{next: h.next.WithAttrs(attrs), feed: h.feed, attrs: append(append([]slog.Attr{}, h.attrs...), attrs...)}
}

func (h *feedHandler) WithGroup(name string) slog.Handler {
	return &feedHandler{next: h.next.WithGroup(name), feed: h.feed, attrs: h.attrs}
}
